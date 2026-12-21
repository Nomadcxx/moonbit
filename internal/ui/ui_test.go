package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Nomadcxx/moonbit/internal/config"
	"github.com/Nomadcxx/moonbit/internal/paths"
	"github.com/Nomadcxx/moonbit/internal/session"
	"github.com/Nomadcxx/moonbit/internal/utils"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewModel(t *testing.T) {
	model := NewModel()

	assert.Equal(t, 80, model.width)
	assert.Equal(t, 24, model.height)
	assert.Equal(t, ModeWelcome, model.mode)
	assert.Equal(t, 0, model.menuIndex)
	assert.NotNil(t, model.cfg)
	assert.Len(t, model.menuOptions, 6, "Should have 6 menu options (Quick Scan, Deep Scan, Review Results, Docker Cleanup, Schedule, Exit)")
}

func TestNewModelLoadsUserConfig(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)

	configDir := filepath.Join(configHome, "moonbit")
	assert.NoError(t, os.MkdirAll(configDir, 0755))
	configPath := filepath.Join(configDir, "config.toml")
	configData := []byte(`
[scan]
max_depth = 3
ignore_patterns = []
enable_all = true
dry_run_default = true
worker_count = 0

[[categories]]
name = "Custom Cache"
paths = ["/tmp/custom-cache"]
risk = 0
selected = true
`)
	assert.NoError(t, os.WriteFile(configPath, configData, 0644))

	model := NewModel()

	var foundCustom bool
	for _, category := range model.cfg.Categories {
		if category.Name == "Custom Cache" {
			foundCustom = true
			break
		}
	}
	assert.True(t, foundCustom)
}

func TestViewModes(t *testing.T) {
	// Test that all view modes are defined
	modes := []ViewMode{
		ModeWelcome,
		ModeScanProgress,
		ModeResults,
		ModeSelect,
		ModeConfirm,
		ModeClean,
		ModeComplete,
	}

	for _, mode := range modes {
		assert.NotEmpty(t, string(mode))
	}
}

func TestSessionCacheStructure(t *testing.T) {
	// Test SessionCache can be created
	cache := &config.SessionCache{
		ScanResults: &config.Category{
			Name:      "Test",
			FileCount: 10,
			Size:      1024,
		},
		TotalSize:  1024,
		TotalFiles: 10,
		ScannedAt:  time.Now(),
	}

	assert.NotNil(t, cache.ScanResults)
	assert.Equal(t, uint64(1024), cache.TotalSize)
	assert.Equal(t, 10, cache.TotalFiles)
}

func TestCategoryInfo(t *testing.T) {
	// Test CategoryInfo structure
	catInfo := CategoryInfo{
		Name:    "Test Category",
		Enabled: true,
		Files:   100,
		Size:    "1.5 MB",
	}

	assert.Equal(t, "Test Category", catInfo.Name)
	assert.True(t, catInfo.Enabled)
	assert.Equal(t, 100, catInfo.Files)
	assert.Equal(t, "1.5 MB", catInfo.Size)
}

func TestUpdateSelectedCount(t *testing.T) {
	model := NewModel()
	model.categories = []CategoryInfo{
		{Name: "Cat1", Enabled: true},
		{Name: "Cat2", Enabled: false},
		{Name: "Cat3", Enabled: true},
		{Name: "Cat4", Enabled: true},
	}

	model.updateSelectedCount()

	assert.Equal(t, 3, model.selectedCount)
}

func TestMenuBoundsForShortMenus(t *testing.T) {
	tests := []struct {
		name     string
		mode     ViewMode
		maxIndex int
	}{
		{"Schedule", ModeSchedule, 4},
		{"Docker", ModeDocker, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := NewModel()
			model.mode = tt.mode

			var updated tea.Model = model
			for i := 0; i < 8; i++ {
				updated, _ = updated.(Model).Update(tea.KeyMsg{Type: tea.KeyDown})
			}

			result := updated.(Model)
			assert.Equal(t, tt.maxIndex, result.menuIndex)
		})
	}
}

func TestDockerMenuRequiresConfirmation(t *testing.T) {
	model := NewModel()
	model.mode = ModeDocker
	model.menuIndex = 0

	updated, cmd := model.handleMenuSelect()

	result := updated.(Model)
	assert.Nil(t, cmd)
	assert.Equal(t, ModeDockerConfirm, result.mode)
	assert.Equal(t, "images", result.dockerOperation)
}

func TestDockerConfirmCancelReturnsToDockerMenu(t *testing.T) {
	model := NewModel()
	model.mode = ModeDockerConfirm
	model.menuIndex = 1
	model.dockerOperation = "all"

	updated, cmd := model.handleMenuSelect()

	result := updated.(Model)
	assert.Nil(t, cmd)
	assert.Equal(t, ModeDocker, result.mode)
	assert.Equal(t, "", result.dockerOperation)
}

