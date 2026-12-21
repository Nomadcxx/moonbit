package scanner

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/Nomadcxx/moonbit/internal/config"
	"github.com/Nomadcxx/moonbit/internal/paths"
	"github.com/karrick/godirwalk"
	"github.com/spf13/afero"
)

// FileSystem provides an abstraction for filesystem operations
type FileSystem interface {
	Stat(name string) (os.FileInfo, error)
	Walk(root string, walkFunc filepath.WalkFunc) error
	ReadDir(dirname string) ([]os.FileInfo, error)
}

// OsFileSystem implements FileSystem for real OS filesystem using godirwalk
type OsFileSystem struct{}

func (fs *OsFileSystem) Stat(name string) (os.FileInfo, error) {
	return os.Stat(name)
}

func (fs *OsFileSystem) Walk(root string, walkFunc filepath.WalkFunc) error {
	return godirwalk.Walk(root, &godirwalk.Options{
		FollowSymbolicLinks: false,
		AllowNonDirectory:   false,
		Unsorted:            false,
		Callback: func(osPathname string, de *godirwalk.Dirent) error {
			// Lstat, not Stat. Stat reports a symlink's target, so a link would be
			// collected as a regular file carrying the target's size -- inflating
			// reported totals and handing the cleaner a path outside the tree
			// being scanned.
			info, err := os.Lstat(osPathname)
			if err != nil {
				return walkFunc(osPathname, nil, err)
			}
			return walkFunc(osPathname, info, nil)
		},
	})
}

func (fs *OsFileSystem) ReadDir(dirname string) ([]os.FileInfo, error) {
	entries, err := afero.ReadDir(afero.NewOsFs(), dirname)
	if err != nil {
		return nil, err
	}
	// Convert []afero.FileInfo to []os.FileInfo
	result := make([]os.FileInfo, len(entries))
	copy(result, entries)
	return result, nil
}

// AferoFileSystem implements FileSystem for afero filesystems
type AferoFileSystem struct {
	fs afero.Fs
}

func NewAferoFileSystem(fs afero.Fs) *AferoFileSystem {
	return &AferoFileSystem{fs: fs}
}

func (fs *AferoFileSystem) Stat(name string) (os.FileInfo, error) {
	return fs.fs.Stat(name)
}

func (fs *AferoFileSystem) Walk(root string, walkFunc filepath.WalkFunc) error {
	return afero.Walk(fs.fs, root, walkFunc)
}

func (fs *AferoFileSystem) ReadDir(dirname string) ([]os.FileInfo, error) {
	return afero.ReadDir(fs.fs, dirname)
}

// ScanProgress represents progress updates during scanning
type ScanProgress struct {
	Path         string
	Bytes        uint64
	FilesScanned int
	DirsScanned  int
	CurrentDir   string
}

// ScanComplete represents the completion of a category scan
type ScanComplete struct {
	Category string
	Stats    *config.Category
	Duration time.Duration
}

// ScanMsg represents messages from the scanner
type ScanMsg struct {
	Progress *ScanProgress
	Complete *ScanComplete
	Error    error
}

// Scanner handles directory scanning for cleanup
type Scanner struct {
	filter *regexp.Regexp
	fs     FileSystem
}

// NewScanner creates a new scanner instance
func NewScanner(cfg *config.Config) *Scanner {
	return &Scanner{
		filter: config.CompileIgnoreFilter(cfg.Scan.IgnorePatterns),
		fs:     &OsFileSystem{},
	}
}

// NewScannerWithFs creates a new scanner instance with a specific filesystem
func NewScannerWithFs(cfg *config.Config, fs FileSystem) *Scanner {
	return &Scanner{
		filter: config.CompileIgnoreFilter(cfg.Scan.IgnorePatterns),
		fs:     fs,
	}
}

func (s *Scanner) isIgnored(path string) bool {
	return s.filter != nil && s.filter.MatchString(filepath.ToSlash(path))
}

// Deduplicate keeps the first matching category in scan order. Conflicting
// actions must be resolved before a scan can be offered for confirmation.
func Deduplicate(stats *config.Category, seen map[string]*config.Category) error {
	files := stats.Files[:0]
	for i := range stats.Files {
		file := &stats.Files[i]
		if prior := seen[file.Path]; prior != nil {
			if prior.ConflictsWith(stats) {
				return fmt.Errorf("conflicting cleanup rules for %q and %q", prior.Name, stats.Name)
			}
			stats.Size -= file.Size
			continue
		}
		seen[file.Path] = stats
		files = append(files, *file)
	}
	stats.Files = files
	stats.FileCount = len(files)
	return nil
}

