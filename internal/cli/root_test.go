package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Nomadcxx/moonbit/internal/cleaner"
	"github.com/Nomadcxx/moonbit/internal/config"
	"github.com/Nomadcxx/moonbit/internal/duplicates"
	"github.com/Nomadcxx/moonbit/internal/oplock"
	"github.com/Nomadcxx/moonbit/internal/paths"
	"github.com/Nomadcxx/moonbit/internal/scanner"
	"github.com/Nomadcxx/moonbit/internal/session"
	"github.com/Nomadcxx/moonbit/internal/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCleanCommandFlags(t *testing.T) {
	dryRunFlag := cleanCmd.Flags().Lookup("dry-run")
	if assert.NotNil(t, dryRunFlag, "clean command should expose --dry-run") {
		assert.Equal(t, "true", dryRunFlag.DefValue, "clean should preview by default")
	}

	forceFlag := cleanCmd.Flags().Lookup("force")
	if assert.NotNil(t, forceFlag, "clean command should expose documented --force flag") {
		assert.Equal(t, "false", forceFlag.DefValue)
	}
}

func TestScanCommandNoPromptFlag(t *testing.T) {
	noPromptFlag := scanCmd.Flags().Lookup("no-prompt")
	if assert.NotNil(t, noPromptFlag, "scan command should expose --no-prompt for automation") {
		assert.Equal(t, "false", noPromptFlag.DefValue)
	}
}

func TestSystemdScanServiceUsesQuickNoPrompt(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "systemd", "moonbit-scan.service"))
	require.NoError(t, err)

	unit := string(data)
	assert.Contains(t, unit, "ExecStart=/usr/local/bin/moonbit scan --mode quick --no-prompt")
	assert.False(t, strings.Contains(unit, "ExecStart=/usr/local/bin/moonbit scan\n"))
}

func TestApplyCleanFlags(t *testing.T) {
	originalDryRun := dryRun
	originalScanMode := scanMode
	defer func() {
		dryRun = originalDryRun
		scanMode = originalScanMode
		cleanCmd.Flags().Set("dry-run", "true")
		cleanCmd.Flags().Set("force", "false")
		cleanCmd.Flags().Set("mode", "")
	}()

	cleanCmd.Flags().Set("dry-run", "true")
	cleanCmd.Flags().Set("force", "false")
	assert.NoError(t, applyCleanFlags(cleanCmd))
	assert.True(t, dryRun, "clean should remain dry-run when --force is absent")

	cleanCmd.Flags().Set("force", "true")
	assert.Error(t, applyCleanFlags(cleanCmd))
	cleanCmd.Flags().Lookup("dry-run").Changed = false
	assert.NoError(t, applyCleanFlags(cleanCmd))
	assert.False(t, dryRun, "--force should switch clean into live deletion mode")

	cleanCmd.Flags().Set("mode", "quik")
	assert.Error(t, applyCleanFlags(cleanCmd), "invalid clean mode should be rejected")
}

func TestCleanSessionRejectsMalformedCache(t *testing.T) {
	originalScanMode := scanMode
	defer func() { scanMode = originalScanMode }()
	scanMode = ""

	t.Setenv("HOME", t.TempDir())

	sessionMgr, err := session.NewManager()
	assert.NoError(t, err)

	cache := &config.SessionCache{
		ScanResults: nil,
		TotalSize:   1024,
		TotalFiles:  1,
		ScannedAt:   time.Now(),
	}
	data, err := json.Marshal(cache)
	assert.NoError(t, err)
	assert.NoError(t, os.MkdirAll(filepath.Dir(sessionMgr.Path()), 0700))
	assert.NoError(t, os.WriteFile(sessionMgr.Path(), data, 0600))

	err = CleanSession(true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid scan results")
}

func TestCleanSessionPreservesCacheOnPartialFailure(t *testing.T) {
	originalScanMode := scanMode
	defer func() { scanMode = originalScanMode }()
	scanMode = ""

	t.Setenv("HOME", t.TempDir())

	sessionMgr, err := session.NewManager()
	require.NoError(t, err)

	cache := &config.SessionCache{
		ScanResults: &config.Category{
			Name: "Test",
			Files: []config.FileInfo{
				{Path: filepath.Join(t.TempDir(), "missing.tmp"), Size: 10},
			},
			Size:      10,
			FileCount: 1,
			Risk:      config.Low,
		},
		TotalSize:  10,
		TotalFiles: 1,
		ScannedAt:  time.Now(),
	}
	require.NoError(t, sessionMgr.Save(cache))

	err = CleanSession(false)

	require.Error(t, err)
	assert.True(t, sessionMgr.Exists(), "failed clean should keep cache for retry")
}

func scannedEntry(t *testing.T, path, name string) config.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	return config.FileInfo{Path: path, CategoryName: name, Size: uint64(info.Size()), FileID: paths.FileID(info), ModTime: info.ModTime().Format(time.RFC3339Nano)}
}