func TestDockerConfirmShowsExecutedPruneCommand(t *testing.T) {
	tests := []struct {
		operation string
		command   string
	}{
		{"images", "docker image prune -a -f"},
		{"all", "docker system prune -a --volumes -f"},
	}

	for _, tt := range tests {
		t.Run(tt.operation, func(t *testing.T) {
			model := NewModel()
			model.dockerOperation = tt.operation
			assert.Contains(t, model.renderDockerConfirm(), tt.command)
		})
	}
}

func TestCleanConfirmationSeparatesDeleteAndTruncateActions(t *testing.T) {
	model := NewModel()
	model.cfg = &config.Config{Categories: []config.Category{
		{Name: "Package Cache", Paths: []string{"/cache"}, Action: config.ActionDelete},
		{Name: "Active Logs", Paths: []string{"/logs"}, Action: config.ActionTruncate},
	}}
	model.scanResults = &config.SessionCache{ScanResults: &config.Category{Files: []config.FileInfo{
		{Path: "/cache/pkg", CategoryName: "Package Cache"},
		{Path: "/logs/active.log", CategoryName: "Active Logs", CategoryAction: config.ActionTruncate},
	}}}

	model.scanResults.TotalFiles = 2
	model.parseScanResults(model.scanResults, nil)
	assert.Contains(t, model.renderConfirm(), "delete 1 file and truncate 1 file")
	model.scanResults.ScanResults.Files = []config.FileInfo{
		{Path: "/cache/legacy-package.cache"},
		{Path: "/logs/legacy-active.log"},
	}
	model.scanResults.TotalFiles = 2
	model.parseScanResults(model.scanResults, nil)
	assert.Contains(t, model.renderConfirm(), "delete 1 file and truncate 1 file")
}

func TestHandleCleanCompletePreservesCacheAfterPartialFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sessionMgr, err := session.NewManager()
	require.NoError(t, err)
	cache := &config.SessionCache{
		ScanResults: &config.Category{Files: []config.FileInfo{{Path: "/tmp/retry-me", Size: 10}}},
		TotalFiles:  1,
		TotalSize:   10,
		ScannedAt:   time.Now(),
	}
	require.NoError(t, sessionMgr.Save(cache))

	model := NewModel()
	updated, cmd := model.handleCleanComplete(cleanCompleteMsg{
		Success:       true,
		FailedActions: 1,
		Warning:       "1 cleanup action failed",
	})

	assert.Nil(t, cmd)
	result := updated.(Model)
	assert.Equal(t, ModeComplete, result.mode)
	assert.Empty(t, result.cleanError)
	assert.Equal(t, "1 cleanup action failed", result.cleanWarning)
	assert.Contains(t, result.renderComplete(), "Some cleanup actions failed")
	assert.Contains(t, result.renderComplete(), "scan cache is retained for retry: 1 cleanup action failed")
	assert.True(t, sessionMgr.Exists(), "partial clean must preserve scan data for retry")
	loaded, err := sessionMgr.Load()
	require.NoError(t, err)
	require.Len(t, loaded.ScanResults.Files, 1)
	assert.Equal(t, "/tmp/retry-me", loaded.ScanResults.Files[0].Path)
}

func TestHandleCleanCompleteShowsStaleFileWarning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sessionMgr, err := session.NewManager()
	require.NoError(t, err)
	require.NoError(t, sessionMgr.Save(&config.SessionCache{
		ScanResults: &config.Category{Files: []config.FileInfo{{Path: "/tmp/now-stale", Size: 10}}},
		TotalFiles:  1,
		ScannedAt:   time.Now(),
	}))

	model := NewModel()
	updated, cmd := model.handleCleanComplete(cleanCompleteMsg{
		Success: true,
		Warning: "1 cached file skipped (no longer verify against config)",
	})
	assert.Nil(t, cmd)
	result := updated.(Model)
	assert.Equal(t, 0, result.cleanActionFailures)
	assert.True(t, sessionMgr.Exists(), "a late UI message cannot clear the current scan")
	assert.Contains(t, result.renderComplete(), "Some cached files no longer verify")
	assert.Contains(t, result.renderComplete(), "Scan again to refresh")
	assert.NotContains(t, result.renderComplete(), "retained for retry")
}

