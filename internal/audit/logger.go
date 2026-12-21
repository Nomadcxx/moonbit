package audit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Nomadcxx/moonbit/internal/paths"
)

type Logger struct {
	mu       sync.Mutex
	filePath string
	file     *os.File
}

type LogEntry struct {
	Timestamp time.Time
	Operation string
	User      string
	Args      []string
	Result    string
	Error     error
}

func NewLogger() (*Logger, error) {
	logDir, err := paths.DataDir("logs")
	if err != nil {
		return nil, fmt.Errorf("failed to determine log directory: %w", err)
	}
	if err := paths.MkdirAll(logDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create log directory: %w", err)
	}

	logPath := filepath.Join(logDir, "audit.log")
	file, err := paths.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, fmt.Errorf("failed to open audit log: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("failed to stat audit log: %w", err)
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("audit log is not a regular file: %s", logPath)
	}

	return &Logger{
		filePath: logPath,
		file:     file,
	}, nil
}

func (l *Logger) Log(entry LogEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now()
	}

	if entry.User == "" {
		entry.User = os.Getenv("USER")
		if entry.User == "" {
			entry.User = os.Getenv("SUDO_USER")
		}
		if entry.User == "" {
			entry.User = "unknown"
		}
	}

	logLine := fmt.Sprintf("[%s] user=%s operation=%s args=%v result=%s",
		entry.Timestamp.Format(time.RFC3339),
		entry.User,
		entry.Operation,
		entry.Args,
		entry.Result,
	)

	if entry.Error != nil {
		logLine += fmt.Sprintf(" error=%v", entry.Error)
	}

	logLine += "\n"

	if _, err := l.file.WriteString(logLine); err != nil {
		return fmt.Errorf("failed to write audit log: %w", err)
	}

	return l.file.Sync()
}

func (l *Logger) LogPackageOperation(operation string, packages []string, result string, err error) error {
	return l.Log(LogEntry{
		Operation: fmt.Sprintf("package_%s", operation),
		Args:      packages,
		Result:    result,
		Error:     err,
	})
}

func (l *Logger) LogSystemdOperation(operation string, unit string, result string, err error) error {
	return l.Log(LogEntry{
		Operation: fmt.Sprintf("systemd_%s", operation),
		Args:      []string{unit},
		Result:    result,
		Error:     err,
	})
}

func (l *Logger) LogDockerOperation(operation string, args []string, result string, err error) error {
	return l.Log(LogEntry{
		Operation: fmt.Sprintf("docker_%s", operation),
		Args:      args,
		Result:    result,
		Error:     err,
	})
}

type CleanCounts struct {
	Deleted      int    `json:"deleted"`
	Truncated    int    `json:"truncated"`
	Failed       int    `json:"failed"`
	LogicalBytes uint64 `json:"logical_bytes"`
}

// Only counts and category names belong in the log. Raw errors can include
// every path in a scan.
func (l *Logger) LogCleanOperation(scannedAt time.Time, totals CleanCounts, categories map[string]*CleanCounts, skipped int, outcome string) error {
	details, err := json.Marshal(categories)
	if err != nil {
		return err
	}
	return l.Log(LogEntry{
		Operation: "clean",
		Result: fmt.Sprintf("%s scanned_at=%s deleted=%d truncated=%d failed=%d skipped=%d logical_bytes=%d categories=%s",
			outcome, scannedAt.Format(time.RFC3339Nano), totals.Deleted, totals.Truncated, totals.Failed, skipped, totals.LogicalBytes, details),
	})
}

func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.file != nil {
		return l.file.Close()
	}
	return nil
}