// ScanCategory scans a specific category
func (s *Scanner) ScanCategory(ctx context.Context, category *config.Category, progressCh chan<- ScanMsg) {
	defer close(progressCh)

	start := time.Now()

	stats := *category
	stats.Files = []config.FileInfo{} // Reset files for fresh scan
	stats.Size = 0
	stats.FileCount = 0
	stats.Selected = category.Selected
	rules := compileCategoryRules(&stats)
	seenPaths := make(map[string]struct{})

	// Expand first so a parent covers its children regardless of input order.
	// Compare absolute paths so "." never covers "../sibling". Walk the
	// original spelling because filters can match relative paths.
	roots := make(map[string]string)
	var ordered []string
	for _, pattern := range category.Paths {
		if err := ctx.Err(); err != nil {
			progressCh <- ScanMsg{Error: err}
			return
		}
		matches, err := expandPathPattern(pattern)
		if err != nil {
			progressCh <- ScanMsg{Error: err}
			return
		}
		for _, root := range matches {
			key, err := filepath.Abs(root)
			if err != nil {
				progressCh <- ScanMsg{Error: err}
				return
			}
			if _, exists := roots[key]; !exists {
				roots[key] = filepath.Clean(root)
				ordered = append(ordered, key)
			}
		}
	}
	for _, root := range ordered {
		if err := ctx.Err(); err != nil {
			progressCh <- ScanMsg{Error: err}
			return
		}
		parent := filepath.Dir(root)
		for parent != filepath.Dir(parent) && roots[parent] == "" {
			parent = filepath.Dir(parent)
		}
		if parent != root && roots[parent] != "" {
			continue
		}
		if err := s.walkDirectoryWithRules(ctx, roots[root], &stats, progressCh, rules, seenPaths); err != nil && !os.IsPermission(err) {
			progressCh <- ScanMsg{Error: err}
			return
		}
	}

	duration := time.Since(start)

	// Send completion message
	progressCh <- ScanMsg{
		Complete: &ScanComplete{
			Category: category.Name,
			Stats:    &stats,
			Duration: duration,
		},
	}
}

func (s *Scanner) walkDirectoryWithRules(ctx context.Context, rootPath string, stats *config.Category, progressCh chan<- ScanMsg, rules categoryRules, seenPaths map[string]struct{}) error {
	// A glob can start the walk below a pruned directory.
	if config.ExcludedPath(rootPath, rules.excludes) {
		return nil
	}
	if info, err := s.fs.Stat(rootPath); err != nil {
		if os.IsNotExist(err) {
			// Silently skip non-existent paths (normal for wildcard patterns)
			return nil
		}
		// Only log actual errors (not permission issues or missing paths)
		log.Printf("ERROR: Failed to stat path %s: %v", rootPath, err)
		return err
	} else if !info.IsDir() {
		if s.isIgnored(rootPath) {
			return nil
		}
		// Category paths are glob-expanded, so this entry may be a symlink that
		// Stat resolved to a regular file. Judge it by Lstat before collecting it.
		linfo, lerr := os.Lstat(rootPath)
		if lerr != nil {
			return nil
		}
		if s.shouldIncludeFileWithRules(rootPath, linfo, stats, rules) {
			addFileToStats(stats, rootPath, linfo, seenPaths)
		}
		return nil
	}

	// Use our filesystem abstraction to walk directories
	return s.fs.Walk(rootPath, func(path string, info os.FileInfo, err error) error {
		// Check for context cancellation
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if err != nil {
			// Silently skip permission errors and inaccessible paths (common during scanning)
			// Only log unexpected errors
			if !os.IsPermission(err) && !os.IsNotExist(err) {
				log.Printf("ERROR: Unexpected error accessing %s: %v", path, err)
			}
			return nil
		}

		// Skip if matches ignore patterns (FIXED: was inverted)
		if s.isIgnored(path) {
			if info.IsDir() {
				return filepath.SkipDir // Skip entire directory if it matches ignore pattern
			}
			return nil
		}

		if matchesAnyRegexp(rules.excludes, path) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Skip directories for now (focus on files)
		if info.IsDir() {
			return nil
		}

		// Process file based on category filters
		if s.shouldIncludeFileWithRules(path, info, stats, rules) {
			before, bytes := stats.FileCount, stats.Size
			addFileToStats(stats, path, info, seenPaths)
			const step = 10 << 20
			if stats.FileCount != before && (stats.FileCount%100 == 0 || stats.Size/step > bytes/step) {
				progressCh <- ScanMsg{
					Progress: &ScanProgress{
						Path:         path,
						Bytes:        stats.Size,
						FilesScanned: stats.FileCount,
						CurrentDir:   filepath.Dir(path),
					},
				}
			}
		}

		return nil
	})
}