func TestRunCleanCmdClearsCacheWhenAllFilesAreStale(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "active.log")
	require.NoError(t, os.WriteFile(path, []byte("stale scan result"), 0600))
	cfg := &config.Config{Categories: []config.Category{{
		Name: "Active Logs", Paths: []string{home}, Risk: config.Low, Action: config.ActionDelete,
	}}}
	cache := &config.SessionCache{
		ScanResults: &config.Category{Files: []config.FileInfo{{
			Path: path, Size: uint64(len("stale scan result")), CategoryName: "Active Logs", CategoryAction: config.ActionDelete,
		}}},
		TotalFiles: 1,
		TotalSize:  uint64(len("stale scan result")),
		ScannedAt:  time.Now(),
	}
	sessionMgr, err := session.NewManager()
	require.NoError(t, err)
	require.NoError(t, sessionMgr.Save(cache))
	require.NoError(t, os.Remove(path))

	cfg.Scan.MaxDepth = 3
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	configPath, err := paths.ConfigFile()
	require.NoError(t, err)
	require.NoError(t, config.Save(cfg, configPath))
	cfg, err = config.Load("")
	require.NoError(t, err)
	msg := runCleanCmd(t.Context(), cfg, cache, "deep", nil)().(cleanCompleteMsg)
	require.Truef(t, msg.Success, "clean command failed: %s", msg.Error)
	assert.Zero(t, msg.FailedActions)
	assert.Equal(t, "1 cached file skipped (no longer verify against config)", msg.Warning)

	updated, cmd := NewModel().handleCleanComplete(msg)
	assert.Nil(t, cmd)
	assert.False(t, sessionMgr.Exists(), "an entirely stale cache cannot be retried")
	assert.Contains(t, updated.(Model).renderComplete(), "Scan again to refresh")
}

func TestRunCleanCmdReportsTruncationSeparately(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MOONBIT_HOME", home)
	path := filepath.Join(home, "active.log")
	require.NoError(t, os.WriteFile(path, []byte("daemon output"), 0600))
	cfg := &config.Config{Categories: []config.Category{{
		Name: "Active Logs", Paths: []string{filepath.Dir(path)}, Risk: config.Low, Action: config.ActionTruncate,
	}}}
	cache := &config.SessionCache{
		ScanResults: &config.Category{Files: []config.FileInfo{{
			Path: path, Size: uint64(len("daemon output")), CategoryName: "Active Logs", CategoryAction: config.ActionTruncate,
		}}},
		TotalFiles: 1,
		TotalSize:  uint64(len("daemon output")),
		ScannedAt:  time.Now(),
	}

	before, err := os.Stat(path)
	require.NoError(t, err)
	cache.ScanResults.Files[0].FileID = paths.FileID(before)
	cache.ScanResults.Files[0].ModTime = before.ModTime().Format(time.RFC3339Nano)
	manager, err := session.NewManager()
	require.NoError(t, err)
	require.NoError(t, manager.Save(cache))
	cfg.Scan.MaxDepth = 3
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	configPath, err := paths.ConfigFile()
	require.NoError(t, err)
	require.NoError(t, config.Save(cfg, configPath))
	cfg, err = config.Load("")
	require.NoError(t, err)
	msg := runCleanCmd(t.Context(), cfg, cache, "deep", nil)().(cleanCompleteMsg)

	require.Truef(t, msg.Success, "clean command failed: %s", msg.Error)
	assert.Zero(t, msg.FilesDeleted)
	assert.Equal(t, 1, msg.FilesTruncated)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Zero(t, info.Size())
	updated, _ := NewModel().handleCleanComplete(msg)
	assert.Contains(t, updated.(Model).renderComplete(), "Files Deleted:  0")
	assert.Contains(t, updated.(Model).renderComplete(), "Files Truncated: 1")
}

func TestScheduleRenderDoesNotRunSystemctl(t *testing.T) {
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "systemctl-called")
	systemctl := filepath.Join(binDir, "systemctl")
	script := "#!/bin/sh\n: > " + marker + "\n"
	require.NoError(t, os.WriteFile(systemctl, []byte(script), 0700))
	t.Setenv("PATH", binDir)

	model := NewModel()
	model.mode = ModeSchedule
	model.renderSchedule()

	assert.NoFileExists(t, marker, "schedule status checks must not run during rendering")
}

func TestShowScheduleRefreshesStatusAsynchronously(t *testing.T) {
	model := NewModel()
	updated, cmd := model.showSchedule()

	assert.Equal(t, ModeSchedule, updated.(Model).mode)
	assert.NotNil(t, cmd, "systemd status should be loaded by a tea command")
}

func TestScheduleActionRefreshesAndDisplaysStatus(t *testing.T) {
	model := NewModel()
	model.mode = ModeSchedule
	updated, refresh := model.Update(timerCommandMsg{success: true, message: "Successfully enabled timers"})
	assert.NotNil(t, refresh)

	updated, _ = updated.(Model).Update(scheduleStatusMsg{
		scanEnabled: true, scanStatus: "Enabled & Active",
		cleanEnabled: true, cleanStatus: "Enabled (Inactive)",
		daemonStatus: "Disabled",
	})
	screen := updated.(Model).renderSchedule()
	assert.Contains(t, screen, "Enabled & Active")
	assert.Contains(t, screen, "Enabled (Inactive)")
}

