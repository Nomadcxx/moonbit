package scanner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Nomadcxx/moonbit/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddFileToStatsStoresFileID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.tmp")
	require.NoError(t, os.WriteFile(path, []byte("cache"), 0600))
	info, err := os.Lstat(path)
	require.NoError(t, err)

	category := &config.Category{Name: "Test Cache"}
	addFileToStats(category, path, info, make(map[string]struct{}))
	require.Len(t, category.Files, 1)

	data, err := json.Marshal(category.Files[0])
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(data, &got))
	fileID, ok := got["file_id"].(string)
	if !ok || fileID == "" {
		t.Fatal("scan result must persist the file identity for mutation checks")
	}
}

func TestAddFileToStatsPreservesSubsecondModTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.tmp")
	require.NoError(t, os.WriteFile(path, []byte("cache"), 0600))
	mtime := time.Date(2026, 9, 29, 10, 11, 12, 345678900, time.Local)
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	info, err := os.Lstat(path)
	require.NoError(t, err)

	category := &config.Category{Name: "Test Cache"}
	addFileToStats(category, path, info, make(map[string]struct{}))
	require.Len(t, category.Files, 1)
	assert.Equal(t, info.ModTime().Format(time.RFC3339Nano), category.Files[0].ModTime)
}

func TestNewScanner(t *testing.T) {
	cfg := &config.Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{
			IgnorePatterns: []string{"node_modules", ".git", ".svn", ".hg"},
			WorkerCount:    4, // Retained legacy TOML setting.
		},
	}

	s := NewScanner(cfg)

	assert.NotNil(t, s)
	assert.NotNil(t, s.filter)
}

func TestExpandPathPattern(t *testing.T) {
	// Test with absolute paths that don't match (returns original pattern)
	result, err := expandPathPattern("/tmp/test/*")
	assert.NoError(t, err)
	assert.NotEmpty(t, result) // Should return something (expanded or original)

	// Test with pattern that doesn't match
	result, err = expandPathPattern("/nonexistent/*")
	assert.NoError(t, err)
	assert.NotEmpty(t, result) // Should return original pattern when no matches

	// Test without wildcard
	result, err = expandPathPattern("/tmp/test")
	assert.NoError(t, err)
	assert.Contains(t, result, "/tmp/test")
}

func TestGetDefaultPaths(t *testing.T) {
	paths := GetDefaultPaths()

	assert.NotEmpty(t, paths)
	assert.Contains(t, paths, "/tmp")
	assert.Contains(t, paths, "/var/tmp")

	// Check for home directory path
	homeDir := os.Getenv("HOME")
	assert.Contains(t, paths, homeDir+"/.cache")
}

func TestScanProgressStruct(t *testing.T) {
	// Test that ScanProgress can be created and used
	progress := ScanProgress{
		Path:         "/tmp/test.log",
		Bytes:        1024,
		FilesScanned: 10,
		DirsScanned:  5,
		CurrentDir:   "/tmp",
	}

	assert.Equal(t, "/tmp/test.log", progress.Path)
	assert.Equal(t, uint64(1024), progress.Bytes)
	assert.Equal(t, 10, progress.FilesScanned)
}

func TestScanCompleteStruct(t *testing.T) {
	// Test that ScanComplete can be created and used
	category := &config.Category{
		Name:  "Test",
		Paths: []string{"/tmp"},
	}

	complete := ScanComplete{
		Category: "Test Category",
		Stats:    category,
		Duration: 2 * time.Second,
	}

	assert.Equal(t, "Test Category", complete.Category)
	assert.Equal(t, category, complete.Stats)
	assert.Equal(t, 2*time.Second, complete.Duration)
}

func TestConfigValidation(t *testing.T) {
	cfg := config.DefaultConfig()

	// Test default configuration is valid
	err := cfg.Validate()
	assert.NoError(t, err)

	// Test invalid configuration
	invalidCfg := &config.Config{}
	invalidCfg.Scan.MaxDepth = 15                 // Invalid value
	invalidCfg.Categories = []config.Category{{}} // Empty category name

	err = invalidCfg.Validate()
	assert.Error(t, err)
}

