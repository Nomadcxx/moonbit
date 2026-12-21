package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/Nomadcxx/moonbit/internal/paths"
)

// RiskLevel represents the risk level of a cleaning category
type RiskLevel int

const (
	Low RiskLevel = iota
	Medium
	High
)

// String returns the string representation of RiskLevel
func (r RiskLevel) String() string {
	switch r {
	case Low:
		return "Low"
	case Medium:
		return "Medium"
	case High:
		return "High"
	default:
		return "Unknown"
	}
}

// MarshalJSON implements json.Marshaler for RiskLevel
func (r RiskLevel) MarshalJSON() ([]byte, error) {
	return []byte(`"` + r.String() + `"`), nil
}

// UnmarshalJSON implements json.Unmarshaler for RiskLevel
func (r *RiskLevel) UnmarshalJSON(data []byte) error {
	// Remove quotes
	s := string(data)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	parsed, err := ParseRiskLevel(s)
	if err != nil {
		return err
	}
	*r = parsed
	return nil
}

// ParseRiskLevel parses a string into a RiskLevel
func ParseRiskLevel(s string) (RiskLevel, error) {
	switch s {
	case "Low":
		return Low, nil
	case "Medium":
		return Medium, nil
	case "High":
		return High, nil
	default:
		return 0, fmt.Errorf("invalid risk level: %s", s)
	}
}

// CleanAction selects how a category reclaims space.
//
// Unlinking a file a daemon still holds open is the wrong technique: the inode
// survives until the last descriptor closes, so no space is reclaimed, and the
// writer is left with a handle to a file that no longer has a name. Truncation
// reclaims the space immediately and leaves the writer working.
type CleanAction string

const (
	// ActionDelete unlinks the file. The default.
	ActionDelete CleanAction = ""
	// ActionTruncate truncates the file to zero length, leaving it in place.
	ActionTruncate CleanAction = "truncate"
)

// FileInfo represents information about a file
type FileInfo struct {
	Path             string    `json:"path"`
	Size             uint64    `json:"size"`
	ModTime          string    `json:"mod_time"`
	FileID           string    `json:"file_id,omitempty"`
	CategoryName     string    `json:"category_name,omitempty"`
	CategoryRisk     RiskLevel `json:"category_risk,omitempty"`
	CategorySelected bool      `json:"category_selected,omitempty"`
	// CategoryShred and CategoryAction are set by the revalidation gate from the
	// configured category, never trusted from the on-disk cache.
	// See internal/validation/cache.go.
	CategoryShred  bool        `json:"-"`
	CategoryAction CleanAction `json:"-"`
}

// Category represents a cleaning category
type Category struct {
	Name            string     `toml:"name" json:"name"`
	Paths           []string   `toml:"paths" json:"paths,omitempty"`
	Filters         []string   `toml:"filters" json:"filters,omitempty"`
	ExcludePatterns []string   `toml:"exclude_patterns" json:"exclude_patterns,omitempty"`
	Risk            RiskLevel  `toml:"risk" json:"risk"`
	Size            uint64     `toml:"size,omitempty" json:"size,omitempty"`
	FileCount       int        `toml:"file_count,omitempty" json:"file_count,omitempty"`
	Files           []FileInfo `toml:"files,omitempty" json:"files,omitempty"`
	Selected        bool       `toml:"selected" json:"selected,omitempty"`
	ShredEnabled    bool       `toml:"shred,omitempty" json:"shred,omitempty"`
	// Action selects delete (default) or truncate. Truncate is required for files
	// a running daemon holds open -- see CleanAction.
	Action     CleanAction `toml:"action,omitempty" json:"action,omitempty"`
	MinAgeDays int         `toml:"min_age_days,omitempty" json:"min_age_days,omitempty"` // Only clean files older than this many days
}

// ConflictsWith reports whether two matches disagree on how to clean a file.
func (c *Category) ConflictsWith(other *Category) bool {
	return c.Action != other.Action || c.ShredEnabled != other.ShredEnabled || (c.Risk == High) != (other.Risk == High)
}

