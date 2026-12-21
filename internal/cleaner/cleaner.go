package cleaner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Nomadcxx/moonbit/internal/audit"
	"github.com/Nomadcxx/moonbit/internal/config"
	moonbiterrors "github.com/Nomadcxx/moonbit/internal/errors"
	"github.com/Nomadcxx/moonbit/internal/paths"
	"github.com/Nomadcxx/moonbit/internal/validation"
)

// Safety configuration for cleaning operations
type SafetyConfig struct {
	RequireConfirmation bool     `toml:"require_confirmation"`
	MaxDeletionSize     uint64   `toml:"max_deletion_size_mb"`
	ProtectedPaths      []string `toml:"protected_paths"`
	SafeMode            bool     `toml:"safe_mode"`
	ShredPasses         int      `toml:"shred_passes"`
}

// CleanProgress represents progress updates during cleaning
type CleanProgress struct {
	FilesProcessed int
	BytesFreed     uint64
	CurrentFile    string
	TotalFiles     int
	TotalBytes     uint64
}

// CleanComplete represents the completion of a cleaning operation
type CleanComplete struct {
	Category       string
	FilesDeleted   int
	FilesTruncated int
	BytesFreed     uint64
	Duration       time.Duration
	Skipped        int
	BackupCreated  bool
	BackupPath     string
	Errors         []string
}

// CleanMsg represents messages from the cleaner
type CleanMsg struct {
	Progress *CleanProgress
	Complete *CleanComplete
	Error    error
}

// Cleaner handles file deletion with safety mechanisms
type Cleaner struct {
	cfg           *config.Config
	safetyConfig  *SafetyConfig
	BackupEnabled bool
	ScannedAt     time.Time
	Skipped       int
	auditLog      *audit.Logger
	homePath      string
}

type backupFileMetadata struct {
	config.FileInfo
	Mode   *uint32          `json:"mode,omitempty"`
	Owner  *backupFileOwner `json:"owner,omitempty"`
	SHA256 string           `json:"sha256,omitempty"`
}

type backupFileOwner struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

// NewCleaner creates a new cleaner instance
func NewCleaner(cfg *config.Config) *Cleaner {
	homePath, err := paths.HomeDir()
	if err == nil {
		homePath, err = filepath.Abs(homePath)
	}
	if err != nil {
		homePath = ""
	}
	safetyCfg := GetDefaultSafetyConfig()

	if backups, err := paths.DataDir("backups"); err == nil {
		safetyCfg.ProtectedPaths = append(safetyCfg.ProtectedPaths, backups)
	}

	return &Cleaner{
		cfg:          cfg,
		safetyConfig: safetyCfg,
		homePath:     homePath,
	}
}

// Close closes the audit logger if it exists
func (c *Cleaner) Close() error {
	if c.auditLog != nil {
		return c.auditLog.Close()
	}
	return nil
}

// Preflight applies the same safety and restore rules to previews and live cleans.
func (c *Cleaner) Preflight(ctx context.Context, category *config.Category) error {
	if err := c.performSafetyChecks(ctx, category, false); err != nil {
		return fmt.Errorf("safety check failed: %w", err)
	}
	if !c.BackupEnabled {
		return nil
	}
	categories, _, err := safeRestoreCategories(c.cfg)
	if err != nil {
		return err
	}
	validator, err := validation.NewRestorePathValidator(categories)
	if err != nil {
		return err
	}
	for _, file := range category.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if category.ShredEnabled || file.CategoryShred {
			return fmt.Errorf("backup is incompatible with shredding")
		}
		if err := validator.ValidatePath(file.Path, file.CategoryName); err != nil {
			return fmt.Errorf("backup creation failed: cannot restore %q: %w", file.CategoryName, err)
		}
	}
	return nil
}