func TestNoDebugLogCreatedAtStartup(t *testing.T) {
	if os.Getenv("MOONBIT_STARTUP_CHILD") == "1" {
		return
	}

	cacheHome := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestNoDebugLogCreatedAtStartup$")
	env := make([]string, 0, len(os.Environ()))
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "MOONBIT_STARTUP_CHILD=") ||
			strings.HasPrefix(entry, "XDG_CACHE_HOME=") || strings.HasPrefix(entry, "HOME=") {
			continue
		}
		env = append(env, entry)
	}
	cmd.Env = append(env, "MOONBIT_STARTUP_CHILD=1", "XDG_CACHE_HOME="+cacheHome, "HOME="+cacheHome)
	require.NoError(t, cmd.Run())
	assert.NoFileExists(t, filepath.Join(cacheHome, "moonbit", "debug.log"))
}

func TestScanCompleteReportsPartialCategoryFailures(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sessionMgr, err := session.NewManager()
	require.NoError(t, err)
	require.NoError(t, sessionMgr.Save(&config.SessionCache{
		ScanResults: &config.Category{Files: []config.FileInfo{{Path: "/tmp/found"}}},
		TotalFiles:  1,
		ScannedAt:   time.Now(),
	}))

	model := NewModel()
	updated, _ := model.handleScanComplete(scanCompleteMsg{
		Success:    true,
		Warning:    "Partial scan; some categories could not be scanned: Broken Cache: read failed",
		Categories: []config.Category{{Name: "Working Cache", FileCount: 1}},
	})

	result := updated.(Model)
	assert.Equal(t, ModeSelect, result.mode)
	assert.Contains(t, result.renderSelect(), "Partial scan; some categories could not be scanned: Broken Cache: read failed")
}

func TestLateCompletionPreservesNewSessionCache(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	sessionMgr, err := session.NewManager()
	assert.NoError(t, err)
	assert.NoError(t, sessionMgr.Save(&config.SessionCache{
		ScanResults: &config.Category{Name: "Test"},
		ScannedAt:   time.Now(),
	}))

	model := NewModel()
	updated, cmd := model.handleCleanComplete(cleanCompleteMsg{
		Success:      true,
		FilesDeleted: 1,
		BytesFreed:   10,
	})

	assert.Nil(t, cmd)
	assert.Equal(t, ModeComplete, updated.(Model).mode)
	assert.True(t, sessionMgr.Exists())
}

func TestParseScanResultsWithCategories(t *testing.T) {
	model := NewModel()

	// Test with fresh categories from scan
	categories := []config.Category{
		{Name: "Pacman Cache", FileCount: 364, Size: 690600000},
		{Name: "Yay Cache", FileCount: 13, Size: 171400000},
		{Name: "Thumbnails", FileCount: 910, Size: 19400000},
	}

	model.parseScanResults(nil, categories)

	assert.Len(t, model.categories, 3)
	assert.Equal(t, "Pacman Cache", model.categories[0].Name)
	assert.Equal(t, 364, model.categories[0].Files)
	assert.True(t, model.categories[0].Enabled)

	// Check sizes are humanized
	assert.Contains(t, model.categories[0].Size, "MB")
}

func TestParseScanResultsWithCache(t *testing.T) {
	model := NewModel()

	// Create cache with aggregated data
	cache := &config.SessionCache{
		ScanResults: &config.Category{
			Name: "Total",
			Files: []config.FileInfo{
				{Path: "/var/cache/pacman/pkg/test.tar.zst", Size: 1024},
				{Path: "/home/user/.cache/yay/test.tar.zst", Size: 2048},
			},
			FileCount: 2,
			Size:      3072,
		},
		TotalSize:  3072,
		TotalFiles: 2,
	}

	// Parse with cache but no fresh categories
	model.parseScanResults(cache, nil)

	// Should create at least one category
	assert.NotEmpty(t, model.categories)

	var pacman CategoryInfo
	for _, category := range model.categories {
		if category.Name == "Pacman Cache" {
			pacman = category
			break
		}
	}
	assert.Equal(t, "Pacman Cache", pacman.Name)
	assert.Equal(t, 1, pacman.Files)
	assert.Equal(t, "1.0 KB", pacman.Size)
}