func TestScannerFilterLogic(t *testing.T) {
	// Test that ignore patterns are correctly filtered
	cfg := &config.Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{
			IgnorePatterns: []string{"node_modules", ".git", ".cache"},
			WorkerCount:    0, // Auto-detect
		},
	}

	s := NewScanner(cfg)

	// Test paths that should match ignore patterns
	assert.True(t, s.filter.MatchString("/home/user/project/node_modules/package"))
	assert.True(t, s.filter.MatchString("/home/user/.git/config"))
	assert.True(t, s.filter.MatchString("/home/user/.cache/file"))

	// Test paths that should NOT match ignore patterns
	assert.False(t, s.filter.MatchString("/home/user/project/src/main.go"))
	assert.False(t, s.filter.MatchString("/tmp/test.log"))
}

func TestScanCategoryWithNoIgnorePatternsIncludesFiles(t *testing.T) {
	tempDir := t.TempDir()
	testFile := tempDir + "/cache.tmp"
	assert.NoError(t, os.WriteFile(testFile, []byte("cache data"), 0644))

	cfg := &config.Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{
			IgnorePatterns: []string{},
			WorkerCount:    1,
		},
	}

	s := NewScanner(cfg)
	category := &config.Category{
		Name:  "Temp Cache",
		Paths: []string{tempDir},
		Risk:  config.Low,
	}
	progressCh := make(chan ScanMsg, 10)

	go s.ScanCategory(context.Background(), category, progressCh)

	var complete *ScanComplete
	for msg := range progressCh {
		if msg.Error != nil {
			t.Fatalf("scan returned error: %v", msg.Error)
		}
		if msg.Complete != nil {
			complete = msg.Complete
		}
	}

	require.NotNil(t, complete)
	require.Equal(t, 1, complete.Stats.FileCount)
	assert.Equal(t, testFile, complete.Stats.Files[0].Path)
}

func TestScanCategoryIncludesSingleFilePath(t *testing.T) {
	tempDir := t.TempDir()
	testFile := tempDir + "/recently-used.xbel"
	assert.NoError(t, os.WriteFile(testFile, []byte("recent file data"), 0644))

	cfg := &config.Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{},
	}

	s := NewScanner(cfg)
	category := &config.Category{
		Name:  "Recent Files",
		Paths: []string{testFile},
		Risk:  config.Medium,
	}
	progressCh := make(chan ScanMsg, 10)

	go s.ScanCategory(context.Background(), category, progressCh)

	var complete *ScanComplete
	for msg := range progressCh {
		if msg.Error != nil {
			t.Fatalf("scan returned error: %v", msg.Error)
		}
		if msg.Complete != nil {
			complete = msg.Complete
		}
	}

	require.NotNil(t, complete)
	require.Equal(t, 1, complete.Stats.FileCount)
	assert.Equal(t, testFile, complete.Stats.Files[0].Path)
}

func TestScanCategoryAppliesIgnoreRulesToSingleFileRoot(t *testing.T) {
	home := t.TempDir()
	ignoredDir := filepath.Join(home, "node_modules")
	if err := os.MkdirAll(ignoredDir, 0755); err != nil {
		t.Fatal(err)
	}
	testFile := filepath.Join(ignoredDir, "cache.tmp")
	if err := os.WriteFile(testFile, []byte("cache"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{}
	cfg.Scan.IgnorePatterns = []string{"node_modules"}
	s := NewScanner(cfg)
	category := &config.Category{Name: "Test Cache", Paths: []string{testFile}}
	progressCh := make(chan ScanMsg, 4)
	go s.ScanCategory(context.Background(), category, progressCh)

	var complete *ScanComplete
	for msg := range progressCh {
		if msg.Error != nil {
			t.Fatal(msg.Error)
		}
		if msg.Complete != nil {
			complete = msg.Complete
		}
	}
	require.NotNil(t, complete)
	assert.Empty(t, complete.Stats.Files)
}

func TestScanCategoryRecordsFileCategoryProvenance(t *testing.T) {
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "cache.bin")
	assert.NoError(t, os.WriteFile(testFile, []byte("cache data"), 0644))

	cfg := &config.Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{
			IgnorePatterns: []string{},
			WorkerCount:    1,
		},
	}

	s := NewScanner(cfg)
	category := &config.Category{
		Name:     "Cursor Cache",
		Paths:    []string{tempDir},
		Risk:     config.Low,
		Selected: true,
	}
	progressCh := make(chan ScanMsg, 10)

	go s.ScanCategory(context.Background(), category, progressCh)

	var complete *ScanComplete
	for msg := range progressCh {
		if msg.Error != nil {
			t.Fatalf("scan returned error: %v", msg.Error)
		}
		if msg.Complete != nil {
			complete = msg.Complete
		}
	}

	require.NotNil(t, complete)
	require.Len(t, complete.Stats.Files, 1)
	assert.Equal(t, "Cursor Cache", complete.Stats.Files[0].CategoryName)
	assert.Equal(t, config.Low, complete.Stats.Files[0].CategoryRisk)
	assert.True(t, complete.Stats.Files[0].CategorySelected)
}