// CleanCategory sends one final result, including completed work on failure or cancellation.
func (c *Cleaner) CleanCategory(ctx context.Context, category *config.Category, dryRun bool, progressCh chan<- CleanMsg) (err error) {
	defer close(progressCh)
	start := time.Now()
	result := &CleanComplete{Category: category.Name, Errors: []string{}}
	byCategory := make(map[string]*audit.CleanCounts)
	if !dryRun && c.auditLog == nil {
		logger, logErr := audit.NewLogger()
		if logErr != nil {
			log.Printf("Warning: failed to create audit logger: %v", logErr)
		}
		c.auditLog = logger
	}
	defer func() {
		result.Duration = time.Since(start)
		result.Skipped = c.Skipped + len(category.Files) - result.FilesDeleted - result.FilesTruncated - len(result.Errors)
		if !dryRun && c.auditLog != nil {
			outcome := "success"
			switch {
			case errors.Is(err, context.Canceled):
				outcome = "cancelled"
			case err != nil:
				outcome = "failed"
			case result.Skipped > 0:
				outcome = "partial"
			}
			totals := audit.CleanCounts{Deleted: result.FilesDeleted, Truncated: result.FilesTruncated, Failed: len(result.Errors), LogicalBytes: result.BytesFreed}
			if logErr := c.auditLog.LogCleanOperation(c.ScannedAt, totals, byCategory, result.Skipped, outcome); logErr != nil {
				log.Printf("Warning: failed to write cleanup audit: %v", logErr)
			}
		}
		progressCh <- CleanMsg{Complete: result, Error: err}
	}()
	if err = ctx.Err(); err != nil {
		return err
	}
	if dryRun {
		if err = c.performSafetyChecks(ctx, category, true); err != nil {
			return err
		}
	} else {
		if err = c.Preflight(ctx, category); err != nil {
			return err
		}
		if c.BackupEnabled && len(category.Files) > 0 {
			result.BackupPath, err = c.createBackup(ctx, category)
			if err != nil {
				return fmt.Errorf("backup creation failed, cleanup aborted: %w", err)
			}
			result.BackupCreated = true
		}
	}
	for i, file := range category.Files {
		if err = ctx.Err(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case progressCh <- CleanMsg{Progress: &CleanProgress{FilesProcessed: i, BytesFreed: result.BytesFreed, CurrentFile: file.Path, TotalFiles: len(category.Files), TotalBytes: category.Size}}:
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		name := file.CategoryName
		if name == "" {
			name = category.Name
		}
		counts := byCategory[name]
		if counts == nil {
			counts = &audit.CleanCounts{}
			byCategory[name] = counts
		}
		action := fileCleanAction(category, file)
		size := file.Size
		if !dryRun {
			var actionErr error
			if action == config.ActionTruncate {
				size, actionErr = c.truncateScannedFile(file)
			} else {
				size, actionErr = c.deleteScannedFile(file, category.ShredEnabled || file.CategoryShred)
			}
			if actionErr != nil {
				counts.Failed++
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", file.Path, actionErr))
				continue
			}
		}
		if action == config.ActionTruncate {
			result.FilesTruncated++
			counts.Truncated++
		} else {
			result.FilesDeleted++
			counts.Deleted++
		}
		result.BytesFreed += size
		counts.LogicalBytes += size
	}
	if len(result.Errors) > 0 {
		return moonbiterrors.NewCleanFailedError(category.Name, len(category.Files), result.FilesDeleted, len(result.Errors), result.Errors)
	}
	return nil
}

func fileCleanAction(category *config.Category, file config.FileInfo) config.CleanAction {
	action := file.CategoryAction
	if action == config.ActionDelete {
		action = category.Action
	}
	return action
}

// truncateFile reclaims a file's space without unlinking it, for files a running
// daemon holds open. Unlinking those frees nothing until the last descriptor
// closes and leaves the writer with a nameless handle; truncation frees the
// space immediately and the writer keeps working.
//
// It returns the number of bytes reclaimed.
func (c *Cleaner) truncateFile(path string) (uint64, error) {
	return c.truncateFileExpected(path, nil)
}

func (c *Cleaner) truncateScannedFile(fileInfo config.FileInfo) (uint64, error) {
	return c.truncateFileExpected(fileInfo.Path, &fileInfo)
}

func (c *Cleaner) truncateFileExpected(path string, expected *config.FileInfo) (uint64, error) {
	if c.isProtectedPath(path) {
		return 0, moonbiterrors.NewPathProtectedError(path, c.safetyConfig.ProtectedPaths)
	}

	file, err := paths.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, moonbiterrors.NewFileNotFoundError(path, err)
		}
		if os.IsPermission(err) {
			return 0, moonbiterrors.NewPermissionDeniedError(path, err)
		}
		return 0, fmt.Errorf("failed to open file for truncation: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("refusing to truncate %s: not a regular file (mode %s)", path, info.Mode())
	}
	if err := matchesScannedIdentity(info, expected); err != nil {
		return 0, fmt.Errorf("refusing to truncate changed file %s: %w", path, err)
	}

	freed := uint64(info.Size())
	if freed == 0 {
		return 0, nil
	}
	if err := checkSingleLink(info); err != nil {
		return 0, err
	}
	if err := file.Truncate(0); err != nil {
		return 0, fmt.Errorf("failed to truncate: %w", err)
	}
	return freed, nil
}