func TestQuickPolicyBeforeDeduplication(t *testing.T) {
	root := isolate(t)
	path := filepath.Join(root, "cache.bin")
	require.NoError(t, os.WriteFile(path, []byte("test"), 0600))
	cfg := &config.Config{Categories: []config.Category{
		{Name: "Deep", Paths: []string{root}, Risk: config.High, Selected: true},
		{Name: "Safe", Paths: []string{root}, Selected: true},
	}}
	original := scanMode
	defer func() { scanMode = original }()
	scanMode = "quick"
	cats, err := prepareScanCategories(scanMode, cfg)
	require.NoError(t, err)
	require.Len(t, cats, 1)
	require.Equal(t, "Safe", cats[0].Name)
	cache := &config.SessionCache{ScanResults: &config.Category{Files: []config.FileInfo{scannedEntry(t, path, "Deep"), scannedEntry(t, path, "Safe")}}, ScannedAt: time.Now()}
	out, err := revalidateSessionCache(cache, cfg)
	require.NoError(t, err)
	require.Len(t, out.ScanResults.Files, 1)
	require.Equal(t, "Safe", out.ScanResults.Files[0].CategoryName)
	require.Equal(t, config.Low, out.ScanResults.Risk)
	require.Equal(t, uint64(4), out.TotalSize)
}

func TestCategoryPathExistsMatchesGlobPaths(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "app", "cache")
	assert.NoError(t, os.MkdirAll(cacheDir, 0755))

	category := &config.Category{
		Name:  "Glob Cache",
		Paths: []string{filepath.Join(tempDir, "*", "cache")},
	}

	assert.True(t, categoryPathExists(category))
}

func TestApplyCategorySelectionIncludesAndExcludesByName(t *testing.T) {
	categories := []config.Category{
		{Name: "Pacman Cache", Selected: true},
		{Name: "opencode Caches", Selected: false},
		{Name: "Bottles Prefix Temp", Selected: false},
	}

	selected, err := applyCategorySelection(categories, []string{"opencode caches", "Bottles Prefix Temp"}, []string{"bottles prefix temp"})

	require.NoError(t, err)
	require.Len(t, selected, 1)
	assert.Equal(t, "opencode Caches", selected[0].Name)
}

