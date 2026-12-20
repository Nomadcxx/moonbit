// Package units enables and disables moonbit's systemd units for both the
// TUI's Schedule screen and the desktop panel, so the two share one path and
// one diagnostic.
package units

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

const (
	Daemon     = "moonbit-daemon.service"
	ScanTimer  = "moonbit-scan.timer"
	CleanTimer = "moonbit-clean.timer"
)

// Timers are the scheduled scan and clean, which conflict with the daemon.
var Timers = []string{ScanTimer, CleanTimer}

type unitState struct {
	enabled, active bool
}

func readState(name string) (unitState, error) {
	out, err := exec.Command("systemctl", "show", "--property=LoadState,UnitFileState,ActiveState", name).CombinedOutput()
	if err != nil {
		return unitState{}, fmt.Errorf("inspect %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, _ := strings.Cut(line, "=")
		fields[key] = value
	}
	enabled, active := fields["UnitFileState"], fields["ActiveState"]
	if fields["LoadState"] != "loaded" || (enabled != "enabled" && enabled != "disabled") ||
		(active != "active" && active != "inactive" && active != "failed") {
		return unitState{}, fmt.Errorf("cannot verify %s: %s", name, strings.TrimSpace(string(out)))
	}
	return unitState{enabled == "enabled", active == "active"}, nil
}

func setState(name string, want unitState) error {
	have, err := readState(name)
	if err != nil || have == want {
		return err
	}
	for _, change := range []struct {
		needed bool
		action string
	}{
		{have.active && !want.active, "stop"},
		{have.enabled && !want.enabled, "disable"},
		{!have.enabled && want.enabled, "enable"},
		{!have.active && want.active, "start"},
	} {
		if change.needed {
			out, err := exec.Command("systemctl", change.action, name).CombinedOutput()
			if err != nil {
				return fmt.Errorf("%s %s: %w: %s", change.action, name, err, strings.TrimSpace(string(out)))
			}
		}
	}
	return nil
}

// Apply enables exactly the requested schedule. Disabling only affects
// the named units. Capture both runtime and boot state before any changes.
func Apply(action string, names ...string) error {
	if (action != "enable" && action != "disable") || len(names) == 0 ||
		(action == "enable" && slices.Contains(names, Daemon) && len(names) > 1) {
		return fmt.Errorf("invalid schedule request")
	}
	all := []string{Daemon, ScanTimer, CleanTimer}
	for _, name := range names {
		if !slices.Contains(all, name) {
			return fmt.Errorf("unknown schedule unit %q", name)
		}
	}
	before, want := map[string]unitState{}, map[string]unitState{}
	for _, name := range all {
		selected := slices.Contains(names, name)
		if action == "disable" && !selected {
			continue
		}
		state, err := readState(name)
		if err != nil {
			return err
		}
		before[name] = state
		on := action == "enable" && selected
		want[name] = unitState{on, on}
	}
	if err := applySchedule(all, want); err != nil {
		if restoreErr := applySchedule(all, before); restoreErr != nil {
			return fmt.Errorf("%w; failed to restore previous schedule: %v", err, restoreErr)
		}
		return err
	}
	return nil
}

func applySchedule(names []string, states map[string]unitState) error {
	// Stop conflicting units before starting the requested ones.
	for _, active := range []bool{false, true} {
		for _, name := range names {
			if state, ok := states[name]; ok && state.active == active {
				if err := setState(name, state); err != nil {
					return err
				}
			}
		}
	}
	for name, want := range states {
		got, err := readState(name)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("%s did not reach requested state (enabled=%t active=%t)", name, want.enabled, want.active)
		}
	}
	return nil
}