func TestParseScanResultsWithCacheUsesCategoryProvenance(t *testing.T) {
	model := NewModel()
	model.cfg = &config.Config{
		Categories: []config.Category{
			{Name: "Flatpak App Caches", Paths: []string{"/home/user/.var/app/*/cache"}, Risk: config.Medium},
		},
	}
	cache := &config.SessionCache{
		ScanResults: &config.Category{
			Name: "Total",
			Files: []config.FileInfo{
				{
					Path:             "/home/user/.var/app/org.example.App/cache/tmp/cache.bin",
					Size:             4096,
					CategoryName:     "Flatpak App Caches",
					CategoryRisk:     config.Medium,
					CategorySelected: false,
				},
			},
		},
		TotalSize:  4096,
		TotalFiles: 1,
	}

	model.parseScanResults(cache, nil)

	require.Len(t, model.categories, 1)
	assert.Equal(t, "Flatpak App Caches", model.categories[0].Name)
	assert.Equal(t, 1, model.categories[0].Files)
	assert.Equal(t, "4.0 KB", model.categories[0].Size)
}

func TestParseScanResultsEmpty(t *testing.T) {
	model := NewModel()

	// Test with no data
	model.parseScanResults(nil, nil)

	assert.Empty(t, model.categories)
	assert.Equal(t, 0, model.selectedCount)
}

func TestBuildFilteredCacheUsesCategoryProvenance(t *testing.T) {
	model := NewModel()
	model.cfg = &config.Config{
		Categories: []config.Category{
			{Name: "Safe Cache", Paths: []string{"/broad"}, Risk: config.Low, Selected: true},
			{Name: "Deep Cache", Paths: []string{"/broad"}, Risk: config.Medium, Selected: false},
		},
	}
	model.categories = []CategoryInfo{
		{Name: "Safe Cache", Enabled: true},
		{Name: "Deep Cache", Enabled: false},
	}
	model.scanResults = &config.SessionCache{
		ScanResults: &config.Category{
			Name: "Total",
			Files: []config.FileInfo{
				{Path: "/not-under-config/safe.tmp", Size: 10, CategoryName: "Safe Cache", CategoryRisk: config.Low, CategorySelected: true},
				{Path: "/broad/deep.tmp", Size: 20, CategoryName: "Deep Cache", CategoryRisk: config.Medium, CategorySelected: false},
			},
		},
		ScannedAt: time.Now(),
	}

	filtered := model.buildFilteredCache()

	require.NotNil(t, filtered)
	require.NotNil(t, filtered.ScanResults)
	require.Len(t, filtered.ScanResults.Files, 1)
	assert.Equal(t, "/not-under-config/safe.tmp", filtered.ScanResults.Files[0].Path)
	assert.Equal(t, uint64(10), filtered.TotalSize)
}

func TestLegacyCachePathMatchingUsesGlobRootsAndComponentBoundaries(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "app-one", "cache")
	require.NoError(t, os.MkdirAll(root, 0755))
	model := NewModel()
	model.cfg = &config.Config{Categories: []config.Category{{
		Name: "Glob Cache", Paths: []string{filepath.Join(base, "app-*", "cache")}, Action: config.ActionTruncate,
	}}}
	model.categories = []CategoryInfo{{Name: "Glob Cache", Enabled: true}}
	cache := &config.SessionCache{ScanResults: &config.Category{Files: []config.FileInfo{
		{Path: filepath.Join(root, "nested", "active.log")},
		{Path: root + "-old/keep.log"},
	}}, TotalFiles: 2}

	model.parseScanResults(cache, nil)
	require.Len(t, model.categories, 1)
	assert.Equal(t, "Glob Cache", model.categories[0].Name)
	assert.Equal(t, 1, model.categories[0].Files)

	model.scanResults = cache
	filtered := model.buildFilteredCache()
	require.Len(t, filtered.ScanResults.Files, 1)
	assert.Equal(t, filepath.Join(root, "nested", "active.log"), filtered.ScanResults.Files[0].Path)
	deleted, truncated := model.selectedCleanActionCounts()
	assert.Zero(t, deleted)
	assert.Equal(t, 1, truncated)
}

func TestUICategoryPathExistsMatchesGlobPaths(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := filepath.Join(tempDir, "app", "cache")
	assert.NoError(t, os.MkdirAll(cacheDir, 0755))

	category := config.Category{
		Name:  "Glob Cache",
		Paths: []string{filepath.Join(tempDir, "*", "cache")},
	}

	assert.True(t, uiCategoryPathExists(category))
}

func TestCalculateSelectedSize(t *testing.T) {
	model := NewModel()
	model.parseScanResults(nil, []config.Category{{Name: "A", FileCount: 1, Size: 1 << 20}, {Name: "B", FileCount: 1, Size: 1 << 30}, {Name: "C", FileCount: 1, Size: 512 << 10}})
	model.categories[1].Enabled = false
	assert.Equal(t, "1.5 MB", model.calculateSelectedSize())
}