// deleteFile removes a single file, optionally shredding it first. It returns
// the logical file length measured immediately before removal.
func (c *Cleaner) deleteFile(path string, shredEnabled bool) (uint64, error) {
	return c.deleteFileExpected(path, shredEnabled, nil)
}

func (c *Cleaner) deleteScannedFile(fileInfo config.FileInfo, shredEnabled bool) (uint64, error) {
	return c.deleteFileExpected(fileInfo.Path, shredEnabled, &fileInfo)
}

func (c *Cleaner) deleteFileExpected(path string, shredEnabled bool, expected *config.FileInfo) (uint64, error) {
	if c.isProtectedPath(path) {
		return 0, moonbiterrors.NewPathProtectedError(path, c.safetyConfig.ProtectedPaths)
	}

	openFlag := os.O_RDONLY
	if shredEnabled {
		openFlag = os.O_WRONLY
	}
	file, err := paths.OpenFile(path, openFlag, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, moonbiterrors.NewFileNotFoundError(path, err)
		}
		if os.IsPermission(err) {
			return 0, moonbiterrors.NewPermissionDeniedError(path, err)
		}
		return 0, fmt.Errorf("failed to open file for deletion: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("failed to stat file: %w", err)
	}

	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("refusing to delete %s: not a regular file (mode %s)", path, info.Mode())
	}
	if err := matchesScannedIdentity(info, expected); err != nil {
		return 0, fmt.Errorf("refusing to delete changed file %s: %w", path, err)
	}

	// Size on disk now, not the size recorded at scan time. A log the writing
	// daemon truncated between scan and clean must not be reported at its old size.
	freed := uint64(info.Size())

	if shredEnabled && info.Size() > 0 {
		if err := c.shredOpenFile(file, info.Size()); err != nil {
			return 0, fmt.Errorf("failed to shred file: %w", err)
		}
		// Shredding changes mtime. Bind the unlink to the same open inode
		// and its post-write timestamp, without accepting a size change.
		after, err := file.Stat()
		if err != nil {
			return 0, err
		}
		if after.Size() != info.Size() {
			return 0, fmt.Errorf("file size changed during shred")
		}
		expected = &config.FileInfo{FileID: paths.FileID(info), Size: freed, ModTime: after.ModTime().Format(time.RFC3339Nano)}
	}

	err = paths.RemoveIf(path, func(info os.FileInfo) error {
		if err := matchesScannedIdentity(info, expected); err != nil {
			return fmt.Errorf("file identity changed before unlink: %w", err)
		}
		return nil
	})
	if err != nil {
		if os.IsPermission(err) {
			return 0, moonbiterrors.NewPermissionDeniedError(path, err)
		}
		return 0, err
	}
	return freed, nil
}

func matchesScannedIdentity(info os.FileInfo, expected *config.FileInfo) error {
	if expected == nil || expected.FileID == "" {
		return nil
	}
	if paths.FileID(info) != expected.FileID {
		return fmt.Errorf("file identity changed since scan")
	}
	if uint64(info.Size()) != expected.Size {
		return fmt.Errorf("file size changed since scan")
	}
	if expected.ModTime != "" {
		if info.ModTime().Format(time.RFC3339Nano) != expected.ModTime {
			return fmt.Errorf("file modification time changed since scan")
		}
	}
	return nil
}