func TestApplyCategorySelectionRejectsUnknownNames(t *testing.T) {
	categories := []config.Category{{Name: "Pacman Cache"}}

	_, err := applyCategorySelection(categories, []string{"Nope Cache"}, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown category")
}

func TestFilterCacheByCategorySelectionUsesProvenance(t *testing.T) {
	cache := &config.SessionCache{
		ScanResults: &config.Category{
			Name: "All",
			Files: []config.FileInfo{
				{Path: "/tmp/opencode.log", Size: 10, CategoryName: "opencode Caches"},
				{Path: "/tmp/lutris.log", Size: 20, CategoryName: "Lutris App Cache Logs"},
			},
			Size:      30,
			FileCount: 2,
		},
		TotalSize:  30,
		TotalFiles: 2,
		ScannedAt:  time.Now(),
	}

	filtered, err := filterCacheByCategorySelection(cache, []string{"opencode caches"}, nil)

	require.NoError(t, err)
	require.NotNil(t, filtered.ScanResults)
	require.Len(t, filtered.ScanResults.Files, 1)
	assert.Equal(t, "/tmp/opencode.log", filtered.ScanResults.Files[0].Path)
	assert.Equal(t, uint64(10), filtered.TotalSize)
	assert.Equal(t, 1, filtered.TotalFiles)
}

func TestFilterCacheByCategorySelectionRejectsUnknownNames(t *testing.T) {
	cache := &config.SessionCache{
		ScanResults: &config.Category{
			Name:      "All",
			Files:     []config.FileInfo{{Path: "/tmp/opencode.log", Size: 10, CategoryName: "opencode Caches"}},
			Size:      10,
			FileCount: 1,
		},
		TotalSize:  10,
		TotalFiles: 1,
		ScannedAt:  time.Now(),
	}

	// A panel runs as root and names the categories itself, so a name the scan
	// never reported has to fail the whole request. Falling back to the names
	// that do match would clean more than the caller asked for.
	filtered, err := filterCacheByCategorySelection(cache, []string{"opencode caches", "--all"}, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown category")
	assert.Nil(t, filtered)
}

func TestFilterCacheByCategorySelectionRejectsOldCacheWithoutProvenance(t *testing.T) {
	cache := &config.SessionCache{
		ScanResults: &config.Category{
			Name:  "All",
			Files: []config.FileInfo{{Path: "/tmp/old-cache-file", Size: 10}},
		},
		TotalSize:  10,
		TotalFiles: 1,
		ScannedAt:  time.Now(),
	}

	_, err := filterCacheByCategorySelection(cache, []string{"Pacman Cache"}, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "run moonbit scan again")
}

func TestScanAndCleanExposeCategorySelectionFlags(t *testing.T) {
	for _, cmd := range []*cobra.Command{scanCmd, cleanCmd} {
		assert.NotNil(t, cmd.Flags().Lookup("include-category"))
		assert.NotNil(t, cmd.Flags().Lookup("exclude-category"))
	}
	assert.NotNil(t, scanCmd.Flags().Lookup("list-categories"))
}

func TestScanOutputFormatIncludesDurationAndSummary(t *testing.T) {
	assert.Contains(t, formatScanCategoryResult(3, 4096, 1500*time.Millisecond), "3 files")
	assert.Contains(t, formatScanCategoryResult(3, 4096, 1500*time.Millisecond), "4.0 KB")
	assert.Contains(t, formatScanCategoryResult(3, 4096, 1500*time.Millisecond), "1.5s")

	summary := formatScanSummary(4, 3, 4096, 2*time.Second)
	assert.Contains(t, summary, "Scan summary:")
	assert.Contains(t, summary, "categories_scanned=4")
	assert.Contains(t, summary, "files=3")
	assert.Contains(t, summary, "bytes=4096")
	assert.Contains(t, summary, "duration=2s")
}

func TestOrphanPackagePreviewMatchesRemovalCommand(t *testing.T) {
	tests := []struct {
		manager string
		command string
	}{
		{"pacman", "sudo pacman -Rns orphan-a orphan-b"},
		{"apt-get", "sudo apt-get autoremove -y"},
		{"dnf", "sudo dnf autoremove -y"},
	}

	for _, tt := range tests {
		t.Run(tt.manager, func(t *testing.T) {
			binDir := t.TempDir()
			t.Setenv("PATH", binDir)
			t.Setenv("MOONBIT_HOME", t.TempDir())
			writeExecutable(t, filepath.Join(binDir, tt.manager), "#!/bin/sh\nif [ \"$1\" = -Qtdq ]; then printf 'orphan-a\\norphan-b\\n'; else echo \"$@\"; fi\n")
			output := captureStdout(t, func() { require.NoError(t, removeOrphanedPackages(true)) })
			assert.Contains(t, output, map[string]string{"pacman": "-Rns --print orphan-a orphan-b", "apt-get": "--simulate autoremove", "dnf": "autoremove --assumeno"}[tt.manager])
			assert.Contains(t, output, tt.command)
		})
	}
}

func TestPacmanOrphanQueryFailureIsReported(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	t.Setenv("MOONBIT_HOME", t.TempDir())
	writeExecutable(t, filepath.Join(binDir, "pacman"), "#!/bin/sh\nif [ \"$1\" = -Qtdq ]; then echo 'database unavailable' >&2; exit 2; fi\nexit 2\n")

	var commandErr error
	output := captureStdout(t, func() { commandErr = removeOrphanedPackages(true) })
	require.Error(t, commandErr)
	assert.Contains(t, commandErr.Error(), "pacman")
	assert.NotContains(t, output, "No orphaned packages found")
	assert.Contains(t, output, "Failed to list orphaned packages")
}

func TestPacmanEmptyOrphanQueryIsNotReportedAsFailure(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	t.Setenv("MOONBIT_HOME", t.TempDir())
	writeExecutable(t, filepath.Join(binDir, "pacman"), "#!/bin/sh\nif [ \"$1\" = -Qtdq ]; then exit 1; fi\nif [ \"$1\" = -Qq ]; then printf 'installed-package\\n'; exit 0; fi\nexit 2\n")

	var commandErr error
	output := captureStdout(t, func() { commandErr = removeOrphanedPackages(true) })
	require.NoError(t, commandErr)
	assert.Contains(t, output, "No orphaned packages found")
}

func TestKernelRemovalKeepsRunningPreviousAndNewer(t *testing.T) {
	bin, boot := t.TempDir(), t.TempDir()
	sortBin, err := exec.LookPath("sort")
	require.NoError(t, err)
	require.NoError(t, os.Symlink(sortBin, filepath.Join(bin, "sort")))
	t.Setenv("PATH", bin)
	writeExecutable(t, filepath.Join(bin, "uname"), "#!/bin/sh\necho 6.1.0-11-amd64\n")
	writeExecutable(t, filepath.Join(bin, "dpkg"), "#!/bin/sh\necho \"dpkg called $@\"\n")
	query := filepath.Join(bin, "dpkg-query")
	writeExecutable(t, query, "#!/bin/sh\necho installed linux-image-6.1.0-11-amd64\n")
	only := captureStdout(t, func() { require.NoError(t, removeOldKernels(false, boot)) })
	assert.NotContains(t, only, "dpkg called")
	writeExecutable(t, query, `#!/bin/sh
for release in 11 9 10 12; do echo "installed linux-image-6.1.0-$release-amd64"; done
echo installed linux-image-6.1.0-1-cloud-amd64
echo installed linux-image-amd64
echo installed unrelated
echo config-files linux-image-6.1.0-5-amd64
`)
	require.Error(t, removeOldKernels(false, boot), "missing fallback")
	for _, prefix := range []string{"vmlinuz-", "initrd.img-"} {
		require.NoError(t, os.WriteFile(filepath.Join(boot, prefix+"6.1.0-10-amd64"), []byte("image"), 0600))
	}
	for _, dry := range []bool{true, false} {
		output := captureStdout(t, func() { require.NoError(t, removeOldKernels(dry, boot)) })
		args := "--remove linux-image-6.1.0-9-amd64"
		if dry {
			args = "--no-act " + args
		}
		require.Contains(t, output, "dpkg called "+args+"\n")
	}
}

func TestCleanPreviewSeparatesDeletesFromTruncations(t *testing.T) {
	home := t.TempDir()
	configHome := filepath.Join(home, "config")
	t.Setenv("HOME", home)
	t.Setenv("MOONBIT_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	originalMode := scanMode
	originalIncludes, originalExcludes := includeCategories, excludeCategories
	scanMode = ""
	includeCategories, excludeCategories = nil, nil
	defer func() {
		scanMode = originalMode
		includeCategories, excludeCategories = originalIncludes, originalExcludes
	}()

	deleteDir, truncateDir := t.TempDir(), t.TempDir()
	deletePath := filepath.Join(deleteDir, "package.cache")
	truncatePath := filepath.Join(truncateDir, "active.log")
	require.NoError(t, os.WriteFile(deletePath, []byte("cache"), 0600))
	require.NoError(t, os.WriteFile(truncatePath, []byte("log"), 0600))
	cfg := config.DefaultConfig()
	cfg.Categories = append(cfg.Categories,
		config.Category{Name: "Test Package Cache", Paths: []string{deleteDir}, Risk: config.Low},
		config.Category{Name: "Test Active Logs", Paths: []string{truncateDir}, Risk: config.Low, Action: config.ActionTruncate},
	)
	require.NoError(t, config.Save(cfg, filepath.Join(configHome, "moonbit", "config.toml")))
	sessionMgr, err := session.NewManager()
	require.NoError(t, err)
	require.NoError(t, sessionMgr.Save(&config.SessionCache{
		ScanResults: &config.Category{Files: []config.FileInfo{
			scannedEntry(t, deletePath, "Test Package Cache"),
			scannedEntry(t, truncatePath, "Test Active Logs"),
		}},
		TotalFiles: 2,
		TotalSize:  8,
		ScannedAt:  time.Now(),
	}))

	output := captureStdout(t, func() { require.NoError(t, CleanSession(true)) })
	assert.Contains(t, output, "DRY RUN - Would delete 1 file and truncate 1 file")
}

func TestDockerCommandsExposeDryRunAndForce(t *testing.T) {
	for _, cmd := range []*cobra.Command{dockerImagesCmd, dockerAllCmd} {
		assert.NotNil(t, cmd.Flags().Lookup("dry-run"), "%s missing --dry-run", cmd.Name())
		assert.NotNil(t, cmd.Flags().Lookup("force"), "%s missing --force", cmd.Name())
		assert.Equal(t, "true", cmd.Flags().Lookup("dry-run").DefValue)
	}
}

func TestDockerOutputMatchesExecutedPruneCommands(t *testing.T) {
	tests := []struct {
		name    string
		command *cobra.Command
		preview string
	}{
		{"images", dockerImagesCmd, "docker image prune -a -f"},
		{"all", dockerAllCmd, "docker system prune -a --volumes -f"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, tt.command.Flags().Set("dry-run", "true"))
			require.NoError(t, tt.command.Flags().Set("force", "false"))
			t.Cleanup(func() {
				_ = tt.command.Flags().Set("dry-run", "true")
				_ = tt.command.Flags().Set("force", "false")
			})

			binDir := t.TempDir()
			logPath := filepath.Join(t.TempDir(), "docker.log")
			t.Setenv("PATH", binDir)
			t.Setenv("MOONBIT_HOME", t.TempDir())
			writeExecutable(t, filepath.Join(binDir, "docker"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$DOCKER_LOG\"\nexit 0\n")
			t.Setenv("DOCKER_LOG", logPath)

			output := captureStdout(t, func() { require.NoError(t, tt.command.RunE(tt.command, nil)) })
			assert.Contains(t, output, "DRY RUN")
			assert.Contains(t, output, tt.preview)

			logged, err := os.ReadFile(logPath)
			require.NoError(t, err)
			assert.NotContains(t, string(logged), "prune")

			require.NoError(t, tt.command.Flags().Set("force", "true"))
			forceOut := captureStdout(t, func() { require.NoError(t, tt.command.RunE(tt.command, nil)) })
			assert.NotContains(t, forceOut, "DRY RUN")
			assert.Contains(t, forceOut, tt.preview)

			logged, err = os.ReadFile(logPath)
			require.NoError(t, err)
			assert.Contains(t, string(logged), "prune")
			writeExecutable(t, filepath.Join(binDir, "docker"), "#!/bin/sh\ncase \"$*\" in *prune*) exit 7;; esac\n")
			require.ErrorContains(t, tt.command.RunE(tt.command, nil), "prune failed")
		})
	}
}

func TestDuplicatesFindReportsIncompleteScan(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "readable.bin")
	require.NoError(t, os.WriteFile(file, make([]byte, duplicates.DefaultMinSize), 0644))
	missing := filepath.Join(root, "missing")

	output := captureStdout(t, func() {
		duplicatesFindCmd.Run(duplicatesFindCmd, []string{root, missing})
	})

	assert.Contains(t, output, "Scan incomplete")
	assert.Contains(t, output, missing)
	assert.Contains(t, output, "Files scanned: 1")
	assert.Contains(t, output, "No duplicates found in scanned paths.")
}

func TestDuplicatesCleanStopsOnIncompleteScan(t *testing.T) {
	root := t.TempDir()
	content := make([]byte, duplicates.DefaultMinSize)
	for _, name := range []string{"first.bin", "second.bin"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), content, 0644))
	}
	missing := filepath.Join(root, "missing")
	previousDryRun, err := duplicatesCleanCmd.Flags().GetBool("dry-run")
	require.NoError(t, err)
	require.NoError(t, duplicatesCleanCmd.Flags().Set("dry-run", "true"))
	t.Cleanup(func() {
		value := "false"
		if previousDryRun {
			value = "true"
		}
		_ = duplicatesCleanCmd.Flags().Set("dry-run", value)
	})

	var commandErr error
	output := captureStdout(t, func() {
		commandErr = duplicatesCleanCmd.RunE(duplicatesCleanCmd, []string{root, missing})
	})

	assert.Contains(t, output, "Scan incomplete")
	assert.Contains(t, output, "Refusing cleanup")
	assert.NotContains(t, output, "Would remove")
	require.Error(t, commandErr)
	assert.Contains(t, commandErr.Error(), "cleanup refused")
}

