<div align="center">
  <img src="header.webp" alt="moonbit" />
  
  **A system cleaner for Linux, with a TUI and a CLI**
  
  ![Eldritch Theme](https://img.shields.io/badge/theme-eldritch-37f499?style=flat-square)
  ![License](https://img.shields.io/badge/license-GPL--3.0-blue?style=flat-square)
</div>

---
<details>
<summary>TUI demo</summary>

<img src="demos/tui-full.gif" alt="TUI Demo" loading="lazy">

</details>

## Features
- **Distro Support**: Arch, Debian/Ubuntu, Fedora/RHEL, openSUSE
- **Packaging**: AUR, `.deb` and `.rpm` per release, a Nix flake, and static binaries
- **Package Managers**: Pacman, APT, DNF, Zypper, AUR helpers (yay, paru)
- **Safe Cache Cleanup**: Package caches, temp files, thumbnails, font caches, logs, and conservative system caches
- **App Cache Cleanup**: Deep-scan discovery for IDE, Electron, coding-harness, Bottles, Lutris, and Dart pub cache paths
- **Category File Preview**: On Select Categories, Shift+X lists the files the highlighted category would clean
- **Docker Cleanup**: Images, containers, volumes, build cache
- **Media Servers**: Plex and Jellyfin transcoding cleanup
- **Duplicate Finder**: Locate duplicate files with configurable minimum sizes
- **Automated Maintenance**: Systemd timer mode and daemon mode
- **Safety Controls**: Dry-runs by default, category filtering, and explicit force mode for deletion
- **Desktop launcher** opens a terminal for the `sudo` password prompt.

## Installation

### Arch Linux (AUR)

```bash
yay -S moonbit
# or
paru -S moonbit
```

### Debian / Ubuntu / Fedora

Prebuilt packages are attached to every [release](https://github.com/Nomadcxx/moonbit/releases/latest):

```bash
# Debian 13 (also Ubuntu 25.x)
sudo apt install ./moonbit_<version>_debian13_amd64.deb

# Ubuntu 24.04
sudo apt install ./moonbit_<version>_ubuntu24.04_amd64.deb

# Fedora 42+
sudo dnf install ./moonbit-<version>-1.fedora42.x86_64.rpm
```

These install `/usr/bin/moonbit`.

### Static binary (any distro)

Every release carries static `linux/amd64` and `linux/arm64` binaries and a
`SHA256SUMS` file:

```bash
curl -fsSLO https://github.com/Nomadcxx/moonbit/releases/latest/download/moonbit-linux-amd64
curl -fsSLO https://github.com/Nomadcxx/moonbit/releases/latest/download/SHA256SUMS
sha256sum --check --ignore-missing SHA256SUMS
sudo install -Dm755 moonbit-linux-amd64 /usr/local/bin/moonbit
```

### Quick Install Script

```bash
curl -sSL https://raw.githubusercontent.com/Nomadcxx/moonbit/main/install.sh | sudo bash
```

The source installer needs Go 1.24+, Git, Make, systemd and `sudo`. It installs `/usr/local/bin/moonbit` and puts the launcher and icon under `/usr/local/share`. It leaves package assets in `/usr/share` alone.

### Nix / NixOS

```bash
# Run without installing
nix run github:Nomadcxx/moonbit

# Build from a clone
git clone https://github.com/Nomadcxx/moonbit.git
cd moonbit
nix build
./result/bin/moonbit --help
```

The derivation installs the systemd units under `$out/lib/systemd/system` with
`ExecStart` pointing at the store path.

### Manual Build

To run the installer, install Go 1.24+, Make, systemd and `sudo`.

```bash
git clone https://github.com/Nomadcxx/moonbit.git
cd moonbit
make installer
sudo ./moonbit-installer
```
## Usage

### Interactive TUI

```bash
moonbit              # Launch interactive TUI
```

Search for **moonbit** in your application menu to launch it without a terminal.
moonbit opens a terminal itself and asks for your password there. It honours
`$TERMINAL` when that names a terminal you actually have, then falls back
through ghostty, kitty, foot, alacritty, konsole, ptyxis, GNOME Console,
gnome-terminal, xfce4-terminal and others.

If it picks the wrong one, name yours explicitly:

```bash
MOONBIT_TERMINAL="myterm --exec-flag" moonbit --launcher
```

Set it in `~/.config/environment.d/moonbit.conf` to make it stick.

The TUI offers two scan modes.
- **Quick Scan** includes only categories marked `selected = true` with Low risk.
- **Deep Scan** - Comprehensive scan including logs, system caches, deep-only app caches, and old coding-harness CLI versions

Use **Page Up**, **Page Down**, **Home** and **End** in Results and Select Categories. Press **Shift+X** to inspect the highlighted category's files. Esc or Shift+X closes the preview.

During a scan or cleanup, press **Esc**, **Q** or **Ctrl+C** to cancel. Wait for the current file operation to finish. Cancellation leaves completed changes in place and keeps the scan available for review.

When you enable the daemon or timers, MoonBit disables the other schedule. Choosing Manual in the installer stops and disables both.

### CLI Commands

```bash
# Scanning
moonbit scan                    # Standard scan
moonbit scan --mode quick       # Quick scan (safe caches only)
moonbit scan --mode deep        # Deep scan without conversation history
moonbit scan --no-prompt        # Scan without interactive clean prompt
moonbit scan --list-categories  # Show available categories
moonbit scan --include-category "opencode Caches"
moonbit scan --exclude-category "System Logs"

# Cleaning
moonbit clean                   # Preview what would be deleted (dry-run)
moonbit clean --force           # Actually delete files
moonbit clean --mode quick      # Preview only quick scan categories
moonbit clean --mode deep       # Preview eligible deep-scan files
moonbit clean --include-category "Lutris Prefix Temp" --force
moonbit clean --exclude-category "System Logs" --force

# Package manager cleanup
moonbit pkg orphans             # Preview the package manager's removal plan
moonbit pkg kernels             # Preview older Debian/Ubuntu kernel images

# Docker cleanup
moonbit docker images           # Preview unused-image prune
moonbit docker images --force   # Remove unused images
moonbit docker all              # Preview full prune (includes unused volumes)
moonbit docker all --force      # Remove all unused Docker resources

# Systemd journal
moonbit journal vacuum --size=500M          # Preview
moonbit journal vacuum --time=14d --force   # Apply

# Find duplicates
moonbit duplicates find                    # Find duplicate files
moonbit duplicates find --min-size 10240   # Only files >= 10KB

# Backups
moonbit clean --backup             # Preview cleanup and check restore rules
moonbit clean --backup --force     # Back up the verified files before cleaning
sudo moonbit backup list           # Find the backup name
sudo moonbit backup restore NAME   # Restore missing files

# Daemon
moonbit daemon                  # Run continuous maintenance loop
moonbit daemon --scan 1h --clean 24h
moonbit daemon status           # Show daemon status
```

### Recovery and cleanup records

Use `clean --backup --force` when you need a recovery copy. Allow enough space for the selected files. MoonBit checks restore rules before copying and stops before cleanup if any backup fails. Backups keep file contents, permissions, ownership and category names. You cannot combine backup with shredding. Privileged restore accepts built-in targets and custom categories under your home. Keep those rules available until you finish restoring.

Run `sudo moonbit backup restore NAME` with the name from `sudo moonbit backup list`. MoonBit checks each file against current rules and verifies its checksum. Existing destinations count as conflicts, including logs left empty by truncation. To replace conflicting files throughout the backup, stop any writers and add `--overwrite`. MoonBit still protects installed CLI releases it can no longer identify as obsolete. Check the output for files that failed to restore.

For live cleanup, check `logs/audit.log` under the data directory. Each entry records the scan timestamp, category totals, deletions, truncations, failures, skipped entries and cancellation status. The byte count measures the logical length of affected files. Sparse files, open descriptors, hard links and backup copies affect the disk space you recover. The JSON fields `freed` and `space_freed` use the same measure.

### Configuration

| State | Interactive default | System service |
| --- | --- | --- |
| Rules | `~/.config/moonbit/config.toml` | `/var/lib/moonbit/config/moonbit/config.toml` |
| Scan | `~/.cache/moonbit/scan_results.json` | `/var/cache/moonbit/scan_results.json` |
| Data | `~/.local/share/moonbit` | `/var/lib/moonbit` |

The interactive paths follow `XDG_CONFIG_HOME`, `XDG_CACHE_HOME` and `XDG_DATA_HOME` when set. Look for `scan_summary.json` beside the scan and `backups/` under the data directory. Run `moonbit scan --list-categories` to inspect the effective rules.

- Set `risk` to `0` for Low, `1` for Medium or `2` for High. Quick mode requires Low risk and `selected = true`. Deep mode includes unselected categories. The safety check blocks cleanup of High risk selections.
- Use absolute paths or filesystem globs in `paths`. Set `min_age_days` to retain files modified within that many 24-hour periods. Zero disables the age check. `action = "truncate"` empties files in place. Omitting `action` selects deletion.
- `[scan].ignore_patterns` matches literal path components such as `.git`. Category `filters` match a filename or full path using Go regular expressions. `exclude_patterns` can exclude a file or prune an entire directory. Ignored directories such as `node_modules` can leave part of an old CLI release tree behind.
- When you supply a nonempty category list, MoonBit adds missing built-in app categories in memory and updates legacy log rules. Quick mode skips the unrestricted System Temp, Plex Transcode and Jellyfin Transcode defaults, including older configs. Check for active jobs before selecting those categories in Deep mode.
- A scan counts overlapping files once under the first matching category. Resolve conflicting actions before cleaning. The deprecated `max_depth` and `worker_count` settings have no effect on traversal. `enable_all` and `dry_run_default` do not change scan selection or authorize cleanup.

### Package manager support

| Manager | `pkg orphans` preview | `pkg orphans --force` | `pkg kernels` |
| --- | --- | --- | --- |
| Pacman | Yes | Yes | Unsupported |
| APT | Yes | Yes | Preview and apply with `--force` |
| DNF | Yes | Yes | Unsupported |
| Zypper | Yes | Unsupported | Unsupported |

Run package removal with `sudo`. Cache cleanup for Yay and Paru uses scan categories.

### Safety Notes

Run a fresh scan after upgrading. MoonBit skips old cache entries that lack a file ID or precise modification time. If the scan or configuration changes during review, start again. Panel clients must send the reviewed `scanned_at` timestamp for live cleanup.

`moonbit clean`, `docker` cleanup, `journal vacuum` and `pkg` cleanup preview by default. Pass `--force` to apply. MoonBit rejects `--dry-run=false` on its own and `--force` together with `--dry-run`. Only `clean --backup --force` creates a backup.

**Saved conversations** stay out of ordinary scans, deep scans, the TUI and scheduled cleanup. To review them, run `moonbit scan --include-category "AI Agent Old Sessions"`. Confirming deletion permanently removes eligible transcripts and resume history. The default age threshold is 30 days. If you clean later, repeat the same `--include-category` option.

When you remove duplicates, MoonBit checks that a distinct copy still matches before deleting each file. It refuses to truncate or shred files with multiple hard links.

On Debian and Ubuntu, `pkg kernels` considers only installed kernel images older than the running release and of the same flavour. MoonBit retains the previous release and checks for its kernel and initramfs files. It skips removal if it cannot verify a fallback.

Config, cache, and backup operations reject symlinked path components, including `$HOME`, `~/.config`, `~/.cache`, and `~/.local/share`. Use a bind mount to relocate these directories. For non-elevated runs, `MOONBIT_HOME` overrides `HOME`. When `SUDO_USER` or `PKEXEC_UID` is set, moonbit resolves the invoking account's home and ignores `MOONBIT_HOME`.

Log cleanup targets rotated files only. moonbit will not unlink a log a daemon still holds open: it truncates Docker container logs, and reclaims journal space through `moonbit journal vacuum`, which drives `journalctl --vacuum-*`.

## Automated Cleaning

The system units run as root with `HOME=/root`. They read `/var/lib/moonbit/config/moonbit/config.toml`. Home-relative paths resolve under `/root`. A protected path in another user’s home can block the entire cleanup. Preview with the same service account and environment. See [systemd/README.md](systemd/README.md).

moonbit has two automation modes. Use one at a time:

- **Timer Mode**: lightweight scheduled systemd services
- **Daemon Mode**: a long-running service with configurable scan and clean intervals

### Timer Mode

- **moonbit-scan.timer**: runs `moonbit scan --mode quick --no-prompt` daily at 2 AM with a 30 minute randomized delay
- **moonbit-clean.timer** runs `moonbit clean --force --mode quick --rescan` on Sunday at 3 AM with a randomized delay of up to an hour. It holds one lock through the scan and cleanup.

#### Setup Timers

**Option 1: Using the TUI (Recommended)**

```bash
moonbit  # Launch TUI and select "Schedule Scan & Clean"
```

The TUI allows you to enable or disable timers and view their current status.

**Option 2: Using the Installer**

```bash
sudo ./moonbit-installer  # Select timer schedule during installation
```

**Option 3: Manual Setup**

```bash
# Enable and start scan timer
sudo systemctl enable --now moonbit-scan.timer

# Enable and start clean timer
sudo systemctl enable --now moonbit-clean.timer
```

#### Check Timer Status

```bash
# View active timers
systemctl list-timers moonbit-*

# Check service logs
journalctl -u moonbit-scan.service
journalctl -u moonbit-clean.service
```

#### Customize Timer Schedule

```bash
sudo systemctl edit moonbit-scan.timer
sudo systemctl edit moonbit-clean.timer
```

### Daemon Mode

```bash
sudo systemctl disable --now moonbit-scan.timer moonbit-clean.timer
sudo systemctl enable --now moonbit-daemon.service
```

The daemon defaults to scanning every 1 hour and cleaning every 24 hours. You can customize intervals by editing `moonbit-daemon.service` or by running the daemon directly:

```bash
moonbit daemon --scan 30m --clean 12h
moonbit daemon status
journalctl -u moonbit-daemon.service -f
```

## Development

```bash
make build-all # Build static Linux amd64 and arm64 binaries
make build    # Build binary
make test     # Run tests
make installer # Build installer
```

## License

GPL-3.0

---

<a href="https://github.com/Nomadcxx"><img src="https://raw.githubusercontent.com/Nomadcxx/Nomadcxx/main/assets/rama-mark.svg" height="22" alt="RAMA"></a> — terminal-native tooling for the linux desktop.
[More projects →](https://github.com/Nomadcxx) · [Sponsor](https://github.com/sponsors/Nomadcxx) ❤️