// ShredFile overwrites a file with random data before deletion
func (c *Cleaner) shredFile(path string, size int64) error {
	file, err := paths.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	return c.shredOpenFile(file, size)
}

func checkSingleLink(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink != 1 {
		return fmt.Errorf("refusing in-place write to %s without a unique link", info.Name())
	}
	return nil
}

func (c *Cleaner) shredOpenFile(file *os.File, size int64) error {
	st, err := file.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("refusing to shred %s: not a regular file (mode %s)", file.Name(), st.Mode())
	}
	if err := checkSingleLink(st); err != nil {
		return err
	}
	if st.Size() < size {
		size = st.Size()
	}

	passes := c.safetyConfig.ShredPasses
	if passes < 1 {
		passes = 1
	}

	for pass := 0; pass < passes; pass++ {
		// Create random data buffer
		buffer := make([]byte, 4096) // 4KB chunks
		_, err := rand.Read(buffer)
		if err != nil {
			return err
		}

		// Write random data to file
		bytesWritten := int64(0)
		for bytesWritten < size {
			chunkSize := int64(len(buffer))
			if bytesWritten+chunkSize > size {
				chunkSize = size - bytesWritten
			}

			n, err := file.Write(buffer[:chunkSize])
			if err != nil {
				return err
			}
			bytesWritten += int64(n)
		}

		// Sync to ensure data is written
		if err := file.Sync(); err != nil {
			return err
		}

		// Seek back to beginning for next pass
		if _, err := file.Seek(0, 0); err != nil {
			return err
		}
	}

	return nil
}

func (c *Cleaner) performSafetyChecks(ctx context.Context, category *config.Category, dryRun bool) error {
	if category.Risk == config.High && !dryRun {
		if c.safetyConfig.SafeMode {
			return fmt.Errorf("high-risk category '%s' requires manual confirmation", category.Name)
		}
	}

	maxBytes := c.safetyConfig.MaxDeletionSize * 1024 * 1024
	if category.Size > maxBytes {
		return moonbiterrors.NewSafetyCheckFailedError(
			"category size exceeds maximum allowed",
			category.Name,
			category.Size,
			maxBytes,
		)
	}

	for _, fileInfo := range category.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.isProtectedPath(fileInfo.Path) {
			return moonbiterrors.NewPathProtectedError(fileInfo.Path, c.safetyConfig.ProtectedPaths)
		}
	}

	return nil
}

// Check if a path is protected
func (c *Cleaner) isProtectedPath(path string) bool {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return true // Fail safe - protect on error
	}

	// Check the literal path and, when it resolves, the symlink target as well.
	// filepath.Abs does not resolve symlinks, so on its own it judges a link by
	// its own location -- letting a link in an unprotected directory point at a
	// protected one. Both must clear the list.
	candidates := []string{absPath}
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil && resolved != absPath {
		candidates = append(candidates, resolved)
	}

	for _, candidate := range candidates {
		for _, protected := range c.safetyConfig.ProtectedPaths {
			// Ensure protected path ends with separator for proper boundary checking
			protectedWithSep := protected
			if !strings.HasSuffix(protected, string(filepath.Separator)) {
				protectedWithSep = protected + string(filepath.Separator)
			}

			// Check if path starts with protected directory
			if candidate == protected || strings.HasPrefix(candidate, protectedWithSep) {
				if (protected == "/home" || protected == "/root") && paths.IsWithin(c.homePath, candidate) {
					continue
				}
				return true
			}
		}
	}

	return false
}

func safeRestoreCategories(cfg *config.Config) ([]config.Category, string, error) {
	home, err := paths.HomeDir()
	if err != nil {
		return nil, "", fmt.Errorf("resolve invoking user's home: %w", err)
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return nil, "", fmt.Errorf("resolve invoking user's home: %w", err)
	}

	// Built-in system targets and their filters come from the binary. A
	// user-owned config may add custom cache paths under that user's home, but
	// cannot authorize privileged restores elsewhere or weaken built-in rules.
	// Restore needs both names when a built-in root also covers a dynamic
	// target (Thumbnails and Thumbnail Cache).
	categories := append(config.DefaultConfig().Categories, config.DynamicCategories()...)
	seen := make(map[string]struct{}, len(categories))
	for _, category := range categories {
		seen[strings.ToLower(strings.TrimSpace(category.Name))] = struct{}{}
	}
	if cfg != nil {
		for _, category := range cfg.Categories {
			name := strings.ToLower(strings.TrimSpace(category.Name))
			if _, exists := seen[name]; exists || !categoryPathsWithinHome(category, home) {
				continue
			}
			categories = append(categories, category)
			seen[name] = struct{}{}
		}
	}
	return categories, home, nil
}