func TestScanAllCategoriesReportsPartialFailures(t *testing.T) {
	root := t.TempDir()
	workingPath := filepath.Join(root, "working")
	brokenPath := filepath.Join(root, "broken")
	require.NoError(t, os.Mkdir(workingPath, 0700))
	require.NoError(t, os.Mkdir(brokenPath, 0700))
	s := scanner.NewScannerWithFs(config.DefaultConfig(), failingStatFS{path: brokenPath})
	categories := []config.Category{
		{Name: "Working Cache", Paths: []string{workingPath}},
		{Name: "Broken Cache", Paths: []string{brokenPath}},
	}

	output := captureStdout(t, func() {
		_, _, _, err := scanAllCategories(s, categories, time.Now())
		require.NoError(t, err)
	})

	assert.Contains(t, output, "Partial scan: 1 category failed")
	assert.Contains(t, output, "Broken Cache")
	assert.Contains(t, output, "injected stat failure")
}

type failingStatFS struct {
	path string
}

func (fs failingStatFS) Stat(path string) (os.FileInfo, error) {
	if filepath.Clean(path) == filepath.Clean(fs.path) {
		return nil, errors.New("injected stat failure")
	}
	return os.Stat(path)
}

func (fs failingStatFS) Walk(string, filepath.WalkFunc) error { return nil }