func TestScanCategoryDeduplicatesFilesFromOverlappingPaths(t *testing.T) {
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "cache.tmp")
	require.NoError(t, os.WriteFile(testFile, []byte("cache data"), 0644))

	s := NewScanner(&config.Config{})
	category := &config.Category{Name: "Cache", Paths: []string{tempDir, testFile}}
	progressCh := make(chan ScanMsg, 8)
	s.ScanCategory(context.Background(), category, progressCh)

	var complete *ScanComplete
	for msg := range progressCh {
		require.NoError(t, msg.Error)
		if msg.Complete != nil {
			complete = msg.Complete
		}
	}
	require.NotNil(t, complete)
	assert.Equal(t, 1, complete.Stats.FileCount)
	assert.Len(t, complete.Stats.Files, 1)
	assert.Equal(t, uint64(len("cache data")), complete.Stats.Size)
}

func BenchmarkScanCategoryCompiledRules(b *testing.B) {
	tempDir := b.TempDir()
	for i := 0; i < 256; i++ {
		path := filepath.Join(tempDir, fmt.Sprintf("cache-%03d.tmp", i))
		if err := os.WriteFile(path, []byte("cache data"), 0644); err != nil {
			b.Fatal(err)
		}
	}

	s := NewScanner(&config.Config{})
	category := &config.Category{
		Name:            "Cache",
		Paths:           []string{tempDir},
		Filters:         []string{`\.tmp$`, `\.cache$`, `cache-`, `never-match`},
		ExcludePatterns: []string{`/excluded/`, `never-exclude`},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		progressCh := make(chan ScanMsg, 8)
		s.ScanCategory(context.Background(), category, progressCh)
		for range progressCh {
		}
	}
}

func TestAppCacheCategoryExcludesSteamFlatpakCache(t *testing.T) {
	home := t.TempDir()
	normalCacheFile := filepath.Join(home, ".var", "app", "org.example.App", "cache", "tmp", "normal.tmp")
	steamCacheFile := filepath.Join(home, ".var", "app", "com.valvesoftware.Steam", "cache", "tmp", "steam.tmp")
	assert.NoError(t, os.MkdirAll(filepath.Dir(normalCacheFile), 0755))
	assert.NoError(t, os.MkdirAll(filepath.Dir(steamCacheFile), 0755))
	assert.NoError(t, os.WriteFile(normalCacheFile, []byte("normal"), 0644))
	assert.NoError(t, os.WriteFile(steamCacheFile, []byte("steam"), 0644))

	var flatpak config.Category
	for _, category := range config.AppCacheCategories(filepath.ToSlash(home)) {
		if category.Name == "Flatpak App Caches" {
			flatpak = category
			break
		}
	}
	require.NotEmpty(t, flatpak.Name)

	cfg := &config.Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{
			IgnorePatterns: []string{},
			WorkerCount:    1,
		},
	}
	s := NewScanner(cfg)
	progressCh := make(chan ScanMsg, 10)

	go s.ScanCategory(context.Background(), &flatpak, progressCh)

	var complete *ScanComplete
	for msg := range progressCh {
		if msg.Error != nil {
			t.Fatalf("scan returned error: %v", msg.Error)
		}
		if msg.Complete != nil {
			complete = msg.Complete
		}
	}

	require.NotNil(t, complete)
	require.Len(t, complete.Stats.Files, 1)
	assert.Equal(t, filepath.ToSlash(normalCacheFile), filepath.ToSlash(complete.Stats.Files[0].Path))
}