func categoryPathsWithinHome(category config.Category, home string) bool {
	if len(category.Paths) == 0 {
		return false
	}
	for _, pattern := range category.Paths {
		if !paths.IsWithin(home, pattern) {
			return false
		}
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return false
		}
		if len(matches) == 0 {
			matches = []string{pattern}
		}
		for _, match := range matches {
			absPath, err := filepath.Abs(match)
			if err != nil || !paths.IsWithin(home, absPath) {
				return false
			}
		}
	}
	return true
}

func validateBackupOwner(info os.FileInfo, expectedUID uint32) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != expectedUID {
		return fmt.Errorf("backup file is not owned by uid %d", expectedUID)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("backup file permissions %04o are not private", info.Mode().Perm())
	}
	return nil
}

func (c *Cleaner) createBackup(ctx context.Context, category *config.Category) (string, error) {
	backupDir, err := paths.DataDir("backups")
	if err != nil {
		return "", err
	}
	timestamp := time.Now().Format("20060102_150405")
	var backupID [16]byte
	if _, err := rand.Read(backupID[:]); err != nil {
		return "", err
	}
	backupPath := filepath.Join(backupDir, fmt.Sprintf("%s_%s_%x.backup",
		sanitizeName(category.Name), timestamp, backupID))
	backupFilesDir := backupPath + ".files"
	for _, dir := range []string{backupDir, backupFilesDir} {
		if err := paths.MkdirAll(dir, 0700); err != nil {
			return "", err
		}
		if err := paths.ChmodDir(dir, 0700); err != nil {
			return "", err
		}
	}

	files := make([]backupFileMetadata, 0, len(category.Files))
	cleanup := func() {
		for _, file := range files {
			if err := paths.Remove(backupBlobPath(backupFilesDir, file.Path)); err != nil && !os.IsNotExist(err) {
				log.Printf("Failed to remove incomplete backup: %v", err)
			}
		}
	}
	for _, file := range category.Files {
		if err := ctx.Err(); err != nil {
			cleanup()
			return "", err
		}
		metadata, err := c.backupFile(file, backupFilesDir)
		if err != nil {
			cleanup()
			return "", fmt.Errorf("copy file %d: %w", len(files)+1, err)
		}
		files = append(files, *metadata)
	}
	if err := paths.SyncDir(backupFilesDir); err != nil {
		cleanup()
		return "", fmt.Errorf("sync backup directory: %w", err)
	}
	if err := c.createBackupMetadata(backupPath, category, timestamp, files...); err != nil {
		// A directory sync can fail after the manifest was renamed into place.
		// Keep its files if publication may already have succeeded.
		if _, statErr := os.Lstat(backupPath + ".json"); os.IsNotExist(statErr) {
			cleanup()
		}
		return "", fmt.Errorf("publish backup metadata: %w", err)
	}
	return backupPath, nil
}

func backupBlobPath(dir, path string) string {
	hash := sha256.Sum256([]byte(path))
	return filepath.Join(dir, fmt.Sprintf("%x", hash[:8]))
}

// sanitizeName removes special characters from names for safe filenames
func sanitizeName(name string) string {
	// Replace spaces and special chars with underscores
	name = strings.ReplaceAll(name, " ", "_")
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, "\\", "_")
	return name
}