func TestHumanizeBytesUI(t *testing.T) {
	tests := []struct {
		name     string
		bytes    uint64
		expected string
	}{
		{"Zero", 0, "0 B"},
		{"Bytes", 100, "100 B"},
		{"KB", 1024, "1.0 KB"},
		{"MB", 1048576, "1.0 MB"},
		{"GB", 1073741824, "1.0 GB"},
		{"Large GB", 5368709120, "5.0 GB"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := utils.HumanizeBytes(tt.bytes)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestScanCompleteMsg(t *testing.T) {
	// Test success message
	msg := scanCompleteMsg{
		Success: true,
		Categories: []config.Category{
			{Name: "Test", FileCount: 10, Size: 1024},
		},
		TotalSize:  1024,
		TotalFiles: 10,
	}

	assert.True(t, msg.Success)
	assert.Len(t, msg.Categories, 1)
	assert.Equal(t, uint64(1024), msg.TotalSize)

	// Test error message
	errMsg := scanCompleteMsg{
		Success: false,
		Error:   "test error",
	}

	assert.False(t, errMsg.Success)
	assert.Equal(t, "test error", errMsg.Error)
}

func TestLoadSessionCache(t *testing.T) {
	model := NewModel()

	// Try to load cache (may not exist, that's OK)
	cache, err := model.loadSessionCache()

	// We just verify the function doesn't panic
	// Error is expected if no cache exists
	if err == nil {
		assert.NotNil(t, cache)
	} else {
		assert.Error(t, err)
	}
}

func TestSaveSessionCacheCreatesDirectory(t *testing.T) {
	// Create test cache
	cache := &config.SessionCache{
		TotalSize:  1024,
		TotalFiles: 10,
		ScannedAt:  time.Now(),
	}

	// Save should create directory if it doesn't exist
	sessionMgr, err := session.NewManager()
	if err != nil {
		t.Fatalf("Failed to create session manager: %v", err)
	}

	err = sessionMgr.Save(cache)

	// May fail if permissions don't allow, but shouldn't panic
	if err == nil {
		// Verify file was created using session manager
		assert.True(t, sessionMgr.Exists())
	}
}

func TestCancelWaitsForWorkerAndIgnoresLateTick(t *testing.T) {
	t.Setenv("MOONBIT_HOME", t.TempDir())
	m := NewModel()
	started, cmd := m.startScan()
	m = started.(Model)
	first := m.progress
	first.publish(scanProgressMsg{Phase: "Cache", FilesScanned: 100})
	first.publish(scanProgressMsg{Phase: "Cache", FilesScanned: 200})
	state, next := m.Update(first)
	m = state.(Model)
	require.NotNil(t, next)
	require.Equal(t, 200, m.filesScanned)
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	require.Equal(t, ModeScanProgress, m.mode)
	require.Contains(t, m.currentPhase, "Cancelling")
	result := cmd().(tea.BatchMsg)[0]()
	state, _ = m.Update(result)
	m = state.(Model)
	require.False(t, m.scanActive)
	require.Contains(t, m.scanError, "cancelled")
	manager, err := session.NewManager()
	require.NoError(t, err)
	require.False(t, manager.Exists())
	started, _ = m.startScan()
	m = started.(Model)
	defer m.cancel()
	state, next = m.Update(first)
	require.Nil(t, next)
	require.Zero(t, state.(Model).filesScanned)
}

func filePreviewModel(fontFiles int) Model {
	m := NewModel()
	m.mode = ModeSelect
	m.categories = []CategoryInfo{
		{Name: "Font Cache", Enabled: true, Files: fontFiles, Size: "1 KB"},
		{Name: "Pacman Cache", Enabled: true, Files: 1, Size: "1 KB"},
	}
	files := []config.FileInfo{{Path: "/var/cache/pacman/pkg/x.pkg.tar.zst", Size: 1024, CategoryName: "Pacman Cache"}}
	for i := 0; i < fontFiles; i++ {
		files = append(files, config.FileInfo{Path: "/home/u/.cache/fontconfig/f" + strconv.Itoa(i), Size: 1, CategoryName: "Font Cache"})
	}
	m.scanResults = &config.SessionCache{ScanResults: &config.Category{Files: files}}
	return m
}

func pressKey(m Model, key tea.KeyMsg) Model {
	updated, _ := m.Update(key)
	return updated.(Model)
}

var shiftX = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'X'}}

func TestFilePreviewPopupIsModal(t *testing.T) {
	m := pressKey(filePreviewModel(2), shiftX)
	require.True(t, m.filePreviewOpen)

	// Arrows and Space go to the popup, not the category list underneath.
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyDown})
	m = pressKey(m, tea.KeyMsg{Type: tea.KeySpace})
	assert.Equal(t, 0, m.menuIndex)
	assert.True(t, m.categories[0].Enabled)
	assert.Equal(t, ModeSelect, m.mode)

	m = pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	assert.False(t, m.filePreviewOpen)
	assert.Equal(t, ModeSelect, m.mode, "Esc closes the popup before leaving the screen")

	m = pressKey(pressKey(m, shiftX), shiftX)
	assert.False(t, m.filePreviewOpen)
}