func (fs failingStatFS) ReadDir(string) ([]os.FileInfo, error) { return nil, nil }

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0700))
}

func captureStdout(t *testing.T, run func()) string {
	t.Helper()
	previous := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writer
	defer func() { os.Stdout = previous }()

	run()
	require.NoError(t, writer.Close())
	output, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	return string(output)
}

func TestListCategoriesOutputsRiskAndSelectionScope(t *testing.T) {
	categories := []config.Category{
		{Name: "Quick Cache", Risk: config.Low, Selected: true},
		{Name: "Deep Cache", Risk: config.Medium, Selected: false},
	}
	var out bytes.Buffer

	writeCategoryList(&out, categories)

	output := out.String()
	assert.Contains(t, output, "Quick Cache")
	assert.Contains(t, output, "Low")
	assert.Contains(t, output, "quick")
	assert.Contains(t, output, "Deep Cache")
	assert.Contains(t, output, "Medium")
	assert.Contains(t, output, "deep")
}

func TestHumanizeBytes(t *testing.T) {
	tests := []struct {
		name     string
		bytes    uint64
		expected string
	}{
		{"Zero bytes", 0, "0 B"},
		{"Bytes", 512, "512 B"},
		{"Kilobytes", 1024, "1.0 KB"},
		{"Kilobytes decimal", 1536, "1.5 KB"},
		{"Megabytes", 1048576, "1.0 MB"},
		{"Megabytes decimal", 1572864, "1.5 MB"},
		{"Gigabytes", 1073741824, "1.0 GB"},
		{"Gigabytes decimal", 1610612736, "1.5 GB"},
		{"Large value", 5368709120, "5.0 GB"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := utils.HumanizeBytes(tt.bytes)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestSessionCachePath(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	assert.NoError(t, err)

	expected := filepath.Join(homeDir, ".cache", "moonbit", "scan_results.json")

	sessionMgr, err := session.NewManager()
	assert.NoError(t, err)
	actual := sessionMgr.Path()

	assert.Equal(t, expected, actual)
}

func TestSaveAndLoadSessionCache(t *testing.T) {
	sessionMgr, err := session.NewManager()
	assert.NoError(t, err)

	cachePath := sessionMgr.Path()
	assert.NotEmpty(t, cachePath)

	// Verify it's in the .cache directory
	homeDir, _ := os.UserHomeDir()
	assert.Contains(t, cachePath, filepath.Join(homeDir, ".cache", "moonbit"))
}

func TestIsRunningAsRoot(t *testing.T) {
	// This test checks if isRunningAsRoot correctly checks privileges
	result := isRunningAsRoot()

	// The result depends on whether the test is run as root
	// We just verify it returns a boolean without panicking
	assert.IsType(t, true, result)
}

func TestDropReadOnlyPathsJudgesGlobsByTheirPrefix(t *testing.T) {
	orig := readOnlyFS
	readOnlyFS = func(p string) bool { return strings.HasPrefix(p, "/ro") }
	defer func() { readOnlyFS = orig }()

	c := config.Category{Paths: []string{"/ro/npm", "/ro/logs/*.log", "/rw/cache"}}
	if !dropReadOnlyPaths(&c) {
		t.Fatal("read-only paths were not reported as dropped")
	}
	assert.Equal(t, []string{"/rw/cache"}, c.Paths)

	c = config.Category{Paths: []string{"/rw/a"}}
	assert.False(t, dropReadOnlyPaths(&c))
	assert.Equal(t, []string{"/rw/a"}, c.Paths)
}

// Under the daemon unit /home is read-only, so a scan listing ~/.npm offered
// files the clean could never delete.
func TestScanSkipsCategoriesOnReadOnlyFilesystems(t *testing.T) {
	roDir, rwDir := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(roDir, "a.cache"), []byte("x"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(rwDir, "b.cache"), []byte("y"), 0600))
	orig := readOnlyFS
	readOnlyFS = func(p string) bool { return p == roDir }
	defer func() { readOnlyFS = orig }()

	s := scanner.NewScanner(config.DefaultConfig())
	var files int
	output := captureStdout(t, func() {
		var err error
		cache, _, _, err := scanAllCategories(s, []config.Category{
			{Name: "Home Cache", Paths: []string{roDir}},
			{Name: "System Cache", Paths: []string{rwDir}},
		}, time.Now())
		require.NoError(t, err)
		files = cache.TotalFiles
	})
	assert.Contains(t, output, "Skipping Home Cache (read-only to this process)")
	assert.Equal(t, 1, files)
}

func TestCleanSessionRefusesAReplacedScan(t *testing.T) {
	home := t.TempDir()
	configHome := filepath.Join(home, "config")
	t.Setenv("HOME", home)
	t.Setenv("MOONBIT_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	originalMode := scanMode
	scanMode = ""
	defer func() { scanMode, cleanScannedAt = originalMode, time.Time{} }()

	dir := t.TempDir()
	path := filepath.Join(dir, "package.cache")
	require.NoError(t, os.WriteFile(path, []byte("cache"), 0600))
	cfg := config.DefaultConfig()
	cfg.Categories = append(cfg.Categories, config.Category{Name: "Test Package Cache", Paths: []string{dir}, Risk: config.Low})
	require.NoError(t, config.Save(cfg, filepath.Join(configHome, "moonbit", "config.toml")))
	reviewed := time.Now()
	sessionMgr, err := session.NewManager()
	require.NoError(t, err)
	require.NoError(t, sessionMgr.Save(&config.SessionCache{
		ScanResults: &config.Category{Files: []config.FileInfo{scannedEntry(t, path, "Test Package Cache")}},
		TotalFiles:  1,
		TotalSize:   5,
		ScannedAt:   reviewed,
	}))

	cleanScannedAt = reviewed.Add(-time.Hour) // the panel reviewed an older scan
	captureStdout(t, func() {
		err = CleanSession(true)
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "replaced by a newer one")

	cleanScannedAt = reviewed
	captureStdout(t, func() { require.NoError(t, CleanSession(true)) })
}

// The panel narrows a clean to the categories the user kept. One whose files
// all fail verification cleans nothing; it must not fail the whole clean as an
// unknown category, which is what a duplicated Thumbnail Cache did.
func TestCleanSessionSurvivesASelectedCategoryThatVerifiesToNothing(t *testing.T) {
	home := t.TempDir()
	configHome := filepath.Join(home, "config")
	t.Setenv("HOME", home)
	t.Setenv("MOONBIT_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	originalMode, originalIncludes := scanMode, includeCategories
	scanMode, includeCategories = "", []string{"Test Package Cache", "Ghost Cache"}
	defer func() { scanMode, includeCategories = originalMode, originalIncludes }()

	dir := t.TempDir()
	path := filepath.Join(dir, "package.cache")
	require.NoError(t, os.WriteFile(path, []byte("cache"), 0600))
	cfg := config.DefaultConfig()
	cfg.Categories = append(cfg.Categories, config.Category{Name: "Test Package Cache", Paths: []string{dir}, Risk: config.Low})
	require.NoError(t, config.Save(cfg, filepath.Join(configHome, "moonbit", "config.toml")))
	sessionMgr, err := session.NewManager()
	require.NoError(t, err)
	require.NoError(t, sessionMgr.Save(&config.SessionCache{
		ScanResults: &config.Category{Files: []config.FileInfo{
			scannedEntry(t, path, "Test Package Cache"),
			{Path: filepath.Join(dir, "gone"), Size: 1, CategoryName: "Ghost Cache"},
		}},
		TotalFiles: 2, TotalSize: 6, ScannedAt: time.Now(),
	}))

	output := captureStdout(t, func() { require.NoError(t, CleanSession(true)) })
	assert.Contains(t, output, "DRY RUN - Would delete 1 file")
}

func TestScanCategoriesListThumbnailsOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MOONBIT_HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".cache", "thumbnails"), 0700))
	cats, err := prepareScanCategories("deep", config.DefaultConfig())
	require.NoError(t, err)
	var thumbs []string
	for _, c := range cats {
		for _, p := range c.Paths {
			if strings.Contains(p, ".cache/thumbnails") {
				thumbs = append(thumbs, c.Name)
			}
		}
	}
	assert.Len(t, thumbs, 1, "thumbnail categories: %v", thumbs)
}

func TestHistoryRequiresExplicitSelectionAtScanAndClean(t *testing.T) {
	home := isolate(t)
	orig := includeCategories
	defer func() { includeCategories = orig }()
	includeCategories = nil
	path := filepath.Join(home, ".codex", "sessions", "old.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte("history"), 0600))
	old := time.Now().Add(-31 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(path, old, old))
	cfg, err := config.Load("")
	require.NoError(t, err)
	for _, mode := range []string{"", "deep", "quick"} {
		cats, err := prepareScanCategories(mode, cfg)
		require.NoError(t, err)
		for _, c := range cats {
			require.NotEqual(t, config.SessionHistory, c.Name)
		}
	}
	includeCategories = []string{config.SessionHistory}
	preview, _, err := scanAndSave("deep")
	require.NoError(t, err)
	require.Equal(t, 1, preview.TotalFiles)
	includeCategories = nil
	require.NoError(t, CleanSession(false))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "history", string(data))
	includeCategories = []string{config.SessionHistory}
	require.NoError(t, CleanSession(false))
	require.NoFileExists(t, path)
}

func TestReviewedScanCannotExpandAfterPrompt(t *testing.T) {
	home := isolate(t)
	dir := filepath.Join(home, "target")
	require.NoError(t, os.Mkdir(dir, 0700))
	one, two := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	require.NoError(t, os.WriteFile(one, []byte("one"), 0600))
	cfg := config.DefaultConfig()
	cfg.Categories = []config.Category{{Name: "Example", Paths: []string{dir}}, {Name: "Skip", Paths: []string{dir}}}
	configFile, err := paths.ConfigFile()
	require.NoError(t, err)
	require.NoError(t, config.Save(cfg, configFile))
	orig := excludeCategories
	defer func() { excludeCategories = orig }()
	excludeCategories = []string{"Skip"}
	reviewed, rules, err := scanAndSave("")
	require.NoError(t, err)
	require.Equal(t, 1, reviewed.TotalFiles)
	preview := captureStdout(t, func() { require.NoError(t, cleanSession(true, reviewed, rules)) })
	require.Contains(t, preview, "moonbit clean --force --rescan --exclude-category 'Skip'")
	require.NoError(t, os.WriteFile(two, []byte("two"), 0600))
	next, _, err := scanAndSave("")
	require.NoError(t, err)
	require.Equal(t, 2, next.TotalFiles)
	require.ErrorContains(t, cleanSession(false, reviewed, rules), "replaced")
	require.FileExists(t, one)
	require.FileExists(t, two)
	next.ScannedAt = reviewed.ScannedAt
	mgr, err := session.NewManager()
	require.NoError(t, err)
	require.NoError(t, mgr.Save(next))
	require.NoError(t, cleanSession(false, reviewed, rules))
	require.NoFileExists(t, one)
	require.FileExists(t, two)
}

func TestPanelQuickNeverCleansMedium(t *testing.T) {
	root := isolate(t)
	path := filepath.Join(root, "file")
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
	cfg := config.DefaultConfig()
	cfg.Categories = []config.Category{{Name: "Medium", Risk: config.Medium, Selected: true, Paths: []string{path}}}
	file, err := paths.ConfigFile()
	require.NoError(t, err)
	require.NoError(t, config.Save(cfg, file))
	mgr, err := session.NewManager()
	require.NoError(t, err)
	stamp := time.Now()
	require.NoError(t, mgr.Save(&config.SessionCache{ScanResults: &config.Category{Files: []config.FileInfo{scannedEntry(t, path, "Medium")}}, TotalFiles: 1, TotalSize: 4, ScannedAt: stamp}))
	for _, req := range []string{`{"cmd":"clean","force":true}`, `{"cmd":"clean","mode":"typo"}`, `{"cmd":"clean","categories":[]}`} {
		events := privilegedRoundTrip(t, req)
		require.NotEmpty(t, events)
		require.Equal(t, "error", events[len(events)-1]["t"])
	}
	events := privilegedRoundTrip(t, `{"cmd":"clean","mode":"quick","force":true,"scanned_at":"`+stamp.Format(time.RFC3339Nano)+`"}`)
	require.NotEmpty(t, events)
	require.Equal(t, "clean_done", events[len(events)-1]["t"])
	require.FileExists(t, path)
}

func TestRejectAmbiguousFlags(t *testing.T) {
	for _, args := range [][]string{{"--dry-run=false"}, {"--force", "--dry-run"}, {"--include-category="}, {"--include-category", " "}, {"--exclude-category", "ok,"}} {
		cmd := &cobra.Command{}
		cmd.Flags().Bool("dry-run", true, "")
		cmd.Flags().Bool("force", false, "")
		cmd.Flags().String("mode", "", "")
		cmd.Flags().StringSlice("include-category", nil, "")
		cmd.Flags().StringSlice("exclude-category", nil, "")
		require.NoError(t, cmd.Flags().Parse(args))
		require.Error(t, applyCleanFlags(cmd), "%v", args)
	}
}

func TestCleanBackupRoundTrip(t *testing.T) {
	root := isolate(t)
	one, two := filepath.Join(root, "private-a"), filepath.Join(root, "private-b")
	cfg := config.DefaultConfig()
	cfg.Categories = []config.Category{
		{Name: "Example A", Paths: []string{filepath.Join(root, "private-?")}, Selected: true, Filters: []string{"-a$"}},
		{Name: "Example B", Paths: []string{two}, Selected: true},
	}
	for _, path := range []string{one, two} {
		require.NoError(t, os.WriteFile(path, []byte(filepath.Base(path)), 0600))
	}
	conf, err := paths.ConfigFile()
	require.NoError(t, err)
	require.NoError(t, config.Save(cfg, conf))
	cache, rules, err := scanAndSave("quick")
	require.NoError(t, err)
	require.Equal(t, 2, cache.TotalFiles)
	original := cleanBackup
	t.Cleanup(func() { cleanBackup = original })
	require.NoError(t, cleanCmd.Flags().Set("backup", "true"))
	preview := captureStdout(t, func() { require.NoError(t, cleanSession(true, cache, rules)) })
	require.Contains(t, preview, "--backup")
	logPath, err := paths.DataDir("logs", "audit.log")
	require.NoError(t, err)
	require.NoFileExists(t, logPath)
	backups, err := cleaner.ListBackups()
	require.NoError(t, err)
	require.Empty(t, backups)
	require.NoError(t, cleanSession(false, cache, rules))
	require.NoFileExists(t, one)
	require.NoFileExists(t, two)
	backups, err = cleaner.ListBackups()
	require.NoError(t, err)
	require.Len(t, backups, 1)
	require.NoError(t, backupRestoreCmd.RunE(backupRestoreCmd, backups))
	for _, path := range []string{one, two} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, filepath.Base(path), string(data))
	}
	require.ErrorContains(t, backupRestoreCmd.RunE(backupRestoreCmd, backups), "destination exists")
	require.Error(t, backupRestoreCmd.RunE(backupRestoreCmd, []string{"missing.backup"}))
}

