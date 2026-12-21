package duplicates

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/Nomadcxx/moonbit/internal/paths"
	"github.com/Nomadcxx/moonbit/internal/validation"
)

// FileInfo represents a file with metadata
type FileInfo struct {
	Path    string
	Size    int64
	Hash    string
	ModTime int64
	FileID  string
}

// DuplicateGroup represents a group of duplicate files
type DuplicateGroup struct {
	Hash      string
	Size      int64
	Files     []FileInfo
	TotalSize int64 // Size * (count - 1), space that can be freed
}

// ScanOptions controls duplicate scanning behavior
type ScanOptions struct {
	Paths          []string
	MinSize        int64 // Minimum file size to consider (default: 1KB)
	MaxSize        int64 // Maximum file size to consider (0 = unlimited)
	IgnorePatterns []string
	MaxDepth       int // Relative path depth: root is 0; directories at the limit are not traversed.
}

// ScanProgress reports scanning progress
type ScanProgress struct {
	FilesScanned int
	BytesScanned int64
	CurrentFile  string
	Phase        string
}

// ScanResult contains duplicate detection results
type ScanResult struct {
	Groups             []DuplicateGroup
	TotalDupes         int
	WastedSpace        int64
	FilesScanned       int
	DirectoriesScanned int
	Incomplete         bool
	ScanErrors         []string
}

// Constants for duplicate scanning
const (
	// DefaultHashWorkers is the default number of worker goroutines for parallel file hashing
	// This balances CPU utilization and memory usage for duplicate detection
	DefaultHashWorkers = 4

	// DefaultMinSize is the default minimum file size (1KB) for duplicate detection
	// Files smaller than this are ignored to avoid noise from tiny config files
	DefaultMinSize = 1024 // 1KB

	// DefaultMaxDepth is the default maximum directory traversal depth
	// Prevents infinite recursion and limits scan scope
	DefaultMaxDepth = 10

	// ProgressUpdateInterval is the number of files to scan before sending a progress update
	// Balances update frequency with channel overhead
	ProgressUpdateInterval = 100
)

// Scanner finds duplicate files
type Scanner struct {
	opts ScanOptions
}

// NewScanner creates a new duplicate file scanner
func NewScanner(opts ScanOptions) *Scanner {
	if opts.MinSize == 0 {
		opts.MinSize = DefaultMinSize
	}
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = DefaultMaxDepth
	}
	return &Scanner{opts: opts}
}

// Scan finds duplicate files in the specified paths
func (s *Scanner) Scan(progressCh chan<- ScanProgress) (*ScanResult, error) {
	defer close(progressCh)

	// Phase 1: Collect all files and group by size
	progressCh <- ScanProgress{Phase: "Collecting files..."}

	seen := make(map[string]bool)
	sizeMap := make(map[int64][]FileInfo)
	filesScanned := 0
	bytesScanned := int64(0)
	dirsScanned := 0
	var scanErrors []string

	for _, rootPath := range s.opts.Paths {
		walkErr := filepath.Walk(rootPath, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				scanErrors = append(scanErrors, fmt.Sprintf("%s: %v", path, err))
				return nil // Skip errors, continue scanning
			}

			if info.IsDir() {
				dirsScanned++
				if path != rootPath && pathDepth(rootPath, path) >= s.opts.MaxDepth {
					return filepath.SkipDir
				}
				return nil
			}
			if !info.Mode().IsRegular() {
				return nil
			}

			// Apply size filters
			if info.Size() < s.opts.MinSize {
				return nil
			}
			if s.opts.MaxSize > 0 && info.Size() > s.opts.MaxSize {
				return nil
			}

			// Check ignore patterns
			for _, pattern := range s.opts.IgnorePatterns {
				matched, _ := filepath.Match(pattern, filepath.Base(path))
				if matched {
					return nil
				}
			}

			id := paths.FileID(info)
			if id == "" {
				scanErrors = append(scanErrors, path+": missing file identity")
				return nil
			}
			if seen[id] {
				return nil
			}
			seen[id] = true
			fileInfo := FileInfo{
				Path:    path,
				Size:    info.Size(),
				ModTime: info.ModTime().UnixNano(),
				FileID:  id,
			}

			sizeMap[info.Size()] = append(sizeMap[info.Size()], fileInfo)
			filesScanned++
			bytesScanned += info.Size()

			if filesScanned%ProgressUpdateInterval == 0 {
				progressCh <- ScanProgress{
					FilesScanned: filesScanned,
					BytesScanned: bytesScanned,
					CurrentFile:  path,
					Phase:        "Collecting files...",
				}
			}

			return nil
		})
		if walkErr != nil {
			scanErrors = append(scanErrors, fmt.Sprintf("%s: %v", rootPath, walkErr))
		}
	}

	// Phase 2: Hash files with duplicate sizes
	progressCh <- ScanProgress{
		FilesScanned: filesScanned,
		Phase:        "Computing hashes...",
	}

	hashMap := make(map[string][]FileInfo)
	// Distribute individual files so equal-size collections use all workers.
	jobs := make(chan FileInfo, 100)
	type result struct {
		file FileInfo
		err  error
	}
	results := make(chan result, 100)
	var wg sync.WaitGroup
	for range DefaultHashWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buffer := make([]byte, 32<<10)
			for file := range jobs {
				hash, err := hashFile(file.Path, buffer)
				file.Hash = hash
				results <- result{file, err}
			}
		}()
	}
	go func() {
		for _, files := range sizeMap {
			if len(files) > 1 {
				for _, file := range files {
					jobs <- file
				}
			}
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	hashed := 0
	for res := range results {
		file := res.file
		if res.err != nil {
			scanErrors = append(scanErrors, fmt.Sprintf("%s: %v", file.Path, res.err))
			continue
		}
		hashMap[file.Hash] = append(hashMap[file.Hash], file)
		hashed++
		if hashed%ProgressUpdateInterval == 0 {
			progressCh <- ScanProgress{FilesScanned: filesScanned, Phase: fmt.Sprintf("Computing hashes... (%d files)", hashed)}
		}
	}

	// Phase 3: Build duplicate groups
	progressCh <- ScanProgress{Phase: "Building results..."}

	var groups []DuplicateGroup
	totalDupes := 0
	wastedSpace := int64(0)

	for hash, files := range hashMap {
		if len(files) < 2 {
			continue // Not a duplicate
		}

		// Sort files by modification time (oldest first)
		sort.Slice(files, func(i, j int) bool {
			if files[i].ModTime == files[j].ModTime {
				return files[i].Path < files[j].Path
			}
			return files[i].ModTime < files[j].ModTime
		})

		group := DuplicateGroup{
			Hash:      hash,
			Size:      files[0].Size,
			Files:     files,
			TotalSize: files[0].Size * int64(len(files)-1),
		}

		groups = append(groups, group)
		totalDupes += len(files) - 1
		wastedSpace += group.TotalSize
	}

	// Sort groups by wasted space (largest first)
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].TotalSize > groups[j].TotalSize
	})
	sort.Strings(scanErrors)

	return &ScanResult{
		Groups:             groups,
		TotalDupes:         totalDupes,
		WastedSpace:        wastedSpace,
		FilesScanned:       filesScanned,
		DirectoriesScanned: dirsScanned,
		Incomplete:         len(scanErrors) > 0,
		ScanErrors:         scanErrors,
	}, nil
}