func TestFilePreviewOnlyOpensOnACategory(t *testing.T) {
	m := filePreviewModel(2)
	m.menuIndex = len(m.categories) // Select All row
	assert.False(t, pressKey(m, shiftX).filePreviewOpen)

	m.mode = ModeWelcome
	m.menuIndex = 0
	assert.False(t, pressKey(m, shiftX).filePreviewOpen)
}

func TestFilePreviewListsHighlightedCategoryOnly(t *testing.T) {
	m := filePreviewModel(2)
	m.menuIndex = 1
	files := m.previewFiles()
	require.Len(t, files, 1)
	assert.Equal(t, "/var/cache/pacman/pkg/x.pkg.tar.zst", files[0].Path)
}

func TestFilePreviewInterleavedCache(t *testing.T) {
	m := filePreviewModel(20)
	m.cfg = &config.Config{Categories: []config.Category{{Name: "Font Cache"}, {Name: "Pacman Cache"}}}
	files := m.scanResults.ScanResults.Files
	files[0], files[10] = files[10], files[0]
	m.scanResults.TotalFiles = len(files)
	m.parseScanResults(m.scanResults, nil)
	m = pressKey(pressKey(m, shiftX), tea.KeyMsg{Type: tea.KeyEnd})
	page := m.previewFiles()
	require.Len(t, page, m.previewBodyHeight())
	for _, file := range page {
		require.Equal(t, "Font Cache", file.CategoryName)
	}
	require.Equal(t, files[20], page[len(page)-1])
}

func TestFilePreviewScrollClamps(t *testing.T) {
	m := pressKey(filePreviewModel(100), shiftX)
	page := m.previewBodyHeight()

	m = pressKey(m, tea.KeyMsg{Type: tea.KeyUp})
	assert.Equal(t, 0, m.filePreviewOffset)
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyEnd})
	assert.Equal(t, 100-page, m.filePreviewOffset)
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyPgDown})
	assert.Equal(t, 100-page, m.filePreviewOffset)
	assert.Contains(t, m.renderFilePreview(), "f99")
	assert.Contains(t, m.renderFilePreview(), "of 100")
}

func TestFilePreviewOverlayKeepsScreenAroundPopup(t *testing.T) {
	m := filePreviewModel(2)
	m.width, m.height = 100, 30
	base := strings.Split(m.View(), "\n")

	m.filePreviewOpen = true
	over := strings.Split(m.View(), "\n")
	require.Len(t, over, len(base), "popup must not change the screen height")
	assert.Equal(t, base[0], over[0], "rows above the popup are untouched")
	assert.Equal(t, base[len(base)-1], over[len(over)-1], "rows below the popup are untouched")
	joined := strings.Join(over, "\n")
	assert.Contains(t, joined, "fontconfig/f1")
	assert.NotContains(t, joined, "x.pkg.tar.zst")
	for _, line := range over {
		assert.LessOrEqual(t, ansi.StringWidth(line), m.width)
	}
}

func TestUICleanupRequiresSameConfigAndScan(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MOONBIT_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	cf, err := paths.ConfigFile()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(cf), 0700))
	require.NoError(t, os.WriteFile(cf, []byte("[invalid"), 0600))
	bad := NewModel()
	require.Error(t, bad.configError)
	require.Nil(t, bad.cfg)
	require.Contains(t, bad.View(), "Cannot load configuration")
	path := filepath.Join(home, "keep")
	require.NoError(t, os.WriteFile(path, []byte("safe"), 0600))
	cfg := config.DefaultConfig()
	cfg.Categories = []config.Category{{Name: "Example", Paths: []string{path}, Selected: true},
		{Name: "Medium", Paths: []string{path}, Risk: config.Medium, Selected: true},
		{Name: config.SessionHistory, Paths: []string{path}, Selected: true}}
	require.NoError(t, config.Save(cfg, cf))
	model := NewModel()
	require.NoError(t, model.configError)
	msg := runScanCmd(t.Context(), model.cfg, "quick", nil)().(scanCompleteMsg)
	require.True(t, msg.Success, msg.Error)
	require.Equal(t, 1, msg.TotalFiles)
	manager, err := session.NewManager()
	require.NoError(t, err)
	later := *msg.Cache
	later.ScannedAt = later.ScannedAt.Add(time.Second)
	require.NoError(t, manager.Save(&later))
	updated, _ := model.handleScanComplete(msg)
	require.Same(t, msg.Cache, updated.(Model).scanResults)
	result := runCleanCmd(t.Context(), model.cfg, msg.Cache, "quick", nil)().(cleanCompleteMsg)
	require.Contains(t, result.Error, "replaced")
	require.NoError(t, manager.Save(msg.Cache))
	cfg.Categories[0].Action = config.ActionTruncate
	require.NoError(t, config.Save(cfg, cf))
	result = runCleanCmd(t.Context(), model.cfg, msg.Cache, "quick", nil)().(cleanCompleteMsg)
	require.Contains(t, result.Error, "Configuration changed")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "safe", string(data))
	require.True(t, manager.Exists())
}