func addFileToStats(stats *config.Category, path string, info os.FileInfo, seenPaths map[string]struct{}) {
	cleanPath := filepath.Clean(path)
	if _, exists := seenPaths[cleanPath]; exists {
		return
	}
	seenPaths[cleanPath] = struct{}{}

	fileEntry := config.FileInfo{
		Path:             path,
		Size:             uint64(info.Size()),
		ModTime:          info.ModTime().Format(time.RFC3339Nano),
		FileID:           paths.FileID(info),
		CategoryName:     stats.Name,
		CategoryRisk:     stats.Risk,
		CategorySelected: stats.Selected,
	}

	stats.Files = append(stats.Files, fileEntry)
	stats.Size += uint64(info.Size())
	stats.FileCount++
}

// ShouldIncludeFile determines if a file should be included based on filters
func (s *Scanner) shouldIncludeFile(path string, info os.FileInfo, category *config.Category) bool {
	return s.shouldIncludeFileWithRules(path, info, category, compileCategoryRules(category))
}

type categoryRules struct {
	filters    []*regexp.Regexp
	excludes   []*regexp.Regexp
	hasFilters bool
}

func compileCategoryRules(category *config.Category) categoryRules {
	if category == nil {
		return categoryRules{}
	}
	return categoryRules{
		filters:    compilePatterns(category.Filters),
		excludes:   compilePatterns(category.ExcludePatterns),
		hasFilters: len(category.Filters) > 0,
	}
}

func compilePatterns(patterns []string) []*regexp.Regexp {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		if re, err := regexp.Compile(pattern); err == nil {
			compiled = append(compiled, re)
		}
	}
	return compiled
}

func (s *Scanner) shouldIncludeFileWithRules(path string, info os.FileInfo, category *config.Category, rules categoryRules) bool {
	// Only regular files are ever cleanable. This rejects directories, symlinks,
	// devices, sockets and FIFOs in one check, and is the backstop that keeps a
	// symlink from reaching the cleaner however its FileInfo was obtained.
	if !info.Mode().IsRegular() {
		return false
	}

	if matchesAnyRegexp(rules.excludes, path) {
		return false
	}

	// Check age-based filtering (if MinAgeDays is set)
	if category.MinAgeDays > 0 {
		fileAge := time.Since(info.ModTime())
		minAge := time.Duration(category.MinAgeDays) * 24 * time.Hour
		if fileAge < minAge {
			return false // File is too new, skip it
		}
	}

	// Apply category-specific filters (FIXED: OR logic, not AND)
	if rules.hasFilters {
		// File must match at least one filter to be included
		for _, filter := range rules.filters {
			matchedBase := filter.MatchString(filepath.Base(path))
			matchedPath := filter.MatchString(filepath.ToSlash(path))
			if matchedBase || matchedPath {
				return true // File matches this filter, include it
			}
		}
		// No filters matched, exclude file
		return false
	}

	// No filters specified, include all files
	return true
}

func matchesAnyRegexp(patterns []*regexp.Regexp, path string) bool {
	path = filepath.ToSlash(path)
	for _, pattern := range patterns {
		if pattern.MatchString(path) {
			return true
		}
	}
	return false
}

// ExpandPathPattern expands path patterns with wildcards
func expandPathPattern(pattern string) ([]string, error) {
	// Simple expansion - can be enhanced for complex patterns
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}

	if len(matches) == 0 {
		// If no matches, return the original pattern (might be a specific path)
		return []string{pattern}, nil
	}

	return matches, nil
}

// GetDefaultPaths returns typical system cleanup paths
func GetDefaultPaths() []string {
	homeDir, err := paths.HomeDir()
	if err != nil {
		homeDir = "/root"
	}
	return []string{
		"/tmp",
		"/var/tmp",
		filepath.Join(homeDir, ".cache"),
		filepath.Join(homeDir, ".thumbnails"),
		"/var/cache/pacman/pkg",
	}
}