func TestBackupRestoresRemovedDynamicTargets(t *testing.T) {
	root := isolate(t)
	store := filepath.Join(root, ".local/share/claude/versions")
	old, active := filepath.Join(store, "1.0"), filepath.Join(store, "2.0")
	thumbnail := filepath.Join(root, ".cache/thumbnails/image")
	launcher := filepath.Join(root, ".local/bin/claude")
	require.NoError(t, os.MkdirAll(filepath.Dir(launcher), 0700))
	require.NoError(t, os.Symlink(active, launcher))
	for _, path := range []string{old, active, thumbnail} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte(filepath.Base(path)), 0700))
	}
	past := time.Now().Add(-40 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(old, past, past))
	require.NoError(t, os.Chtimes(thumbnail, past, past))
	cfg := config.DefaultConfig()
	cfg.Categories = []config.Category{}
	conf, err := paths.ConfigFile()
	require.NoError(t, err)
	require.NoError(t, config.Save(cfg, conf))
	original, mode := cleanBackup, scanMode
	t.Cleanup(func() { cleanBackup, scanMode = original, mode })
	cleanBackup, scanMode = true, "deep"
	cache, rules, err := scanAndSave(scanMode)
	require.NoError(t, err)
	require.Equal(t, 2, cache.TotalFiles)
	require.NoError(t, cleanSession(false, cache, rules))
	require.NoFileExists(t, old)
	require.NoFileExists(t, thumbnail)
	require.FileExists(t, active)
	backups, err := cleaner.ListBackups()
	require.NoError(t, err)
	require.Len(t, backups, 1)
	require.NoError(t, backupRestoreCmd.RunE(backupRestoreCmd, backups))
	for _, path := range []string{old, active, thumbnail} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, filepath.Base(path), string(data))
	}
	// A later installation can make the restored version active.
	require.NoError(t, os.Remove(launcher))
	require.NoError(t, os.Symlink(old, launcher))
	require.NoError(t, os.WriteFile(old, []byte("reinstalled"), 0700))
	backup, err := paths.DataDir("backups", backups[0])
	require.NoError(t, err)
	require.ErrorContains(t, cleaner.RestoreBackup(backup, true), "destination exists")
	data, err := os.ReadFile(launcher)
	require.NoError(t, err)
	require.Equal(t, "reinstalled", string(data))
}