// Config represents the main configuration
type Config struct {
	Scan struct {
		// MaxDepth is DEPRECATED and currently has no effect: the scanner never
		// reads it. Traversal is bounded by each category's configured Paths and
		// by scan.ignore_patterns, not by depth. Kept so existing config files
		// continue to parse. Do not document it as a working safety limit.
		MaxDepth       int      `toml:"max_depth"`
		IgnorePatterns []string `toml:"ignore_patterns"`
		EnableAll      bool     `toml:"enable_all"`
		DryRunDefault  bool     `toml:"dry_run_default"`
		WorkerCount    int      `toml:"worker_count"` // Deprecated and ignored; retained for existing config files.
	} `toml:"scan"`
	Categories []Category `toml:"categories"`
}

// SessionCache stores scan results for the current session
type SessionCache struct {
	// Keep the generation first so status can verify a summary with a bounded read.
	ScannedAt   time.Time `json:"scanned_at"`
	ScanResults *Category `json:"scan_results"`
	TotalSize   uint64    `json:"total_size"`
	TotalFiles  int       `json:"total_files"`
}

// getRealUserHome returns the actual user's home directory, even when running as root
func getRealUserHome() string {
	home, err := paths.HomeDir()
	if err == nil {
		return home
	}
	return "/root"
}

// DynamicCategories returns cleaning targets detected at runtime rather than
// declared in config. They must be included anywhere the authoritative category
// set is needed, or files scanned from them will fail revalidation.
func DynamicCategories() []Category {
	var categories []Category

	home, err := paths.HomeDir()
	if err != nil {
		return categories
	}

	thumbnailPath := filepath.Join(home, ".cache", "thumbnails")
	if _, err := os.Stat(thumbnailPath); err == nil {
		categories = append(categories, Category{
			Name:       "Thumbnail Cache",
			Paths:      []string{thumbnailPath},
			Risk:       Low,
			Selected:   true,
			MinAgeDays: 30,
		})
	}

	if old := oldCLIVersions(home); len(old) > 0 {
		categories = append(categories, Category{
			Name:  OldCLIVersions,
			Paths: old,
			Risk:  Medium,
		})
	}

	return categories
}

// cliVersionStores are self-updating CLIs that keep every release they ever
// downloaded beside the active one. pointer is the launcher symlink naming the
// active release, relative to home; empty means the CLI runs its newest one.
var cliVersionStores = []struct{ dir, pointer string }{
	{".local/share/claude/versions", ".local/bin/claude"},
	{".local/share/cursor-agent/versions", ".local/bin/cursor-agent"},
	{".codex/packages/app-server-daemon/releases", ".codex/packages/app-server-daemon/current"},
	{".cache/copilot/pkg/linux-x64", ""},
	{".cache/copilot/pkg/linux-arm64", ""},
}

// ponytail: skip nonnumeric release layouts until a store-specific check can identify them.
var releaseName = regexp.MustCompile(`^v?[0-9]+([.][0-9]+)+([-+][a-zA-Z0-9._-]+)?$`)

const OldCLIVersions = "Old AI CLI Versions"

// IsCLIReleaseFile checks the layout of a missing backup destination. It
// cannot establish whether an installed release is safe to remove or replace.
func IsCLIReleaseFile(home, path string) bool {
	path = filepath.Clean(path)
	for _, store := range cliVersionStores {
		rel, ok := strings.CutPrefix(path, filepath.Join(home, store.dir)+"/")
		if !ok {
			continue
		}
		version, _, nested := strings.Cut(rel, "/")
		return releaseName.MatchString(version) && nested == (store.pointer != ".local/bin/claude")
	}
	return false
}