// createBackupMetadata creates a JSON metadata file for the backup
func (c *Cleaner) createBackupMetadata(backupPath string, category *config.Category, timestamp string, files ...backupFileMetadata) error {
	mixed := false
	for _, f := range files {
		if f.CategoryName != "" && f.CategoryName != category.Name {
			mixed = true
		}
	}
	metadata := map[string]interface{}{
		"per_file_category": mixed,
		"created_at":        time.Now().Format(time.RFC3339),
		"timestamp":         timestamp,
		"category":          category.Name,
		"file_count":        len(files),
		"total_size":        category.Size,
		"files":             files,
	}

	return paths.AtomicCreateFile(backupPath+".json", 0600, func(file *os.File) error {
		return json.NewEncoder(file).Encode(metadata)
	})
}

// backupFile copies a single file to backup directory
func (c *Cleaner) backupFile(file config.FileInfo, backupDir string) (*backupFileMetadata, error) {
	srcPath := file.Path
	src, err := paths.OpenFile(srcPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	srcInfo, err := src.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat source file %s: %w", srcPath, err)
	}

	if err := matchesScannedIdentity(srcInfo, &file); err != nil {
		return nil, err
	}
	if !srcInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to back up non-regular file %s", srcPath)
	}

	dstPath := backupBlobPath(backupDir, srcPath)

	// Copy file
	dst, err := paths.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}

	digest := sha256.New()
	copied, err := io.Copy(io.MultiWriter(dst, digest), io.LimitReader(src, srcInfo.Size()))
	if err == nil {
		err = dst.Sync()
	}
	currentInfo, statErr := src.Stat()
	if err == nil && statErr != nil {
		err = fmt.Errorf("stat source file after copy: %w", statErr)
	}
	if err == nil && (copied != srcInfo.Size() || currentInfo.Size() != srcInfo.Size() || !currentInfo.ModTime().Equal(srcInfo.ModTime())) {
		err = fmt.Errorf("source file changed during backup")
	}
	if err := errors.Join(err, dst.Close()); err != nil {
		if removeErr := paths.Remove(dstPath); removeErr != nil && !os.IsNotExist(removeErr) {
			return nil, errors.Join(err, removeErr)
		}
		return nil, err
	}

	mode := uint32(srcInfo.Mode().Perm())
	metadata := &backupFileMetadata{
		FileInfo: config.FileInfo{
			Path: srcPath, FileID: paths.FileID(srcInfo), Size: uint64(srcInfo.Size()),
			ModTime: srcInfo.ModTime().Format(time.RFC3339Nano), CategoryName: file.CategoryName,
		},
		Mode:   &mode,
		SHA256: fmt.Sprintf("%x", digest.Sum(nil)),
	}
	if stat, ok := srcInfo.Sys().(*syscall.Stat_t); ok {
		metadata.Owner = &backupFileOwner{UID: stat.Uid, GID: stat.Gid}
	}
	return metadata, nil
}

func restoreFile(path string, source io.Reader) error {
	return restoreFileWithMetadata(path, source, nil, true)
}

func restoreFileWithMetadata(path string, source io.Reader, metadata *backupFileMetadata, overwrite bool) error {
	mode := os.FileMode(0600)
	var previous os.FileInfo
	current, err := paths.OpenFile(path, os.O_RDONLY, 0)
	if err == nil {
		if !overwrite {
			current.Close()
			return fmt.Errorf("destination exists, kept the current file")
		}
		previous, err = current.Stat()
		closeErr := current.Close()
		if err != nil {
			return fmt.Errorf("stat restore destination: %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("close restore destination: %w", closeErr)
		}
		mode = previous.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect restore destination: %w", err)
	}
	if metadata != nil && metadata.Mode != nil {
		mode = os.FileMode(*metadata.Mode).Perm()
	}

	write := paths.AtomicCreateFile
	if overwrite {
		write = paths.AtomicWriteFile
	}
	return write(path, mode, func(dst *os.File) error {
		if metadata != nil && metadata.Owner != nil && os.Geteuid() == 0 {
			if err := dst.Chown(int(metadata.Owner.UID), int(metadata.Owner.GID)); err != nil {
				return fmt.Errorf("restore original file ownership: %w", err)
			}
		} else if previous != nil {
			if stat, ok := previous.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
				if err := dst.Chown(int(stat.Uid), int(stat.Gid)); err != nil {
					return fmt.Errorf("preserve restore destination ownership: %w", err)
				}
			}
		}
		if metadata == nil || metadata.SHA256 == "" {
			if _, err := io.Copy(dst, source); err != nil {
				return err
			}
		} else {
			digest := sha256.New()
			if _, err := io.Copy(dst, io.TeeReader(source, digest)); err != nil {
				return err
			}
			if fmt.Sprintf("%x", digest.Sum(nil)) != strings.ToLower(metadata.SHA256) {
				return fmt.Errorf("backup file checksum mismatch")
			}
		}
		if err := dst.Chmod(mode); err != nil {
			return fmt.Errorf("restore file permissions: %w", err)
		}
		return nil
	})
}

