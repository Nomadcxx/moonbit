package paths

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// IsWithin reports whether path is root or one of its descendants.
func IsWithin(root, path string) bool {
	if root == "" || path == "" {
		return false
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// MatchesPathOrDescendant reports whether candidate is a configured path
// match or a descendant of a glob-expanded configured path.
func MatchesPathOrDescendant(pattern, candidate string) bool {
	if pattern == "" || candidate == "" {
		return false
	}

	roots := []string{pattern}
	if strings.ContainsAny(pattern, "*?[") {
		var err error
		roots, err = filepath.Glob(pattern)
		if err != nil {
			return false
		}
	}
	for _, root := range roots {
		if IsWithin(root, candidate) {
			return true
		}
	}
	return false
}

// homeFromPasswd resolves a home directory through the passwd database rather
// than assuming /home/<name>. Non-standard layouts (LDAP/SSSD, /export/home,
// per-team roots) break that assumption, and the failure is silent: the caller
// falls through to HOME, which is /root under an elevation.
//
// lookup is user.Lookup (by name) or user.LookupId (by numeric uid).
func homeFromPasswd(lookup func(string) (*user.User, error), key string) string {
	u, err := lookup(key)
	if err != nil || u.HomeDir == "" {
		return ""
	}
	if stat, err := os.Stat(u.HomeDir); err != nil || !stat.IsDir() {
		return ""
	}
	return u.HomeDir
}

// existingDir returns path when it is a directory, otherwise "".
func existingDir(path string) string {
	if stat, err := os.Stat(path); err == nil && stat.IsDir() {
		return path
	}
	return ""
}

// HomeDir resolves the invoking user's home when SUDO_USER or PKEXEC_UID is
// set. In those runs it ignores MOONBIT_HOME.
func HomeDir() (string, error) {
	// Recover the human behind an elevation. Both sudo and pkexec drop the
	// original HOME, which under euid 0 leaves /root -- moonbit would then scan
	// and clean root's caches while reporting success, and the user's actual
	// caches would never be touched.
	if os.Geteuid() == 0 {
		if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" {
			if home := homeFromPasswd(user.Lookup, sudoUser); home != "" {
				return home, nil
			}
			// Conventional layout, as a last resort.
			if home := existingDir(filepath.Join("/home", sudoUser)); home != "" {
				return home, nil
			}
			return "", fmt.Errorf("cannot resolve home directory for SUDO_USER=%q; "+
				"set MOONBIT_HOME to the intended home directory", sudoUser)
		}
		// pkexec, which the desktop launcher uses, sets PKEXEC_UID and never
		// SUDO_USER. Without this branch a launcher-started moonbit cleans
		// root's caches instead of yours.
		if pkexecUID := os.Getenv("PKEXEC_UID"); pkexecUID != "" {
			if home := homeFromPasswd(user.LookupId, pkexecUID); home != "" {
				return home, nil
			}
			return "", fmt.Errorf("cannot resolve home directory for PKEXEC_UID=%q; "+
				"set MOONBIT_HOME to the intended home directory", pkexecUID)
		}
	}

	// MOONBIT_HOME remains an override for ordinary runs. During elevation the
	// invoking user's passwd entry is authoritative, so an inherited variable
	// cannot redirect privileged reads and writes to another home.
	if home := os.Getenv("MOONBIT_HOME"); home != "" {
		return home, nil
	}

	if home := os.Getenv("HOME"); home != "" {
		return home, nil
	}

	if current, err := user.Current(); err == nil && current.HomeDir != "" {
		return current.HomeDir, nil
	}

	if os.Geteuid() == 0 {
		return "/root", nil
	}

	return "", fmt.Errorf("unable to determine home directory; set HOME or MOONBIT_HOME")
}

func ConfigFile() (string, error) {
	if configHome := os.Getenv("XDG_CONFIG_HOME"); configHome != "" {
		return filepath.Join(configHome, "moonbit", "config.toml"), nil
	}
	home, err := HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "moonbit", "config.toml"), nil
}

func CacheFile() (string, error) {
	if cacheHome := os.Getenv("XDG_CACHE_HOME"); cacheHome != "" {
		return filepath.Join(cacheHome, "moonbit", "scan_results.json"), nil
	}
	home, err := HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cache", "moonbit", "scan_results.json"), nil
}

func DataDir(parts ...string) (string, error) {
	var base string
	if dataHome := os.Getenv("XDG_DATA_HOME"); dataHome != "" {
		base = filepath.Join(dataHome, "moonbit")
	} else {
		home, err := HomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "share", "moonbit")
	}

	allParts := append([]string{base}, parts...)
	return filepath.Join(allParts...), nil
}

// OwnerID reports the uid/gid of the human behind an elevation (sudo or
// pkexec), when running as root. Root-created files in the user's home are
// otherwise unreadable by that user.
func OwnerID() (uid, gid int, ok bool) {
	if os.Geteuid() != 0 {
		return 0, 0, false
	}
	if name := os.Getenv("SUDO_USER"); name != "" {
		if u, err := user.Lookup(name); err == nil {
			return accountIDs(u)
		}
	}
	if id := os.Getenv("PKEXEC_UID"); id != "" {
		if u, err := user.LookupId(id); err == nil {
			return accountIDs(u)
		}
	}
	return 0, 0, false
}

func accountIDs(u *user.User) (int, int, bool) {
	uid, e1 := strconv.Atoi(u.Uid)
	gid, e2 := strconv.Atoi(u.Gid)
	return uid, gid, e1 == nil && e2 == nil && uid >= 0 && gid >= 0
}