func TestShouldIncludeFile(t *testing.T) {
	cfg := &config.Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{
			IgnorePatterns: []string{},
			WorkerCount:    0, // Auto-detect
		},
	}

	s := NewScanner(cfg)

	// Create mock file info
	fileInfo := &mockFileInfo{name: "test.log", isDir: false}
	dirInfo := &mockFileInfo{name: "testdir", isDir: true}

	// Test 1: Directories should always be excluded
	emptyCategory := &config.Category{}
	assert.False(t, s.shouldIncludeFile("/tmp/testdir", dirInfo, emptyCategory))

	// Test 2: Files with no filters should be included
	assert.True(t, s.shouldIncludeFile("/tmp/test.log", fileInfo, emptyCategory))

	// Invalid filters stay excluded until corrected in the configuration.
	invalidFilters := &config.Category{Filters: []string{"["}}
	assert.False(t, s.shouldIncludeFile("/tmp/test.log", fileInfo, invalidFilters))

	// Test 3: Files matching at least one filter should be included (OR logic)
	categoryWithFilters := &config.Category{Filters: []string{`\.log$`, `\.tmp$`}}
	assert.True(t, s.shouldIncludeFile("/tmp/test.log", fileInfo, categoryWithFilters))

	fileInfo2 := &mockFileInfo{name: "test.tmp", isDir: false}
	assert.True(t, s.shouldIncludeFile("/tmp/test.tmp", fileInfo2, categoryWithFilters))

	// Test 4: Files not matching any filter should be excluded
	fileInfo3 := &mockFileInfo{name: "test.txt", isDir: false}
	assert.False(t, s.shouldIncludeFile("/tmp/test.txt", fileInfo3, categoryWithFilters))

	// Test 5: Multiple filters with OR logic
	categoryWithFilters2 := &config.Category{Filters: []string{`\.log$`, `\.txt$`, `\.bak$`}}
	assert.True(t, s.shouldIncludeFile("/tmp/test.log", fileInfo, categoryWithFilters2))
	assert.True(t, s.shouldIncludeFile("/tmp/test.txt", fileInfo3, categoryWithFilters2))

	fileInfo4 := &mockFileInfo{name: "test.bak", isDir: false}
	assert.True(t, s.shouldIncludeFile("/tmp/test.bak", fileInfo4, categoryWithFilters2))

	fileInfo5 := &mockFileInfo{name: "test.dat", isDir: false}
	assert.False(t, s.shouldIncludeFile("/tmp/test.dat", fileInfo5, categoryWithFilters2))

	// Test 6: Age-based filtering
	oldFile := &mockFileInfo{name: "old.txt", isDir: false, modTime: time.Now().Add(-60 * 24 * time.Hour)} // 60 days old
	newFile := &mockFileInfo{name: "new.txt", isDir: false, modTime: time.Now().Add(-15 * 24 * time.Hour)} // 15 days old

	categoryWithAge := &config.Category{MinAgeDays: 30} // Only files older than 30 days
	assert.True(t, s.shouldIncludeFile("/tmp/old.txt", oldFile, categoryWithAge))
	assert.False(t, s.shouldIncludeFile("/tmp/new.txt", newFile, categoryWithAge))

	// Test 7: Path-aware filters should match files inside filtered directories
	pathFilteredCategory := &config.Category{Filters: []string{`/cache/`}}
	assert.True(t, s.shouldIncludeFile("/tmp/app/cache/data.bin", fileInfo3, pathFilteredCategory))

	// Test 8: Category exclude patterns should override matching filters
	categoryWithExcludes := &config.Category{
		Filters:         []string{`\.tmp$`},
		ExcludePatterns: []string{`(?i)/steam/`, `(?i)/huggingface/`},
	}
	assert.False(t, s.shouldIncludeFile("/tmp/app/Steam/cache/file.tmp", fileInfo3, categoryWithExcludes))
	assert.False(t, s.shouldIncludeFile("/tmp/app/huggingface/cache/file.tmp", fileInfo3, categoryWithExcludes))
	assert.True(t, s.shouldIncludeFile("/tmp/app/normal/cache/file.tmp", fileInfo3, categoryWithExcludes))
}

// mockFileInfo implements os.FileInfo for testing
type mockFileInfo struct {
	name    string
	isDir   bool
	mode    os.FileMode
	modTime time.Time
}

func (m *mockFileInfo) Name() string { return m.name }
func (m *mockFileInfo) Size() int64  { return 1024 }

// Mode must agree with IsDir the way a real os.FileInfo does; the scanner relies
// on Mode().IsRegular() to reject anything that is not a plain file.
func (m *mockFileInfo) Mode() os.FileMode {
	if m.mode != 0 {
		return m.mode
	}
	if m.isDir {
		return os.ModeDir | 0755
	}
	return 0644
}
func (m *mockFileInfo) ModTime() time.Time {
	if m.modTime.IsZero() {
		return time.Now()
	}
	return m.modTime
}
func (m *mockFileInfo) IsDir() bool      { return m.isDir }
func (m *mockFileInfo) Sys() interface{} { return nil }

