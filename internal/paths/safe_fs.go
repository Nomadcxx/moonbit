package paths

import (
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var errNotRegularFile = errors.New("not a regular file")

// FileID returns the device and inode identity for files on Linux.
func FileID(info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return strconv.FormatUint(stat.Dev, 16) + ":" + strconv.FormatUint(stat.Ino, 16)
}

// MkdirAll creates path components without following symbolic links.
func MkdirAll(path string, perm os.FileMode) error {
	fd, err := openDir(path, true, perm)
	if err != nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return syscall.Close(fd)
}

// SyncDir persists the names of files created in a directory.
func SyncDir(path string) error {
	fd, err := openDir(path, false, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()
	return syscall.Fsync(fd)
}

// ChmodDir changes a directory's permissions without following symbolic links.
func ChmodDir(path string, perm os.FileMode) error {
	fd, err := openDir(path, false, 0)
	if err != nil {
		return &os.PathError{Op: "chmod", Path: path, Err: err}
	}
	chmodErr := syscall.Fchmod(fd, uint32(perm.Perm()))
	closeErr := syscall.Close(fd)
	if chmodErr != nil {
		return &os.PathError{Op: "chmod", Path: path, Err: chmodErr}
	}
	if closeErr != nil {
		return &os.PathError{Op: "close directory", Path: path, Err: closeErr}
	}
	return nil
}

// OpenFile opens a file without following symbolic links in its path.
func OpenFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	if path == "" {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.ENOENT}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	name := filepath.Base(abs)
	if name == "." || name == string(filepath.Separator) {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EISDIR}
	}

	dirFD, err := openDir(filepath.Dir(abs), false, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer func() { _ = syscall.Close(dirFD) }()

	fd, err := syscall.Openat(dirFD, name,
		flag&^syscall.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK,
		uint32(perm.Perm()))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: errNotRegularFile}
	}
	if flag&syscall.O_TRUNC != 0 {
		if err := file.Truncate(0); err != nil {
			file.Close()
			return nil, &os.PathError{Op: "truncate", Path: path, Err: err}
		}
	}
	return file, nil
}