// RestoreBackup restores files from a backup
func RestoreBackup(backupPath string, overwrite bool) error {
	backupDir, err := paths.DataDir("backups")
	if err != nil {
		return fmt.Errorf("failed to determine backup directory: %w", err)
	}
	absBackupDir, err := filepath.Abs(backupDir)
	if err != nil {
		return fmt.Errorf("failed to resolve backup directory: %w", err)
	}
	absBackupPath, err := filepath.Abs(backupPath)
	if err != nil {
		return fmt.Errorf("invalid backup path: %w", err)
	}
	backupName := filepath.Base(absBackupPath)
	if backupName == "." || backupName == ".." ||
		strings.ContainsAny(backupName, `/\\`) || !strings.HasSuffix(backupName, ".backup") ||
		absBackupPath != filepath.Join(absBackupDir, backupName) {
		return fmt.Errorf("backup path must name a .backup file directly under %s", absBackupDir)
	}
	backupPath = absBackupPath

	metaPath := backupPath + ".json"
	metaFile, err := paths.OpenFile(metaPath, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("failed to read backup metadata: %w", err)
	}
	metaInfo, err := metaFile.Stat()
	if err != nil {
		metaFile.Close()
		return fmt.Errorf("failed to stat backup metadata: %w", err)
	}
	if !metaInfo.Mode().IsRegular() {
		metaFile.Close()
		return fmt.Errorf("backup metadata is not a regular file")
	}
	if os.Geteuid() == 0 {
		if err := validateBackupOwner(metaInfo, 0); err != nil {
			metaFile.Close()
			return fmt.Errorf("unsafe backup metadata: %w", err)
		}
	}
	var metadata struct {
		PerFileCategory bool                 `json:"per_file_category"`
		Category        string               `json:"category"`
		Files           []backupFileMetadata `json:"files"`
	}
	if err := json.NewDecoder(metaFile).Decode(&metadata); err != nil {
		metaFile.Close()
		return fmt.Errorf("failed to parse backup metadata: %w", err)
	}
	if err := metaFile.Close(); err != nil {
		return fmt.Errorf("failed to close backup metadata: %w", err)
	}

	cfg, err := config.LoadReadOnly("")
	if err != nil {
		return fmt.Errorf("failed to load config for restore: %w", err)
	}
	categories, homePath, err := safeRestoreCategories(cfg)
	if err != nil {
		return fmt.Errorf("failed to determine safe restore categories: %w", err)
	}
	restoreValidator, err := validation.NewRestorePathValidator(categories)
	if err != nil {
		return fmt.Errorf("failed to validate restore category rules: %w", err)
	}
	restoreGuard := &Cleaner{safetyConfig: GetDefaultSafetyConfig(), homePath: homePath}

	backupFilesDir := backupPath + ".files"
	var restoreErrors []string

	// Restore each file
	for _, file := range metadata.Files {
		categoryName := metadata.Category
		if metadata.PerFileCategory {
			categoryName = file.CategoryName
		} else if file.CategoryName != "" && !strings.EqualFold(strings.TrimSpace(file.CategoryName), strings.TrimSpace(categoryName)) {
			restoreErrors = append(restoreErrors, fmt.Sprintf("backup file category %q does not match manifest category %q", file.CategoryName, categoryName))
			continue
		}
		if restoreGuard.isProtectedPath(file.Path) || paths.IsWithin(backupDir, file.Path) {
			restoreErrors = append(restoreErrors, fmt.Sprintf("protected restore destination %s", file.Path))
			continue
		}
		replace := overwrite
		if err := restoreValidator.ValidatePath(file.Path, categoryName); err != nil {
			// Removing a release or its marker removes it from discovery.
			// Only recreate missing files in known version stores. Never
			// overwrite a release no longer confirmed to be obsolete.
			if categoryName == config.OldCLIVersions && file.SHA256 != "" && config.IsCLIReleaseFile(homePath, file.Path) {
				replace = false
			} else {
				restoreErrors = append(restoreErrors, fmt.Sprintf("unsafe restore destination %s: %v", file.Path, err))
				continue
			}
		}

		srcPath := backupBlobPath(backupFilesDir, file.Path)
		src, err := paths.OpenFile(srcPath, os.O_RDONLY, 0)
		if err != nil {
			restoreErrors = append(restoreErrors, fmt.Sprintf("failed to open backup file for %s: %v", file.Path, err))
			continue
		}
		srcInfo, err := src.Stat()
		if err != nil {
			src.Close()
			restoreErrors = append(restoreErrors, fmt.Sprintf("failed to stat backup file for %s: %v", file.Path, err))
			continue
		}
		if !srcInfo.Mode().IsRegular() {
			src.Close()
			restoreErrors = append(restoreErrors, fmt.Sprintf("backup file for %s is not a regular file", file.Path))
			continue
		}
		if os.Geteuid() == 0 {
			if err := validateBackupOwner(srcInfo, 0); err != nil {
				src.Close()
				restoreErrors = append(restoreErrors, fmt.Sprintf("unsafe backup file for %s: %v", file.Path, err))
				continue
			}
		}
		if srcInfo.Size() < 0 || uint64(srcInfo.Size()) != file.Size {
			src.Close()
			restoreErrors = append(restoreErrors, fmt.Sprintf("backup file for %s has size %d, expected %d", file.Path, srcInfo.Size(), file.Size))
			continue
		}

		targetDir := filepath.Dir(file.Path)
		if err := paths.MkdirAll(targetDir, 0755); err != nil {
			src.Close()
			restoreErrors = append(restoreErrors, fmt.Sprintf("failed to create target directory %s: %v", targetDir, err))
			continue
		}

		restoreErr := restoreFileWithMetadata(file.Path, src, &file, replace)
		srcCloseErr := src.Close()
		if restoreErr == nil {
			restoreErr = srcCloseErr
		}

		if restoreErr != nil {
			restoreErrors = append(restoreErrors, fmt.Sprintf("failed to restore file %s to %s: %v", srcPath, file.Path, restoreErr))
		}
	}

	if len(restoreErrors) > 0 {
		return fmt.Errorf("restore incomplete: %d file(s) failed: %s", len(restoreErrors), strings.Join(restoreErrors, "; "))
	}

	return nil
}