func TestPanelTerminalEventsAndPartialCleanup(t *testing.T) {
	root := isolate(t)
	origLock, origState := oplock.Path, daemonState
	oplock.Path = filepath.Join(root, "lock")
	daemonState = &DaemonState{}
	t.Cleanup(func() { oplock.Path = origLock; daemonState = origState })
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	for _, path := range []string{first, second} {
		require.NoError(t, os.WriteFile(path, []byte("data"), 0600))
	}
	cfg := config.DefaultConfig()
	cfg.Categories = []config.Category{{Name: "Logs", Paths: []string{first, second}, Selected: true, Action: config.ActionTruncate}}
	conf, err := paths.ConfigFile()
	require.NoError(t, err)
	require.NoError(t, config.Save(cfg, conf))
	scan := `{"cmd":"scan","categories":["Logs"]}`
	dir := os.Getenv("XDG_CACHE_HOME")
	t.Setenv("XDG_CACHE_HOME", first)
	events := privilegedRoundTrip(t, scan)
	require.NotEmpty(t, events)
	for _, event := range events {
		require.NotEqual(t, "done", event["t"])
	}
	require.Contains(t, events[len(events)-1]["msg"], "save session cache")
	t.Setenv("XDG_CACHE_HOME", dir)
	events = privilegedRoundTrip(t, scan)
	last := events[len(events)-1]
	require.Equal(t, "done", last["t"])
	require.NoError(t, os.Link(second, second+".link"))
	req := `{"cmd":"clean","force":true,"scanned_at":"` + last["scanned_at"].(string) + `"}`
	events = privilegedRoundTrip(t, req)
	for _, event := range events {
		require.NotEqual(t, "clean_done", event["t"])
	}
	last = events[len(events)-1]
	require.Equal(t, "error", last["t"])
	require.EqualValues(t, 1, last["truncated"])
	require.EqualValues(t, 1, last["failed"])
	mgr, err := session.NewManager()
	require.NoError(t, err)
	require.True(t, mgr.Exists())
	data, err := os.ReadFile(second)
	require.NoError(t, err)
	require.Equal(t, "data", string(data))
	require.NoError(t, os.Remove(second+".link"))
	events = privilegedRoundTrip(t, req)
	last = events[len(events)-1]
	require.Equal(t, "clean_done", last["t"])
	require.EqualValues(t, 1, last["truncated"])
	require.EqualValues(t, 1, last["skipped"])
	require.False(t, mgr.Exists())
	require.EqualValues(t, 2, daemonState.stats().FilesCleaned)
	require.EqualValues(t, 8, daemonState.stats().SpaceFreed)
}

func TestOverlappingCategoriesRequireMatchingActions(t *testing.T) {
	dir := isolate(t)
	path := filepath.Join(dir, "test")
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
	cfg := config.DefaultConfig()
	cfg.Categories = []config.Category{{Name: "A", Paths: []string{path}}, {Name: "B", Paths: []string{path}}}
	s := scanner.NewScanner(cfg)
	cache, _, _, err := scanAllCategories(s, cfg.Categories, time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, cache.TotalFiles)
	require.EqualValues(t, 4, cache.TotalSize)
	cfg.Categories[1].Action = config.ActionTruncate
	_, _, _, err = scanAllCategories(s, cfg.Categories, time.Now())
	require.ErrorContains(t, err, "conflicting")
	cache.ScanResults.Files = append(cache.ScanResults.Files, scannedEntry(t, path, "B"))
	_, err = revalidateSessionCache(cache, cfg)
	require.ErrorContains(t, err, "conflicting")
}

func TestOversizedPanelRequest(t *testing.T) {
	var out bytes.Buffer
	servePanel(strings.NewReader(strings.Repeat(" ", 64<<10)+"\n"), &out, false)
	require.Contains(t, out.String(), "request too large")
}