func pathDepth(root, path string) int {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return 0
	}
	return strings.Count(rel, string(os.PathSeparator)) + 1
}

// hashFile computes SHA256 hash of a file
func hashFile(path string, buffer []byte) (string, error) {
	file, err := paths.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()

	return hashOpenFile(file, buffer)
}

func hashOpenFile(file io.Reader, buffer []byte) (string, error) {
	hash := sha256.New()
	// Hide os.File.WriteTo so CopyBuffer reuses the worker buffer.
	if _, err := io.CopyBuffer(hash, struct{ io.Reader }{file}, buffer); err != nil {
		return "", err
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

func matchesScannedIdentity(info os.FileInfo, expected FileInfo) error {
	if !info.Mode().IsRegular() || paths.FileID(info) != expected.FileID ||
		info.Size() != expected.Size || info.ModTime().UnixNano() != expected.ModTime {
		return fmt.Errorf("file changed since duplicate scan")
	}
	return nil
}

func verifyCopy(expected FileInfo) error {
	if err := validation.ValidateFilePath(expected.Path); err != nil {
		return err
	}
	if expected.FileID == "" || expected.Hash == "" {
		return fmt.Errorf("missing scan identity")
	}
	file, err := paths.OpenFile(expected.Path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if err := matchesScannedIdentity(info, expected); err != nil {
		return err
	}
	hash, err := hashOpenFile(file, nil)
	if err != nil {
		return err
	}
	if hash != expected.Hash {
		return fmt.Errorf("file contents changed since duplicate scan")
	}
	// A rename during hashing can leave an open but unlinked survivor.
	current, err := paths.OpenFile(expected.Path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer current.Close()
	info, err = current.Stat()
	if err != nil {
		return err
	}
	return matchesScannedIdentity(info, expected)
}

// RemoveDuplicates verifies the retained copy again before each unlink.
func RemoveDuplicates(groups []DuplicateGroup) (removed int, freed int64, failures []string) {
	for _, group := range groups {
		if len(group.Files) < 2 {
			failures = append(failures, "missing duplicate or keeper")
			continue
		}
		keeper := group.Files[0]
		for _, file := range group.Files[1:] {
			if file.FileID == keeper.FileID || file.Hash != keeper.Hash {
				failures = append(failures, file.Path+": no distinct matching keeper")
				continue
			}
			if err := verifyCopy(file); err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", file.Path, err))
				continue
			}
			if err := verifyCopy(keeper); err != nil {
				failures = append(failures, fmt.Sprintf("keeper %s: %v", keeper.Path, err))
				break
			}
			if err := paths.RemoveIf(file.Path, func(info os.FileInfo) error {
				return matchesScannedIdentity(info, file)
			}); err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", file.Path, err))
				continue
			}
			removed++
			freed += file.Size
		}
	}
	return removed, freed, failures
}