func TestNewScannerWithFs(t *testing.T) {
	cfg := &config.Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{
			IgnorePatterns: []string{"node_modules"},
			WorkerCount:    0, // Auto-detect
		},
	}

	fs := &OsFileSystem{}
	s := NewScannerWithFs(cfg, fs)

	assert.NotNil(t, s)
	assert.Equal(t, fs, s.fs)
	assert.NotNil(t, s.filter)
}

func TestWalkDirectoryWithRules_NonexistentPath(t *testing.T) {
	cfg := &config.Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{
			IgnorePatterns: []string{},
			WorkerCount:    0, // Auto-detect
		},
	}

	s := NewScanner(cfg)
	category := &config.Category{Name: "Test"}
	progressCh := make(chan ScanMsg, 10)
	ctx := context.Background()

	// Test with nonexistent path (should return nil, not error)
	err := s.walkDirectoryWithRules(ctx, "/nonexistent/path/that/does/not/exist", category, progressCh, compileCategoryRules(category), make(map[string]struct{}))
	assert.NoError(t, err)
}

func TestDefaultIgnorePatternsMatchPathComponents(t *testing.T) {
	root := t.TempDir()
	keep := []string{
		filepath.Join(root, ".cargo", "git", "db", "crate.crate"),
		filepath.Join(root, ".cache", "digitizer", "innocent.bin"),
		filepath.Join(root, "svn-mirror", "innocent.bin"),
	}
	drop := []string{
		filepath.Join(root, ".git", "objects", "pack.bin"),
		filepath.Join(root, "node_modules", "pkg", "index.js"),
	}
	for _, path := range append(append([]string{}, keep...), drop...) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte("x"), 0644))
	}

	cfg := &config.Config{}
	cfg.Scan.IgnorePatterns = config.DefaultConfig().Scan.IgnorePatterns
	s := NewScanner(cfg)
	category := &config.Category{Name: "Test", Paths: []string{root}}
	progressCh := make(chan ScanMsg, 8)
	go s.ScanCategory(context.Background(), category, progressCh)

	var complete *ScanComplete
	for msg := range progressCh {
		require.NoError(t, msg.Error)
		if msg.Complete != nil {
			complete = msg.Complete
		}
	}
	require.NotNil(t, complete)

	found := map[string]bool{}
	for _, file := range complete.Stats.Files {
		found[file.Path] = true
	}
	for _, path := range keep {
		assert.True(t, found[path], "should keep %s", path)
	}
	for _, path := range drop {
		assert.False(t, found[path], "should skip %s", path)
	}
}

type countingFS struct {
	OsFileSystem
	walks int
}

func (fs *countingFS) Walk(root string, fn filepath.WalkFunc) error {
	fs.walks++
	return fs.OsFileSystem.Walk(root, fn)
}

func TestCoveredRootsAndEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	child := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(child, 0700))
	for i := range 200 {
		require.NoError(t, os.WriteFile(filepath.Join(child, fmt.Sprint(i)), nil, 0600))
	}
	fs := &countingFS{}
	ch := make(chan ScanMsg, 8)
	go NewScannerWithFs(&config.Config{}, fs).ScanCategory(t.Context(), &config.Category{Paths: []string{dir + "/*", child, dir, dir}}, ch)
	var updates, files int
	for msg := range ch {
		require.NoError(t, msg.Error)
		if msg.Progress != nil {
			updates++
		}
		if msg.Complete != nil {
			files = msg.Complete.Stats.FileCount
		}
	}
	require.Equal(t, 1, fs.walks)
	require.Equal(t, 200, files)
	require.Equal(t, 2, updates)
}

func TestCurrentDirectoryDoesNotCoverSibling(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("work", 0700))
	require.NoError(t, os.Mkdir("sibling", 0700))
	require.NoError(t, os.WriteFile("sibling/file", nil, 0600))
	t.Chdir("work")
	ch := make(chan ScanMsg, 1)
	NewScanner(&config.Config{}).ScanCategory(t.Context(), &config.Category{Paths: []string{".", "../sibling"}}, ch)
	msg := <-ch
	require.NoError(t, msg.Error)
	require.NotNil(t, msg.Complete)
	require.Len(t, msg.Complete.Stats.Files, 1)
	require.Equal(t, "../sibling/file", msg.Complete.Stats.Files[0].Path)
}