// Remove unlinks path without following symbolic links in its parent path.
func Remove(path string) error {
	if path == "" {
		return &os.PathError{Op: "remove", Path: path, Err: syscall.ENOENT}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	name := filepath.Base(abs)
	if name == "." || name == string(filepath.Separator) {
		return &os.PathError{Op: "remove", Path: path, Err: syscall.EISDIR}
	}
	dirFD, err := openDir(filepath.Dir(abs), false, 0)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	defer func() { _ = syscall.Close(dirFD) }()
	if err := syscall.Unlinkat(dirFD, name); err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	return nil
}

// RemoveIf reopens a regular file under its parent directory and validates its
// identity immediately before unlinking it. Linux has no unlink-by-descriptor;
// a same-UID writer can still swap the name in the small gap before unlinkat.
func RemoveIf(path string, validate func(os.FileInfo) error) error {
	if path == "" {
		return &os.PathError{Op: "remove", Path: path, Err: syscall.ENOENT}
	}
	if validate == nil {
		return fmt.Errorf("remove validation is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	name := filepath.Base(abs)
	if name == "." || name == string(filepath.Separator) {
		return &os.PathError{Op: "remove", Path: path, Err: syscall.EISDIR}
	}
	dirFD, err := openDir(filepath.Dir(abs), false, 0)
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	defer func() { _ = syscall.Close(dirFD) }()

	fd, err := syscall.Openat(dirFD, name, unix.O_PATH|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open for removal", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return &os.PathError{Op: "stat for removal", Path: path, Err: err}
	}
	if !info.Mode().IsRegular() {
		return &os.PathError{Op: "remove", Path: path, Err: errNotRegularFile}
	}
	if err := validate(info); err != nil {
		return err
	}
	if err := syscall.Unlinkat(dirFD, name); err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	return nil
}

// ReadDir lists entries without following symlinks in the directory path.
func ReadDir(path string) ([]os.DirEntry, error) {
	fd, err := openDir(path, false, 0)
	if err != nil {
		return nil, &os.PathError{Op: "readdir", Path: path, Err: err}
	}
	dir := os.NewFile(uintptr(fd), path)
	entries, readErr := dir.ReadDir(-1)
	closeErr := dir.Close()
	if readErr != nil {
		return nil, &os.PathError{Op: "readdir", Path: path, Err: readErr}
	}
	if closeErr != nil {
		return nil, &os.PathError{Op: "close directory", Path: path, Err: closeErr}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

// AtomicWriteUserFile assigns ownership to newly created state under
// the invoking home. Never chown an existing directory or a published name.
func AtomicWriteUserFile(path string, dirPerm, perm os.FileMode, write func(*os.File) error) error {
	if path == "" || write == nil {
		return &os.PathError{Op: "write", Path: path, Err: syscall.EINVAL}
	}
	uid, gid, elevated := OwnerID()
	if !elevated {
		if os.Geteuid() == 0 && (os.Getenv("SUDO_USER") != "" || os.Getenv("PKEXEC_UID") != "") {
			return fmt.Errorf("cannot resolve invoking account")
		}
		uid, gid = -1, -1
	} else {
		home, err := HomeDir()
		if err != nil || !IsWithin(home, path) {
			return fmt.Errorf("refusing elevated user state outside invoking home: %s", path)
		}
	}
	fd, err := openDirOwned(filepath.Dir(path), true, dirPerm, uid, gid)
	if err != nil {
		return &os.PathError{Op: "create state directory", Path: filepath.Dir(path), Err: err}
	}
	if err := syscall.Close(fd); err != nil {
		return err
	}
	return AtomicWriteFile(path, perm, func(file *os.File) error {
		if err := write(file); err != nil {
			return err
		}
		if elevated {
			return file.Chown(uid, gid)
		}
		return nil
	})
}

// AtomicWriteFile writes through a temporary regular file in the destination
// directory, then replaces the destination with one rename. A failed write
// leaves any existing destination untouched.
func AtomicWriteFile(path string, perm os.FileMode, write func(*os.File) error) error {
	return atomicWrite(path, perm, write, true)
}

// AtomicCreateFile refuses to replace a destination even if it appeared during the write.
func AtomicCreateFile(path string, perm os.FileMode, write func(*os.File) error) error {
	return atomicWrite(path, perm, write, false)
}

func atomicWrite(path string, perm os.FileMode, write func(*os.File) error, overwrite bool) error {
	if path == "" || write == nil {
		return &os.PathError{Op: "write", Path: path, Err: syscall.EINVAL}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return &os.PathError{Op: "write", Path: path, Err: err}
	}
	name := filepath.Base(abs)
	if name == "." || name == string(filepath.Separator) {
		return &os.PathError{Op: "write", Path: path, Err: syscall.EISDIR}
	}
	dirFD, err := openDir(filepath.Dir(abs), false, 0)
	if err != nil {
		return &os.PathError{Op: "open directory", Path: path, Err: err}
	}
	defer func() { _ = syscall.Close(dirFD) }()

	existingFD, err := syscall.Openat(dirFD, name,
		syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err == nil {
		var existing syscall.Stat_t
		statErr := syscall.Fstat(existingFD, &existing)
		closeErr := syscall.Close(existingFD)
		if statErr != nil {
			return &os.PathError{Op: "stat destination", Path: path, Err: statErr}
		}
		if closeErr != nil {
			return &os.PathError{Op: "close destination", Path: path, Err: closeErr}
		}
		if existing.Mode&syscall.S_IFMT != syscall.S_IFREG {
			return &os.PathError{Op: "write", Path: path, Err: errNotRegularFile}
		}
	} else if !errors.Is(err, syscall.ENOENT) {
		return &os.PathError{Op: "open destination", Path: path, Err: err}
	}

	var tempName string
	var temp *os.File
	committed := false
	defer func() {
		if temp != nil {
			_ = temp.Close()
		}
		if tempName != "" && !committed {
			// Preserve the primary error; temporary-file cleanup is best effort.
			_ = syscall.Unlinkat(dirFD, tempName)
		}
	}()

	for attempts := 0; attempts < 10; attempts++ {
		var random [16]byte
		if _, err := cryptorand.Read(random[:]); err != nil {
			return &os.PathError{Op: "create temporary file", Path: path, Err: err}
		}
		tempName = ".moonbit-" + hex.EncodeToString(random[:]) + ".tmp"
		fd, err := syscall.Openat(dirFD, tempName,
			syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK,
			uint32(perm.Perm()))
		if errors.Is(err, syscall.EEXIST) {
			tempName = ""
			continue
		}
		if err != nil {
			return &os.PathError{Op: "create temporary file", Path: path, Err: err}
		}
		temp = os.NewFile(uintptr(fd), filepath.Join(filepath.Dir(abs), tempName))
		break
	}
	if temp == nil {
		return &os.PathError{Op: "create temporary file", Path: path, Err: syscall.EEXIST}
	}
	if err := write(temp); err != nil {
		return fmt.Errorf("write temporary file for %s: %w", path, err)
	}
	if err := temp.Sync(); err != nil {
		return &os.PathError{Op: "sync temporary file", Path: path, Err: err}
	}
	if err := temp.Close(); err != nil {
		temp = nil
		return &os.PathError{Op: "close temporary file", Path: path, Err: err}
	}
	temp = nil
	if overwrite {
		err = syscall.Renameat(dirFD, tempName, dirFD, name)
	} else {
		err = unix.Renameat2(dirFD, tempName, dirFD, name, unix.RENAME_NOREPLACE)
	}
	if err != nil {
		return &os.PathError{Op: "rename temporary file", Path: path, Err: err}
	}
	committed = true
	if err := syscall.Fsync(dirFD); err != nil {
		return &os.PathError{Op: "sync destination directory", Path: path, Err: err}
	}
	return nil
}

func openDir(path string, create bool, perm os.FileMode) (int, error) {
	return openDirOwned(path, create, perm, -1, -1)
}

func openDirOwned(path string, create bool, perm os.FileMode, uid, gid int) (int, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return -1, err
	}
	fd, err := syscall.Open(string(filepath.Separator), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}

	parts := strings.Split(strings.TrimPrefix(filepath.Clean(abs), string(filepath.Separator)), string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		next, openErr := syscall.Openat(fd, part,
			syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if errors.Is(openErr, syscall.ENOENT) && create {
			mkdirErr := syscall.Mkdirat(fd, part, uint32(perm.Perm()))
			if mkdirErr != nil && !errors.Is(mkdirErr, syscall.EEXIST) {
				_ = syscall.Close(fd)
				return -1, mkdirErr
			}
			next, openErr = syscall.Openat(fd, part,
				syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
			if openErr == nil && mkdirErr == nil && uid >= 0 {
				if openErr = syscall.Fchown(next, uid, gid); openErr != nil {
					_ = syscall.Close(next)
				}
			}
		}
		if openErr != nil {
			_ = syscall.Close(fd)
			return -1, openErr
		}
		if closeErr := syscall.Close(fd); closeErr != nil {
			_ = syscall.Close(next)
			return -1, closeErr
		}
		fd = next
	}
	return fd, nil
}