// oldCLIVersions lists releases that are neither active nor the newest. A
// store whose pointer does not resolve into it is skipped entirely: guessing
// the active release wrong would break the CLI.
func oldCLIVersions(home string) []string {
	var old []string
	var inUse []string
	for _, store := range cliVersionStores {
		// Resolving even an in-home symlink would turn its target
		// into an authorized cleanup root.
		dir := filepath.Join(home, store.dir)
		entries, err := paths.ReadDir(dir)
		if err != nil {
			continue
		}
		keep := map[string]bool{}
		if store.pointer != "" {
			target, err := filepath.EvalSymlinks(filepath.Join(home, store.pointer))
			rel, relErr := filepath.Rel(dir, target)
			if err != nil || relErr != nil || rel == "." || strings.HasPrefix(rel, "..") {
				continue
			}
			keep[strings.Split(rel, string(filepath.Separator))[0]] = true
		}
		// A directory named like a release is not sufficient evidence.
		isRelease := func(e os.DirEntry) bool {
			if !releaseName.MatchString(e.Name()) || e.Type()&os.ModeSymlink != 0 {
				return false
			}
			if store.pointer == ".local/bin/claude" {
				info, err := e.Info()
				return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
			}
			if !e.IsDir() {
				return false
			}
			markers := []string{"copilot", "index.js"}
			switch store.pointer {
			case ".local/bin/cursor-agent":
				markers = []string{"cursor-agent", "index.js"}
			case ".codex/packages/app-server-daemon/current":
				markers = []string{"codex", "app-server-daemon"}
			}
			for _, marker := range markers {
				f, err := paths.OpenFile(filepath.Join(dir, e.Name(), marker), os.O_RDONLY, 0)
				if err == nil {
					f.Close()
					return true
				}
			}
			return false
		}
		var releases []string
		var newest string
		var newestTime time.Time
		ambiguous := false
		for _, e := range entries {
			if !isRelease(e) {
				continue
			}
			releases = append(releases, e.Name())
			info, err := e.Info()
			if err != nil {
				newest = ""
				break
			}
			if info.ModTime().After(newestTime) {
				newest, newestTime, ambiguous = e.Name(), info.ModTime(), false
			} else if info.ModTime().Equal(newestTime) {
				ambiguous = true
			}
		}
		if newest == "" || ambiguous {
			continue
		}
		keep[newest] = true
		for _, release := range releases {
			if keep[release] {
				continue
			}
			if inUse == nil {
				inUse = processPaths()
			}
			p := filepath.Join(dir, release)
			if !slices.ContainsFunc(inUse, func(u string) bool { return paths.IsWithin(p, u) }) {
				old = append(old, p)
			}
		}
	}
	return old
}

// processPaths returns the executable, working directory and absolute
// arguments of every live process. A session started before a self-update
// keeps running the old release and lazily loads files from it; JS releases
// run under node, so only the arguments point into them. /proc is readable
// for the user's own processes, or all of them as root.
func processPaths() []string {
	procs, _ := filepath.Glob("/proc/[0-9]*")
	out := []string{}
	for _, proc := range procs {
		for _, link := range []string{"exe", "cwd"} {
			if p, err := os.Readlink(filepath.Join(proc, link)); err == nil {
				out = append(out, strings.TrimSuffix(p, " (deleted)"))
			}
		}
		if cmdline, err := os.ReadFile(filepath.Join(proc, "cmdline")); err == nil {
			for _, arg := range strings.Split(string(cmdline), "\x00") {
				if filepath.IsAbs(arg) {
					out = append(out, arg)
				}
			}
		}
	}
	return out
}

// AuthoritativeCategories is the full set of categories a cached scan result may
// legitimately have come from: those declared in config plus those detected at
// runtime. This is the trust anchor for cache revalidation.
func AuthoritativeCategories(cfg *Config) []Category {
	if cfg == nil {
		return DynamicCategories()
	}
	all := append([]Category{}, cfg.Categories...)
	seen := make(map[string]struct{}, len(all))
	for _, category := range all {
		seen[strings.ToLower(strings.TrimSpace(category.Name))] = struct{}{}
	}
	for _, category := range DynamicCategories() {
		name := strings.ToLower(strings.TrimSpace(category.Name))
		if _, exists := seen[name]; exists || coveredByConfig(category, cfg.Categories) {
			continue
		}
		all = append(all, category)
		seen[name] = struct{}{}
	}
	return all
}

const SessionHistory = "AI Agent Old Sessions"

// CleanupCategories limits both discovery and revalidation. A cached selection
// cannot opt the user into history removal or override quick mode.
func CleanupCategories(cfg *Config, mode string, allowHistory bool) []Category {
	return slices.DeleteFunc(AuthoritativeCategories(cfg), func(cat Category) bool {
		if strings.EqualFold(strings.TrimSpace(cat.Name), SessionHistory) {
			return !allowHistory || mode == "quick"
		}
		return mode == "quick" && (!cat.Selected || cat.Risk != Low)
	})
}