// ListBackups returns a list of available backups
func ListBackups() ([]string, error) {
	backupDir, err := paths.DataDir("backups")
	if err != nil {
		return nil, err
	}

	entries, err := paths.ReadDir(backupDir)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}

	var backups []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".backup.json") {
			continue
		}
		metadata, err := paths.OpenFile(filepath.Join(backupDir, name), os.O_RDONLY, 0)
		if err != nil {
			continue
		}
		if err := metadata.Close(); err != nil {
			continue
		}
		backupName := strings.TrimSuffix(name, ".json")
		if _, err := paths.ReadDir(filepath.Join(backupDir, backupName+".files")); err == nil {
			backups = append(backups, backupName)
		}
	}

	return backups, nil
}

// GetDefaultSafetyConfig returns default safety configuration
func GetDefaultSafetyConfig() *SafetyConfig {
	return &SafetyConfig{
		RequireConfirmation: true,
		MaxDeletionSize:     512000, // 500GB (in MB) - increased for systemd journals and large caches
		SafeMode:            true,
		ShredPasses:         1,
		ProtectedPaths: []string{
			"/bin",
			"/usr/bin",
			"/usr/sbin",
			"/sbin",
			"/etc",
			"/boot",
			"/home",
			"/root",
			"/sys",
			"/proc",
			"/var/log/journal",
			"/run/log/journal",
			// Note: /var/lib removed to allow Docker cleanup
			// Categories should be specific about what they clean
		},
	}
}