func TestSmallTerminalSelectionAndResults(t *testing.T) {
	m := filePreviewModel(100)
	for i := 0; i < 20; i++ {
		m.categories = append(m.categories, CategoryInfo{Name: "Category " + strconv.Itoa(i), Enabled: true})
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = updated.(Model)
	m.updateSelectedCount()
	m.scanResults.TotalFiles = 101
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyPgDown})
	require.Positive(t, m.menuIndex)
	require.LessOrEqual(t, len(strings.Split(m.View(), "\n")), 24)
	for m.menuIndex < m.maxMenuIndex() {
		m = pressKey(m, tea.KeyMsg{Type: tea.KeyDown})
		require.Contains(t, ansi.Strip(m.View()), "> ")
	}
	require.Contains(t, ansi.Strip(m.View()), "> ← Back")
	m = pressKey(pressKey(m, tea.KeyMsg{Type: tea.KeyUp}), tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, ModeConfirm, m.mode)
	require.LessOrEqual(t, len(strings.Split(m.View(), "\n")), 24)
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyEnd})
	require.Contains(t, m.View(), "Category 19")
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	require.Equal(t, ModeSelect, m.mode)
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyHome})
	require.Zero(t, m.menuIndex)
	m = pressKey(pressKey(m, tea.KeyMsg{Type: tea.KeyEnd}), tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, ModeResults, m.mode)
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyEnd})
	require.Contains(t, m.View(), "Category 19")
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyPgUp})
	require.NotContains(t, m.View(), "Category 19")
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyHome})
	require.Contains(t, m.View(), "Font Cache")
}

func TestTUIReviewCancelAndApply(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MOONBIT_HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root+"/config")
	t.Setenv("XDG_CACHE_HOME", root+"/cache")
	t.Setenv("XDG_DATA_HOME", root+"/data")
	cfg := config.DefaultConfig()
	cfg.Categories = nil
	for _, name := range []string{"keep", "remove"} {
		path := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(path, []byte("data"), 0600))
		cfg.Categories = append(cfg.Categories, config.Category{Name: name, Paths: []string{path}, Selected: true})
	}
	conf, err := paths.ConfigFile()
	require.NoError(t, err)
	require.NoError(t, config.Save(cfg, conf))
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	state, cmd := NewModel().Update(enter)
	scan := state.(Model)
	msg := cmd().(tea.BatchMsg)[0]()
	state, _ = scan.Update(scan.progress)
	require.NotEmpty(t, state.(Model).currentPhase)
	state, _ = state.(Model).Update(msg)
	m := state.(Model)
	require.Equal(t, ModeSelect, m.mode)
	m = pressKey(m, tea.KeyMsg{Type: tea.KeySpace})
	m = pressKey(pressKey(m, tea.KeyMsg{Type: tea.KeyEnd}), tea.KeyMsg{Type: tea.KeyUp})
	m = pressKey(m, enter)
	require.Contains(t, m.View(), "delete 1 file")
	state, cmd = m.Update(enter)
	cancelling := pressKey(state.(Model), tea.KeyMsg{Type: tea.KeyCtrlC})
	require.Equal(t, ModeClean, cancelling.mode)
	state, _ = cancelling.Update(cmd().(tea.BatchMsg)[0]())
	require.Contains(t, state.(Model).cleanError, "cancelled")
	require.FileExists(t, filepath.Join(root, "remove"))
	state, cmd = m.Update(enter)
	running := state.(Model)
	done := cmd().(tea.BatchMsg)[0]()
	state, _ = running.Update(running.progress)
	require.Contains(t, state.(Model).currentPhase, "Processed")
	state, _ = state.(Model).Update(done)
	require.Equal(t, ModeComplete, state.(Model).mode)
	require.Equal(t, 1, state.(Model).cleanFilesDeleted)
	require.NoFileExists(t, filepath.Join(root, "remove"))
	data, err := os.ReadFile(filepath.Join(root, "keep"))
	require.NoError(t, err)
	require.Equal(t, "data", string(data))
}