// coveredByConfig reports whether every path of a detected category already
// sits under a configured one. The default config's Thumbnails and the
// detected Thumbnail Cache both name ~/.cache/thumbnails; listing both made a
// scan count each file twice, and the clean's duplicate check then emptied
// the second category.
func coveredByConfig(detected Category, configured []Category) bool {
	if len(detected.Paths) == 0 {
		return false
	}
	for _, p := range detected.Paths {
		covered := false
		for _, c := range configured {
			for _, root := range c.Paths {
				// A filtered root above the detected path takes only some of
				// its files; on the same path the user's filter wins.
				if len(c.Filters) > 0 && !paths.IsWithin(p, root) {
					continue
				}
				if paths.IsWithin(root, p) {
					covered = true
				}
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// DefaultConfig returns a comprehensive configuration with real cleaning targets
func DefaultConfig() *Config {
	userHome := getRealUserHome()
	cfg := &Config{
		Scan: struct {
			MaxDepth       int      `toml:"max_depth"`
			IgnorePatterns []string `toml:"ignore_patterns"`
			EnableAll      bool     `toml:"enable_all"`
			DryRunDefault  bool     `toml:"dry_run_default"`
			WorkerCount    int      `toml:"worker_count"`
		}{
			MaxDepth:       3, // DEPRECATED: not enforced by the scanner (see Config.Scan.MaxDepth)
			IgnorePatterns: []string{"node_modules", ".git", ".svn", ".hg"},
			EnableAll:      true,
			DryRunDefault:  true,
			WorkerCount:    0, // Deprecated and ignored; retained for existing config files.
		},
		Categories: []Category{
			{
				Name:         "Pacman Cache",
				Paths:        []string{"/var/cache/pacman/pkg"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name: "Yay Cache",
				Paths: []string{
					userHome + "/.cache/yay",
					userHome + "/.config/yay/cache",
				},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name: "Paru Cache",
				Paths: []string{
					userHome + "/.cache/paru",
					userHome + "/.config/paru/cache",
				},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name:         "Pamac Cache",
				Paths:        []string{userHome + "/.cache/pamac"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name:            "User Cache",
				Paths:           []string{userHome + "/.cache"},
				Risk:            Low,
				Selected:        true,
				ShredEnabled:    false,
				Filters:         []string{`\.(tmp|temp|bak|backup)$`, `(^|/)(cache|thumbnails|applications|dotnet|gstreamer-1\.0|recently-used\.xbel)$`},
				ExcludePatterns: protectedCachePatterns(),
			},
			{
				Name:         "System Temp",
				Paths:        []string{"/var/tmp"},
				Risk:         Medium,
				Selected:     false,
				ShredEnabled: false,
			},
			{
				Name:         "Thumbnails",
				Paths:        []string{userHome + "/.cache/thumbnails"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
				MinAgeDays:   30, // Only delete thumbnails older than 30 days
			},
			{
				// Rotated artefacts only. The previous filters (`\.log$`, `^syslog`,
				// `^messages`) matched the *active* files rsyslog and friends hold
				// open: unlinking those reclaims nothing until the daemon restarts,
				// breaks the writer, and silently stops logging. Risk is Medium
				// because this is the one category that can break system logging --
				// Low would put it in the quick/automated path.
				Name:         "System Logs",
				Paths:        []string{"/var/log"},
				Risk:         Medium,
				Selected:     false,
				ShredEnabled: false,
				Filters:      rotatedLogFilters(),
			},
			{
				Name:         "Recent Files",
				Paths:        []string{userHome + "/.recently-used.xbel"},
				Risk:         Medium,
				Selected:     false,
				ShredEnabled: false,
			},
			// Cross-distro Package Managers
			{
				Name:         "APT Cache (Debian/Ubuntu)",
				Paths:        []string{"/var/cache/apt/archives"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
				Filters:      []string{`\.deb$`},
			},
			{
				Name:         "DNF Cache (Fedora/RHEL)",
				Paths:        []string{"/var/cache/dnf"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name:         "Zypper Cache (openSUSE)",
				Paths:        []string{"/var/cache/zypp"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			// Additional User Caches
			{
				Name:         "Font Cache",
				Paths:        []string{userHome + "/.cache/fontconfig"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name:         "Mesa Shader Cache",
				Paths:        []string{userHome + "/.cache/mesa_shader_cache"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			// .local/share cleanup
			{
				Name:         "Trash",
				Paths:        []string{userHome + "/.local/share/Trash"},
				Risk:         Low,
				Selected:     false,
				ShredEnabled: false,
			},
			{
				Name:            "Application Logs",
				Paths:           []string{userHome + "/.local/share/xorg"},
				Risk:            Low,
				Selected:        true,
				ShredEnabled:    false,
				Filters:         []string{`\.old$`},
				ExcludePatterns: []string{`\.log$`},
			},
			// Media Server Cleanup
			{
				Name:         "Plex Transcode",
				Paths:        []string{"/var/lib/plexmediaserver/Library/Application Support/Plex Media Server/Cache/Transcode"},
				Risk:         Medium,
				Selected:     false,
				ShredEnabled: false,
			},
			{
				Name:         "Jellyfin Transcode",
				Paths:        []string{"/var/lib/jellyfin/transcodes"},
				Risk:         Medium,
				Selected:     false,
				ShredEnabled: false,
			},
			{
				Name:         "Jellyfin Cache",
				Paths:        []string{"/var/lib/jellyfin/cache"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			// System Cleanup
			{
				Name:         "Crash Reports",
				Paths:        []string{"/var/crash", userHome + "/.local/share/apport/coredump"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			// Development Tools Caches
			{
				Name: "pip Cache",
				Paths: []string{
					userHome + "/.cache/pip",
					userHome + "/.local/share/pip",
					userHome + "/.pip/cache",
				},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name:         "npm Cache",
				Paths:        []string{userHome + "/.npm", userHome + "/.cache/npm"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name: "Cargo Cache",
				Paths: []string{
					userHome + "/.cargo/registry/cache",
					userHome + "/.cargo/registry/index",
					userHome + "/.cargo/git/db",
				},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name:         "Gradle Cache",
				Paths:        []string{userHome + "/.gradle/caches"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			{
				Name: "Maven Cache",
				Paths: []string{
					userHome + "/.m2/repository",
					userHome + "/.m2/wrapper",
				},
				Risk:         Medium,
				Selected:     false,
				ShredEnabled: false,
			},
			{
				Name:         "Go Build Cache",
				Paths:        []string{userHome + "/.cache/go-build"},
				Risk:         Low,
				Selected:     true,
				ShredEnabled: false,
			},
			// Docker (NOTE: Better to use 'docker system prune' commands)
			{
				Name:         "Docker Temp Files",
				Paths:        []string{"/var/lib/docker/tmp"},
				Risk:         Low,
				Selected:     false,
				ShredEnabled: false,
			},
			{
				// dockerd holds each container's *-json.log open for the container's
				// whole lifetime. Deleting it frees nothing while the container runs
				// and breaks `docker logs` until restart, so truncate instead.
				Name:         "Docker Container Logs",
				Paths:        []string{"/var/lib/docker/containers"},
				Risk:         Medium,
				Selected:     false,
				ShredEnabled: false,
				Action:       ActionTruncate,
				Filters:      []string{`\.log$`},
			},
			// NOTE: there is deliberately no "Systemd Journal" category here.
			// journald mmaps its active journal files; unlinking them corrupts the
			// journal, loses rotation state, and reclaims nothing until journald
			// restarts. Use `moonbit journal vacuum` instead, which drives
			// `journalctl --vacuum-*` -- the supported interface. This mirrors the
			// Docker categories shelling out to `docker system prune`.
		},
	}
	cfg.Categories = append(cfg.Categories, AppCacheCategories(userHome)...)
	return cfg
}

// Load loads configuration from file
func Load(path string) (*Config, error) {
	return load(path, true)
}

// LoadReadOnly loads configuration without creating a default config file when
// the requested file is missing. Missing files use in-memory defaults.
func LoadReadOnly(path string) (*Config, error) {
	return load(path, false)
}

func load(path string, createMissing bool) (*Config, error) {
	cfg := DefaultConfig()

	if path == "" {
		// Use default config path
		configPath, err := paths.ConfigFile()
		if err != nil {
			return nil, fmt.Errorf("failed to determine config path: %w", err)
		}
		path = configPath
	}

	file, err := paths.OpenFile(path, os.O_RDONLY, 0)
	if os.IsNotExist(err) {
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("invalid default config: %w", err)
		}
		if createMissing {
			if err := Save(cfg, path); err != nil {
				return nil, fmt.Errorf("failed to save default config: %w", err)
			}
		}
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to open config file: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("failed to stat config file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("config path is not a regular file: %s", path)
	}

	// TOML reuses existing slice entries by index. Never seed a supplied
	// category with another category's paths, risk or selection.
	defaults := cfg.Categories
	cfg.Categories = nil
	meta, err := toml.NewDecoder(file).Decode(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to decode config: %w", err)
	}
	if keys := meta.Undecoded(); len(keys) > 0 {
		return nil, fmt.Errorf("unknown config key %q", keys[0])
	}
	if cfg.Categories == nil && !meta.IsDefined("categories") {
		cfg.Categories = defaults
	}
	if len(cfg.Categories) > 0 {
		cfg.Normalize()
	}
	// Invalid rules must fail closed; defaults could widen cleanup selections.
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	return cfg, nil
}

func rotatedLogFilters() []string {
	return []string{
		`\.\d+$`,      // logrotate: messages.1
		`\.\d+\.gz$`,  // logrotate compressed: messages.1.gz
		`\.gz$`,       // compressed rotations
		`\.old$`,      // *.old
		`\.log\.\d+$`, // foo.log.1
		`-\d{8}$`,     // dated rotations: foo-20260818
		`-\d{8}\.gz$`, // dated + compressed
	}
}

func (cfg *Config) Normalize() {
	// Match the old unrestricted defaults without changing custom targets.
	legacyWorkPaths := map[string]string{
		"System Temp":        "/var/tmp",
		"Plex Transcode":     "/var/lib/plexmediaserver/Library/Application Support/Plex Media Server/Cache/Transcode",
		"Jellyfin Transcode": "/var/lib/jellyfin/transcodes",
	}
	deprecatedDefaults := map[string]bool{
		"Browser Cache (Safe)": true,
		"WebKit Cache":         true,
		"Flatpak Cache":        true,
		"Systemd Journal":      true,
	}

	normalized := make([]Category, 0, len(cfg.Categories))
	seen := make(map[string]bool)
	for _, category := range cfg.Categories {
		if deprecatedDefaults[category.Name] {
			continue
		}
		if root, ok := legacyWorkPaths[category.Name]; ok && slices.Equal(category.Paths, []string{root}) &&
			category.MinAgeDays == 0 && len(category.Filters) == 0 && len(category.ExcludePatterns) == 0 {
			category.Risk = max(Medium, category.Risk)
			category.Selected = false
		}
		if category.Name == "System Logs" {
			category.Risk = max(Medium, category.Risk)
			category.Selected = false
			if slices.Equal(category.Filters, []string{`\.(log|old|backup)$`, `^syslog`, `^messages`, `^daemon\.log`}) {
				category.Filters = rotatedLogFilters()
			}
		}
		// The original Docker rule predates the action field.
		if category.Name == "Docker Container Logs" && slices.Equal(category.Paths, []string{"/var/lib/docker/containers"}) &&
			slices.Equal(category.Filters, []string{`\.log$`}) {
			category.Action = ActionTruncate
		}
		if category.Name == "Application Logs" {
			category.ExcludePatterns = mergeStrings(category.ExcludePatterns, []string{`\.log$`})
		}
		if category.Name == "User Cache" {
			category.ExcludePatterns = mergeStrings(category.ExcludePatterns, protectedCachePatterns())
			for i, filter := range category.Filters {
				category.Filters[i] = strings.ReplaceAll(filter, "browsers|", "")
				category.Filters[i] = strings.ReplaceAll(category.Filters[i], "|browsers", "")
			}
		}
		normalized = append(normalized, category)
		seen[category.Name] = true
	}

	for _, category := range AppCacheCategories(getRealUserHome()) {
		if seen[category.Name] {
			continue
		}
		normalized = append(normalized, category)
		seen[category.Name] = true
	}

	cfg.Categories = normalized
}

func mergeStrings(existing, additions []string) []string {
	seen := make(map[string]bool, len(existing)+len(additions))
	merged := make([]string, 0, len(existing)+len(additions))
	for _, value := range existing {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		merged = append(merged, value)
	}
	for _, value := range additions {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		merged = append(merged, value)
	}
	return merged
}

// Save saves configuration to file
func Save(cfg *Config, path string) error {
	perm := os.FileMode(0644)
	if existing, err := paths.OpenFile(path, os.O_WRONLY, 0); err == nil {
		info, statErr := existing.Stat()
		closeErr := existing.Close()
		if statErr != nil {
			return fmt.Errorf("failed to stat existing config file: %w", statErr)
		}
		if closeErr != nil {
			return fmt.Errorf("failed to close existing config file: %w", closeErr)
		}
		perm = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to inspect config file: %w", err)
	}

	if err := paths.AtomicWriteUserFile(path, 0755, perm, func(file *os.File) error {
		if err := toml.NewEncoder(file).Encode(cfg); err != nil {
			return fmt.Errorf("failed to encode config: %w", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}

// Validate validates the configuration
func (cfg *Config) Validate() error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	if cfg.Scan.MaxDepth < 1 || cfg.Scan.MaxDepth > 10 {
		return fmt.Errorf("max_depth must be between 1 and 10, got %d", cfg.Scan.MaxDepth)
	}
	for _, pattern := range cfg.Scan.IgnorePatterns {
		if strings.TrimSpace(pattern) == "" {
			return fmt.Errorf("scan ignore pattern is empty")
		}
	}

	seen := make(map[string]struct{}, len(cfg.Categories))
	for i, cat := range cfg.Categories {
		name := strings.ToLower(strings.TrimSpace(cat.Name))
		if name == "" {
			return fmt.Errorf("category %d has empty name", i)
		}
		if _, exists := seen[name]; exists {
			return fmt.Errorf("category %q duplicates an existing category name", cat.Name)
		}
		seen[name] = struct{}{}
		if len(cat.Paths) == 0 {
			return fmt.Errorf("category %s has no paths", cat.Name)
		}
		if cat.Risk < Low || cat.Risk > High {
			return fmt.Errorf("category %q has invalid risk level %d", cat.Name, cat.Risk)
		}
		if cat.MinAgeDays < 0 {
			return fmt.Errorf("category %q has negative min_age_days", cat.Name)
		}
		switch cat.Action {
		case ActionDelete, ActionTruncate:
		default:
			return fmt.Errorf("category %q has unknown action %q", cat.Name, cat.Action)
		}
		for _, path := range cat.Paths {
			if strings.TrimSpace(path) == "" {
				return fmt.Errorf("category %q has an empty path", cat.Name)
			}
			if _, err := filepath.Glob(path); err != nil {
				return fmt.Errorf("category %q has invalid path pattern %q: %w", cat.Name, path, err)
			}
		}
		for _, pattern := range cat.Filters {
			if _, err := regexp.Compile(pattern); err != nil {
				return fmt.Errorf("category %q has invalid filter %q: %w", cat.Name, pattern, err)
			}
		}
		for _, pattern := range cat.ExcludePatterns {
			if _, err := regexp.Compile(pattern); err != nil {
				return fmt.Errorf("category %q has invalid exclude pattern %q: %w", cat.Name, pattern, err)
			}
		}
	}

	return nil
}

// CompileIgnoreFilter matches literal ignored components in a path.
func CompileIgnoreFilter(patterns []string) *regexp.Regexp {
	cleaned := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		if pattern != "" {
			cleaned = append(cleaned, regexp.QuoteMeta(pattern))
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	// Literal path components, not unanchored regex substrings. Default
	// ".git" otherwise matches /git in ~/.cargo/git/db and any char+git.
	return regexp.MustCompile(`(?:^|/)(?:` + strings.Join(cleaned, "|") + `)(?:/|$)`)
}

// ExcludedPath checks the file and every directory a scan would prune.
func ExcludedPath(path string, excludes []*regexp.Regexp) bool {
	for len(excludes) > 0 {
		for _, re := range excludes {
			if re.MatchString(filepath.ToSlash(path)) {
				return true
			}
		}
		parent := filepath.Dir(path)
		if parent == path {
			break
		}
		path = parent
	}
	return false
}
