package ui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Nomadcxx/moonbit/internal/audit"
	"github.com/Nomadcxx/moonbit/internal/cleaner"
	"github.com/Nomadcxx/moonbit/internal/config"
	"github.com/Nomadcxx/moonbit/internal/docker"
	"github.com/Nomadcxx/moonbit/internal/oplock"
	"github.com/Nomadcxx/moonbit/internal/paths"
	"github.com/Nomadcxx/moonbit/internal/scanner"
	"github.com/Nomadcxx/moonbit/internal/session"
	"github.com/Nomadcxx/moonbit/internal/units"
	"github.com/Nomadcxx/moonbit/internal/utils"
	"github.com/Nomadcxx/moonbit/internal/validation"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// loadASCIIArt loads the ASCII art from ascii.txt file
func loadASCIIArt() string {
	// Try to load from ascii.txt in the current directory or project root
	possiblePaths := []string{
		"ascii.txt",
		"../ascii.txt",
		"../../ascii.txt",
		"/usr/share/moonbit/ascii.txt",
	}

	for _, path := range possiblePaths {
		if data, err := os.ReadFile(path); err == nil {
			return string(data)
		}
	}

	// Fallback ASCII if file not found
	return `
█▀▄▀█ ▄▀▀▀▄ ▄▀▀▀▄ █▄  █ █▀▀▀▄ ▀▀█▀▀ ▀▀█▀▀    ▄▀    ▄▀
█   █ █   █ █   █ █ ▀▄█ █▀▀▀▄   █     █    ▄▀    ▄▀
▀   ▀  ▀▀▀   ▀▀▀  ▀   ▀ ▀▀▀▀  ▀▀▀▀▀   ▀   ▀     ▀
`
}

// ASCII header loaded from ascii.txt
var asciiHeader = loadASCIIArt()

// View modes for the TUI
type ViewMode string

const (
	ModeWelcome       ViewMode = "welcome"
	ModeScanProgress  ViewMode = "scan_progress"
	ModeResults       ViewMode = "results"
	ModeSelect        ViewMode = "select"
	ModeConfirm       ViewMode = "confirm"
	ModeClean         ViewMode = "clean"
	ModeComplete      ViewMode = "complete"
	ModeSchedule      ViewMode = "schedule"
	ModeDocker        ViewMode = "docker"
	ModeDockerConfirm ViewMode = "docker_confirm"
)

// CategoryInfo represents a cleanable category for UI
type CategoryInfo struct {
	Name    string
	Enabled bool
	Files   int
	Bytes   uint64
	Action  config.CleanAction
	group   []config.FileInfo
	Size    string
}

// Model represents the MoonBit TUI state
type Model struct {
	width  int
	height int
	mode   ViewMode

	// Menu selection
	menuIndex   int
	menuOptions []string
	scanMode    string // "quick" or "deep"

	// Scan state
	scanActive  bool
	scanStarted time.Time
	cancel      context.CancelFunc
	progress    tickMsg
	scanResults *config.SessionCache

	currentPhase string
	scanError    string
	scanWarning  string
	filesScanned int
	bytesScanned uint64
	currentFile  string

	// Clean state
	cleanActive         bool
	cleanStarted        time.Time
	cleanError          string
	cleanWarning        string
	cleanActionFailures int
	cleanFilesDeleted   int
	cleanFilesTruncated int
	cleanBytesFreed     uint64

	// Categories for selection
	categories    []CategoryInfo
	selectedCount int
	confirmOffset int

	// Shift+X popup listing the highlighted category's files
	filePreviewOpen   bool
	filePreviewOffset int

	// Viewports for scrolling
	categoryViewport viewport.Model
	resultsViewport  viewport.Model
	viewportReady    bool

	// Settings
	configError     error
	cfg             *config.Config
	dockerOperation string
	scheduleStatus  *scheduleStatusMsg
}

// NewModel creates a new MoonBit model
func NewModel() Model {
	cfg, err := config.Load("")
	return Model{
		configError: err,
		width:       80,
		height:      24,
		mode:        ModeWelcome,
		menuIndex:   0,
		menuOptions: []string{
			"Quick Scan (Safe caches only)",
			"Deep Scan (Excludes saved conversations)",
			"Review Results",
			"Docker Cleanup",
			"Schedule Scan & Clean",
			"Exit",
		},
		scanMode: "quick", // Default to quick mode
		cfg:      cfg,
	}
}

// Start launches the MoonBit TUI
func Start() {
	p := tea.NewProgram(NewModel(), tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error running MoonBit: %v\n", err)
		os.Exit(1)
	}
}

// Init initializes the model
func (m Model) Init() tea.Cmd {
	return nil
}

// Update handles messages - implements tea.Model interface
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.configError != nil {
		if _, ok := msg.(tea.KeyMsg); ok {
			return m, tea.Quit
		}
		return m, nil
	}
	var cmd tea.Cmd
	var cmds []tea.Cmd

	// Process message based on type
	switch msg := msg.(type) {
	case tea.KeyMsg:
		return m.handleKey(msg)
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height

		// Reserve the header, panel, summary and footer before paging rows.
		width := max(1, m.width-10)
		if !m.viewportReady {
			m.categoryViewport = viewport.New(width, 1)
			m.resultsViewport = viewport.New(width, 1)
			m.viewportReady = true
		}
		m.categoryViewport.Width = width
		m.resultsViewport.Width = width
		m.categoryViewport.Height = max(1, m.height-17)
		m.resultsViewport.Height = max(1, m.height-15)
		m.confirmOffset = min(m.confirmOffset, max(0, m.selectedCount-m.confirmPageSize()))
		if m.filePreviewOpen {
			m.filePreviewOffset = min(m.filePreviewOffset, max(0, m.categories[m.menuIndex].Files-m.previewBodyHeight()))
		}
	case tickMsg:
		if msg == nil || msg != m.progress {
			return m, nil
		}
		if m.cancel != nil {
			select {
			case update := <-msg:
				m.currentPhase = update.Phase
				m.filesScanned = update.FilesScanned
				if m.cleanActive {
					m.currentPhase = fmt.Sprintf("Processed %d/%d files (%s)", update.FilesScanned, update.Total, utils.HumanizeBytes(update.BytesScanned))
				}
				m.bytesScanned = update.BytesScanned
				m.currentFile = update.CurrentPath
			default:
			}
		}
		return m, tick(msg)
	case scanCompleteMsg:
		if !m.scanActive {
			return m, nil
		}
		m.finishOperation()
		return m.handleScanComplete(msg)
	case cleanCompleteMsg:
		if !m.cleanActive {
			return m, nil
		}
		m.finishOperation()
		return m.handleCleanComplete(msg)
	case timerCommandMsg:
		m.currentPhase = msg.message
		// Refresh status asynchronously after applying a systemd change.
		if m.mode == ModeSchedule {
			return m, runScheduleStatus()
		}
		return m, nil
	case scheduleStatusMsg:
		m.scheduleStatus = &msg
		return m, nil
	case dockerCompleteMsg:
		return m.handleDockerComplete(msg)
	}

	// Update viewport if in relevant modes
	if m.mode == ModeSelect {
		m.categoryViewport, cmd = m.categoryViewport.Update(msg)
		cmds = append(cmds, cmd)
	} else if m.mode == ModeResults {
		m.resultsViewport, cmd = m.resultsViewport.Update(msg)
		cmds = append(cmds, cmd)
	}

	return m, tea.Batch(cmds...)
}

// handleCompleteKey handles keypresses in complete mode
func (m Model) handleCompleteKey() (tea.Model, tea.Cmd) {
	m.mode = ModeWelcome
	m.menuIndex = 0
	// Clear clean results
	m.cleanFilesDeleted = 0
	m.cleanFilesTruncated = 0
	m.cleanBytesFreed = 0
	m.cleanError = ""
	m.cleanWarning = ""
	m.cleanActionFailures = 0
	return m, nil
}

// handleKey processes keyboard input
func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.scanActive || m.cleanActive {
		switch msg.String() {
		case "esc", "ctrl+c", "q":
			if m.cancel != nil {
				m.cancel()
				m.cancel = nil
				m.currentPhase = "Cancelling…"
			}
		}
		return m, nil
	}
	if m.mode == ModeSelect {
		if m.filePreviewOpen {
			return m.handleFilePreviewKey(msg)
		}
		if isShiftX(msg) && m.menuIndex < len(m.categories) {
			m.filePreviewOpen = true
			m.filePreviewOffset = 0
			return m, nil
		}
		page := max(1, m.categoryViewport.Height)
		switch msg.String() {
		case "pgup":
			m.menuIndex = max(0, m.menuIndex-page)
		case "pgdown":
			m.menuIndex = min(m.maxMenuIndex(), m.menuIndex+page)
		case "home":
			m.menuIndex = 0
		case "end":
			m.menuIndex = m.maxMenuIndex()
		}
	}
	if m.mode == ModeConfirm {
		page := m.confirmPageSize()
		last := max(0, m.selectedCount-page)
		switch msg.String() {
		case "pgup":
			m.confirmOffset = max(0, m.confirmOffset-page)
		case "pgdown":
			m.confirmOffset = min(last, m.confirmOffset+page)
		case "home":
			m.confirmOffset = 0
		case "end":
			m.confirmOffset = last
		case "esc":
			m.mode = ModeSelect
			m.menuIndex = len(m.categories) + 1
			return m, nil
		}
	}
	if m.mode == ModeResults {
		switch msg.String() {
		case "up", "down", "pgup", "pgdown", "home", "end":
			m.resultsViewport.SetContent(m.resultsContent())
			switch msg.String() {
			case "up":
				m.resultsViewport.ScrollUp(1)
			case "down":
				m.resultsViewport.ScrollDown(1)
			case "pgup":
				m.resultsViewport.PageUp()
			case "pgdown":
				m.resultsViewport.PageDown()
			case "home":
				m.resultsViewport.GotoTop()
			case "end":
				m.resultsViewport.GotoBottom()
			}
			return m, nil
		}
	}

	switch msg.String() {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "up":
		if m.menuIndex > 0 {
			m.menuIndex--
		}
	case "down":
		maxIndex := m.maxMenuIndex()
		if m.menuIndex < maxIndex {
			m.menuIndex++
		}
	case "enter", " ":
		// Handle complete mode specially
		if m.mode == ModeComplete {
			return m.handleCompleteKey()
		}
		return m.handleMenuSelect()
	case "esc":
		if m.mode == ModeComplete {
			return m.handleCompleteKey()
		}
		if m.mode != ModeWelcome {
			m.mode = ModeWelcome
			m.menuIndex = 0
		}
	}

	return m, nil
}

func (m Model) maxMenuIndex() int {
	switch m.mode {
	case ModeSelect:
		return len(m.categories) + 2 // categories + Select All + Clean + Back
	case ModeConfirm:
		return 1 // Confirm & Clean, Cancel
	case ModeSchedule:
		return 4 // Enable daemon, disable daemon, enable timers, disable timers, back
	case ModeDocker:
		return 2 // Images, all resources, back
	case ModeDockerConfirm:
		return 1 // Confirm, cancel
	default:
		return len(m.menuOptions) - 1
	}
}

// handleMenuSelect processes menu selection
func (m Model) handleMenuSelect() (tea.Model, tea.Cmd) {
	switch m.mode {
	case ModeWelcome:
		switch m.menuIndex {
		case 0: // Quick Scan
			m.scanMode = "quick"
			return m.startScan()
		case 1: // Deep Scan
			m.scanMode = "deep"
			return m.startScan()
		case 2: // Review Results
			return m.showResults()
		case 3: // Docker Cleanup
			return m.showDockerMenu()
		case 4: // Schedule Scan & Clean
			return m.showSchedule()
		case 5: // Exit
			return m, tea.Quit
		}
	case ModeResults:
		// Pressing Enter on results view goes to category selection
		if m.scanResults != nil && len(m.categories) > 0 {
			m.mode = ModeSelect
			m.menuIndex = 0
		}
		return m, nil
	case ModeConfirm:
		if m.menuIndex == 0 { // Confirm & Clean (first option)
			return m.executeClean()
		} else { // Cancel (second option, menuIndex == 1)
			m.mode = ModeSelect
			m.menuIndex = 0
			return m, nil
		}
	case ModeSelect:
		totalOptions := len(m.categories) + 3 // categories + Select All + Clean + Back

		if m.menuIndex == totalOptions-1 { // Back
			m.mode = ModeResults
			m.menuIndex = 0
		} else if m.menuIndex == totalOptions-2 { // Clean Selected
			return m.showConfirm()
		} else if m.menuIndex == len(m.categories) { // Select All
			// Toggle select all
			allSelected := true
			for _, cat := range m.categories {
				if !cat.Enabled {
					allSelected = false
					break
				}
			}
			// If all selected, deselect all. Otherwise, select all
			for i := range m.categories {
				m.categories[i].Enabled = !allSelected
			}
			m.updateSelectedCount()
		} else if m.menuIndex >= 0 && m.menuIndex < len(m.categories) {
			// Toggle individual category
			m.categories[m.menuIndex].Enabled = !m.categories[m.menuIndex].Enabled
			m.updateSelectedCount()
		}
	case ModeSchedule:
		switch m.menuIndex {
		case 0: // Enable Daemon Mode
			m.currentPhase = ""
			return m.executeDaemonCommand("enable")
		case 1: // Disable Daemon Mode
			m.currentPhase = ""
			return m.executeDaemonCommand("disable")
		case 2: // Enable Both Timers
			m.currentPhase = ""
			return m.executeTimerCommands("enable")
		case 3: // Disable Both Timers
			m.currentPhase = ""
			return m.executeTimerCommands("disable")
		case 4: // Back
			m.mode = ModeWelcome
			m.menuIndex = 0
			m.currentPhase = ""
			return m, nil
		}
	case ModeDocker:
		switch m.menuIndex {
		case 0: // Clean Unused Images
			return m.showDockerConfirm("images")
		case 1: // Clean All Unused Resources
			return m.showDockerConfirm("all")
		case 2: // Back
			m.mode = ModeWelcome
			m.menuIndex = 0
			return m, nil
		}
	case ModeDockerConfirm:
		if m.menuIndex == 0 {
			return m.executeDockerCleanup(m.dockerOperation)
		}
		m.mode = ModeDocker
		m.menuIndex = 0
		m.dockerOperation = ""
		return m, nil
	}

	return m, nil
}

// A tick carries its own operation's channel. A late tick cannot restart
// polling for a completed operation or overwrite a newer operation's state.
type tickMsg chan scanProgressMsg

func tick(updates tickMsg) tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg { return updates })
}

func (m *Model) beginOperation() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.progress = make(tickMsg, 1)
	return ctx
}

func (m *Model) finishOperation() {
	if m.cancel != nil {
		m.cancel()
	}
	m.cancel = nil
	m.progress = nil
}

// Keep only the latest update. Each operation has a single producer.
func (updates tickMsg) publish(update scanProgressMsg) {
	if updates == nil {
		return
	}
	select {
	case <-updates:
	default:
	}
	updates <- update
}

// startScan initiates scanning
func (m Model) startScan() (tea.Model, tea.Cmd) {
	m.mode = ModeScanProgress
	m.scanActive = true
	m.cleanError = ""
	m.resultsViewport.GotoTop()
	m.scanStarted = time.Now()
	ctx := m.beginOperation()
	if m.scanMode == "deep" {
		m.currentPhase = "Starting deep scan..."
	} else {
		m.currentPhase = "Starting quick scan (safe caches)..."
	}

	// Reset progress state
	m.filesScanned = 0
	m.bytesScanned = 0
	m.currentFile = ""

	return m, tea.Batch(runScanCmd(ctx, m.cfg, m.scanMode, m.progress), tick(m.progress))
}

// runScanCmd executes the scan using the scanner package directly
func runScanCmd(ctx context.Context, cfg *config.Config, scanMode string, updates tickMsg) tea.Cmd {
	return func() tea.Msg {
		// The daemon, the timers and the desktop panel write the same cache.
		release, err := oplock.TryAcquire()
		if err != nil {
			return scanCompleteMsg{Success: false, Error: "Moonbit is busy: " + err.Error() + ". Try again in a moment."}
		}
		defer release()
		categories := config.CleanupCategories(cfg, scanMode, false)
		s := scanner.NewScanner(cfg)

		seen := make(map[string]*config.Category)
		var scannedCategories []config.Category
		var scanFailures []string
		var totalSize uint64
		var totalFiles int

		// Scan categories based on mode
		for _, category := range categories {
			if ctx.Err() != nil {
				return scanCompleteMsg{Error: "Scan cancelled"}
			}
			if !uiCategoryPathExists(category) {
				continue
			}

			updates.publish(scanProgressMsg{Phase: category.Name, FilesScanned: totalFiles, BytesScanned: totalSize})
			progressCh := make(chan scanner.ScanMsg, 10)
			go s.ScanCategory(ctx, &category, progressCh)

			// Collect results for this category
			for msg := range progressCh {
				if p := msg.Progress; p != nil {
					updates.publish(scanProgressMsg{Phase: category.Name, FilesScanned: totalFiles + p.FilesScanned, BytesScanned: totalSize + p.Bytes, CurrentPath: p.Path})
				}
				if msg.Complete != nil {
					if err := scanner.Deduplicate(msg.Complete.Stats, seen); err != nil {
						return scanCompleteMsg{Error: err.Error()}
					}
					scannedCategories = append(scannedCategories, *msg.Complete.Stats)
					totalSize += msg.Complete.Stats.Size
					totalFiles += msg.Complete.Stats.FileCount

					break
				}
				if msg.Error != nil {
					scanFailures = append(scanFailures, fmt.Sprintf("%s: %v", category.Name, msg.Error))
					break
				}
			}
		}

		if ctx.Err() != nil {
			return scanCompleteMsg{Error: "Scan cancelled"}
		}
		if len(scanFailures) > 0 && len(scannedCategories) == 0 {
			return scanCompleteMsg{Success: false, Error: "All categories failed: " + formatScanFailures(scanFailures)}
		}

		// Save to cache
		cache := &config.SessionCache{
			ScanResults: &config.Category{
				Name:  "Total Cleanable",
				Files: make([]config.FileInfo, 0, totalFiles),
			},
			TotalSize:  totalSize,
			TotalFiles: totalFiles,
			ScannedAt:  time.Now(),
		}

		// Aggregate all files
		for i, cat := range scannedCategories {
			cache.ScanResults.Files = append(cache.ScanResults.Files, cat.Files...)
			scannedCategories[i].Files = nil
		}

		sessionMgr, err := session.NewManager()
		if err != nil {
			return scanCompleteMsg{
				Success: false,
				Error:   fmt.Sprintf("failed to create session manager: %v", err),
			}
		}

		if ctx.Err() != nil {
			return scanCompleteMsg{Error: "Scan cancelled"}
		}
		if err := sessionMgr.Save(cache); err != nil {
			return scanCompleteMsg{
				Success: false,
				Error:   fmt.Sprintf("failed to save cache: %v", err),
			}
		}

		return scanCompleteMsg{
			Success:    true,
			Warning:    partialScanWarning(scanFailures),
			Categories: scannedCategories,
			Cache:      cache,
			TotalSize:  totalSize,
			TotalFiles: totalFiles,
		}
	}
}

// handleScanComplete processes scan completion
func (m Model) handleScanComplete(msg scanCompleteMsg) (tea.Model, tea.Cmd) {
	m.scanActive = false

	if !msg.Success {
		m.scanResults = nil
		m.categories = nil
		m.currentPhase = "Scan failed: " + msg.Error
		m.scanError = msg.Error
		m.scanWarning = ""
		m.mode = ModeResults // Show error in results view
		return m, nil
	}
	m.scanWarning = msg.Warning

	// Display the exact files that produced the counts, even if a later
	// scan has already replaced the on-disk cache.
	m.scanResults = msg.Cache
	m.scanError = ""
	m.parseScanResults(msg.Cache, msg.Categories)
	m.mode = ModeSelect
	m.menuIndex = 0
	return m, nil
}

// showResults displays scan results
func (m Model) showResults() (tea.Model, tea.Cmd) {
	m.scanMode = "deep"
	m.resultsViewport.GotoTop()
	m.cleanError = ""
	m.scanResults = nil
	m.categories = nil
	m.scanError = ""
	cache, err := m.loadSessionCache()
	if err == nil {
		cache, _, err = validation.RevalidateCache(cache, config.CleanupCategories(m.cfg, m.scanMode, false), validation.CacheOptions{IgnorePatterns: m.cfg.Scan.IgnorePatterns})
	}
	if err != nil {
		m.scanError = err.Error()
		m.currentPhase = "Cannot review scan: " + m.scanError
	} else {
		m.scanResults = cache
		m.parseScanResults(cache, nil)
	}
	m.mode = ModeResults
	return m, nil
}

// parseScanResults converts cache to UI categories
func (m *Model) parseScanResults(cache *config.SessionCache, categories []config.Category) {
	m.categories = []CategoryInfo{}

	// If we have fresh categories from scan, use those
	if len(categories) > 0 {
		offset := 0
		for _, cat := range categories {
			if cat.FileCount > 0 {
				var group []config.FileInfo
				if cache != nil && cache.ScanResults != nil && cat.FileCount <= len(cache.ScanResults.Files)-offset {
					group = cache.ScanResults.Files[offset : offset+cat.FileCount]
					offset += cat.FileCount
				}
				m.categories = append(m.categories, CategoryInfo{
					Name:    cat.Name,
					Files:   cat.FileCount,
					Bytes:   cat.Size,
					Action:  cat.Action,
					group:   group,
					Size:    utils.HumanizeBytes(cat.Size),
					Enabled: true,
				})
			}
		}
	} else if cache != nil && cache.TotalFiles > 0 {
		// A revalidated cache has category provenance, including dynamic rules.
		rules := config.CleanupCategories(m.cfg, "deep", false)
		categoryMap := make(map[string]*CategoryInfo, len(rules))
		for _, cat := range rules {
			categoryMap[cat.Name] = &CategoryInfo{Name: cat.Name, Action: cat.Action, Enabled: true}
		}
		if cache.ScanResults != nil {
			var previous *CategoryInfo
			for i, file := range cache.ScanResults.Files {
				info := categoryMap[file.CategoryName]
				if file.CategoryName == "" {
					// Legacy paths can be grouped for display only.
					for _, cat := range rules {
						if slices.ContainsFunc(cat.Paths, func(path string) bool { return paths.MatchesPathOrDescendant(path, file.Path) }) {
							info = categoryMap[cat.Name]
							break
						}
					}
				}
				if info == nil {
					previous = nil
					continue
				}
				if info.Files == 0 {
					info.group = cache.ScanResults.Files[i : i+1]
				} else if previous == info && info.group != nil {
					info.group = info.group[:info.Files+1]
				} else {
					info.group = nil
				}
				previous = info
				info.Files++
				info.Bytes += file.Size
			}
		}
		for _, cat := range rules {
			info := categoryMap[cat.Name]
			if info.Files > 0 {
				info.Size = utils.HumanizeBytes(info.Bytes)
				m.categories = append(m.categories, *info)
			}
		}

		// If we couldn't reconstruct, show aggregate
		if len(m.categories) == 0 && cache.TotalFiles > 0 {
			m.categories = append(m.categories, CategoryInfo{
				Name:    "Cleanable Files",
				Files:   cache.TotalFiles,
				Bytes:   cache.TotalSize,
				Size:    utils.HumanizeBytes(cache.TotalSize),
				Enabled: true,
			})
		}
	}
	m.updateSelectedCount()
}

// updateSelectedCount updates the count of selected categories
func (m *Model) updateSelectedCount() {
	count := 0
	for _, cat := range m.categories {
		if cat.Enabled {
			count++
		}
	}
	m.selectedCount = count
}

// startClean initiates cleaning process
func (m Model) startClean() (tea.Model, tea.Cmd) {
	if m.scanResults == nil {
		m.currentPhase = "No scan results found. Run a scan first."
		return m, nil
	}

	m.mode = ModeSelect
	return m, nil
}

// showConfirm displays confirmation dialog
func (m Model) showConfirm() (tea.Model, tea.Cmd) {
	m.mode = ModeConfirm
	m.confirmOffset = 0
	m.menuIndex = 0 // Default to Confirm & Clean (first option)
	return m, nil
}

// executeClean performs the actual cleaning
func (m Model) executeClean() (tea.Model, tea.Cmd) {
	m.mode = ModeClean
	m.menuIndex = 0
	m.cleanActive = true
	m.cleanStarted = time.Now()
	m.cleanFilesDeleted = 0
	m.cleanFilesTruncated = 0
	m.cleanBytesFreed = 0
	m.cleanError = ""
	m.cleanWarning = ""
	m.cleanActionFailures = 0
	m.currentPhase = "Cleaning in progress..."

	// Build a filtered category with only files from enabled categories
	filteredCache := m.buildFilteredCache()

	ctx := m.beginOperation()
	return m, tea.Batch(runCleanCmd(ctx, m.cfg, filteredCache, m.scanMode, m.progress), tick(m.progress))
}

// buildFilteredCache creates a cache with only files from enabled categories
func (m Model) buildFilteredCache() *config.SessionCache {
	if m.scanResults == nil || m.scanResults.ScanResults == nil {
		return nil
	}

	// Get names of enabled categories
	enabledNames := make(map[string]bool)
	count := 0
	for _, cat := range m.categories {
		if cat.Enabled {
			enabledNames[cat.Name] = true
			count += cat.Files
		}
	}

	// Filter files based on enabled categories
	filteredFiles := make([]config.FileInfo, 0, count)
	for _, file := range m.scanResults.ScanResults.Files {
		if file.CategoryName != "" {
			if enabledNames[file.CategoryName] {
				filteredFiles = append(filteredFiles, file)
			}
			continue
		}

		// Fallback for old caches written before file-level category provenance.
		for _, configCat := range m.cfg.Categories {
			if !enabledNames[configCat.Name] {
				continue
			}
			for _, catPath := range configCat.Paths {
				if paths.MatchesPathOrDescendant(catPath, file.Path) {
					filteredFiles = append(filteredFiles, file)
					break
				}
			}
		}
	}

	// Calculate total size
	var totalSize uint64
	for _, file := range filteredFiles {
		totalSize += file.Size
	}

	return &config.SessionCache{
		ScanResults: &config.Category{
			Name:      "Selected Categories",
			Files:     filteredFiles,
			FileCount: len(filteredFiles),
			Size:      totalSize,
		},
		TotalSize:  totalSize,
		TotalFiles: len(filteredFiles),
		ScannedAt:  m.scanResults.ScannedAt,
	}
}

func uiCategoryPathExists(category config.Category) bool {
	for _, pathPattern := range category.Paths {
		if _, err := os.Stat(pathPattern); err == nil {
			return true
		}
		matches, err := filepath.Glob(pathPattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			if _, err := os.Stat(match); err == nil {
				return true
			}
		}
	}
	return false
}

// runCleanCmd executes cleaning using the cleaner package
func runCleanCmd(ctx context.Context, cfg *config.Config, cache *config.SessionCache, mode string, updates tickMsg) tea.Cmd {
	return func() tea.Msg {
		release, err := oplock.TryAcquire()
		if err != nil {
			return cleanCompleteMsg{Success: false, Error: "Moonbit is busy: " + err.Error() + ". Try again in a moment."}
		}
		defer release()
		if ctx.Err() != nil {
			return cleanCompleteMsg{Error: "Cleanup cancelled before any changes"}
		}
		if cache == nil || cache.ScanResults == nil {
			return cleanCompleteMsg{
				Success: false,
				Error:   "No scan results available",
			}
		}

		current, err := config.LoadReadOnly("")
		if err != nil {
			return cleanCompleteMsg{Error: err.Error()}
		}
		if !reflect.DeepEqual(current, cfg) {
			return cleanCompleteMsg{Error: "Configuration changed. Restart MoonBit and review a new scan."}
		}
		manager, err := session.NewManager()
		if err != nil {
			return cleanCompleteMsg{Error: err.Error()}
		}
		saved, err := manager.Load()
		if err != nil || !saved.ScannedAt.Equal(cache.ScannedAt) {
			return cleanCompleteMsg{Error: "The reviewed scan was replaced or removed. Review a new scan."}
		}
		// Same gate as the CLI path: the cache is user-writable and this runs as
		// root, so re-derive the delete list from config before deleting anything.
		verified, report, err := validation.RevalidateCacheContext(ctx,
			cache, config.CleanupCategories(current, mode, false), validation.CacheOptions{IgnorePatterns: current.Scan.IgnorePatterns})
		if err != nil && ctx.Err() == nil {
			return cleanCompleteMsg{Error: err.Error()}
		}
		if ctx.Err() != nil {
			return cleanCompleteMsg{Error: "Cleanup cancelled before any changes"}
		}
		skipped := report.TotalDropped()
		if verified.TotalFiles == 0 && skipped == 0 {
			return cleanCompleteMsg{Error: "No files selected"}
		}

		c := cleaner.NewCleaner(cfg)
		c.ScannedAt = verified.ScannedAt
		c.Skipped = skipped
		defer func() { _ = c.Close() }() // Ensure audit logger is closed and flushed

		progressCh := make(chan cleaner.CleanMsg, 10)
		// Errors are delivered over progressCh; the return value is redundant here.
		go func() { _ = c.CleanCategory(ctx, verified.ScanResults, false, progressCh) }()

		var result *cleaner.CleanComplete
		for msg := range progressCh {
			if p := msg.Progress; p != nil {
				updates.publish(scanProgressMsg{Phase: "Cleaning", FilesScanned: p.FilesProcessed, Total: p.TotalFiles, BytesScanned: p.BytesFreed})
			}
			if msg.Complete != nil {
				result, err = msg.Complete, msg.Error
			}
		}
		if result == nil {
			return cleanCompleteMsg{Error: "Cleanup stopped without a result"}
		}
		done := cleanCompleteMsg{FilesDeleted: result.FilesDeleted, FilesTruncated: result.FilesTruncated, BytesFreed: result.BytesFreed, FailedActions: len(result.Errors)}
		if ctx.Err() != nil {
			done.Cancelled = true
			done.Warning = fmt.Sprintf("Cleanup cancelled. %d skipped, %d failed. The scan cache is retained for review.", result.Skipped, done.FailedActions)
			return done
		}
		if err != nil && done.FailedActions == 0 {
			return cleanCompleteMsg{Error: err.Error()}
		}
		done.Success = true
		var warnings []string
		if done.FailedActions > 0 {
			actionLabel := "actions"
			if done.FailedActions == 1 {
				actionLabel = "action"
			}
			warnings = append(warnings, fmt.Sprintf("%d cleanup %s failed", done.FailedActions, actionLabel))
		} else if err := manager.Clear(); err != nil {
			warnings = append(warnings, "Failed to clear scan cache: "+err.Error())
		}
		if skipped > 0 {
			warnings = append(warnings, formatSkippedCacheWarning(skipped))
		}
		done.Warning = strings.Join(warnings, ". ")
		return done
	}
}

func formatSkippedCacheWarning(skipped int) string {
	fileLabel := "files"
	if skipped == 1 {
		fileLabel = "file"
	}
	return fmt.Sprintf("%d cached %s skipped (no longer verify against config)", skipped, fileLabel)
}

// handleCleanComplete processes cleaning completion
func (m Model) handleCleanComplete(msg cleanCompleteMsg) (tea.Model, tea.Cmd) {
	m.cleanActive = false

	if msg.Success || msg.Cancelled {
		m.mode = ModeComplete
		m.cleanError = ""
		m.cleanWarning = msg.Warning
		m.cleanActionFailures = msg.FailedActions
		m.cleanFilesDeleted = msg.FilesDeleted
		m.cleanFilesTruncated = msg.FilesTruncated
		m.cleanBytesFreed = msg.BytesFreed
		if msg.Warning != "" {
			m.currentPhase = fmt.Sprintf("Partial cleanup: deleted %d files and truncated %d files (%s): %s",
				msg.FilesDeleted, msg.FilesTruncated, utils.HumanizeBytes(msg.BytesFreed), msg.Warning)
		} else {
			m.currentPhase = fmt.Sprintf("Deleted %d files and truncated %d files (%s logical)",
				msg.FilesDeleted, msg.FilesTruncated, utils.HumanizeBytes(msg.BytesFreed))
		}
	} else {
		m.currentPhase = "Cleaning failed: " + msg.Error
		m.cleanError = msg.Error
		m.cleanWarning = ""
		m.cleanActionFailures = 0
		m.mode = ModeResults // Return to results view on error
	}
	return m, nil
}

// loadSessionCache loads scan results from CLI cache
func (m Model) loadSessionCache() (*config.SessionCache, error) {
	sessionMgr, err := session.NewManager()
	if err != nil {
		return nil, fmt.Errorf("failed to create session manager: %w", err)
	}

	return sessionMgr.Load()
}

// borderedPanel wraps content in a bordered panel (sysc-greet style)
func borderedPanel(content string, borderColor lipgloss.Color, width int) string {
	border := lipgloss.RoundedBorder()
	style := lipgloss.NewStyle().
		Border(border).
		BorderForeground(borderColor).
		Padding(1, 2).
		Width(width - 4).
		Align(lipgloss.Left)

	return style.Render(content)
}

// View renders the UI (sysc-greet inspired layout)
func (m Model) View() string {
	if m.configError != nil {
		return fmt.Sprintf("Cannot load configuration: %v\nPress any key to exit.", m.configError)
	}
	if m.width == 0 || m.height == 0 {
		return "Loading..."
	}

	// Ensure minimum dimensions for proper rendering
	// ASCII art is 54 chars wide, need at least 60 for borders
	minWidth := 60
	minHeight := 20
	if m.width < minWidth || m.height < minHeight {
		msg := lipgloss.NewStyle().
			Foreground(Warning).
			Bold(true).
			Width(m.width).
			Height(m.height).
			Align(lipgloss.Center, lipgloss.Center).
			Render(fmt.Sprintf("Terminal too small!\nMinimum: %dx%d\nCurrent: %dx%d",
				minWidth, minHeight, m.width, m.height))
		return msg
	}

	var content strings.Builder

	// ASCII Header - sysc-greet pattern: style entire block first, then center
	// Per-line Render() causes JoinVertical/centering to miscalculate widths
	headerStyle := lipgloss.NewStyle().
		Foreground(Primary).
		Bold(true)

	// Clean up ASCII - trim whitespace and remove empty lines
	cleanASCII := strings.TrimSpace(asciiHeader)

	// Apply styling to entire ASCII block at once
	styledASCII := headerStyle.Render(cleanASCII)

	// Center the styled block
	centeredASCII := lipgloss.NewStyle().
		Width(m.width).
		Align(lipgloss.Center).
		Render(styledASCII)
	content.WriteString(centeredASCII)
	content.WriteString("\n")

	// Subtitle - style first, then center
	subtitleText := "System Cleaner for Linux"
	styledSubtitle := lipgloss.NewStyle().
		Foreground(FgMuted).
		Italic(true).
		Render(subtitleText)
	centeredSubtitle := lipgloss.NewStyle().
		Width(m.width).
		Align(lipgloss.Center).
		Render(styledSubtitle)
	content.WriteString(centeredSubtitle)
	content.WriteString("\n\n")

	// Main content area with borders
	var mainContent string
	var borderColor lipgloss.Color

	switch m.mode {
	case ModeWelcome:
		mainContent = m.renderWelcome()
		borderColor = Primary
	case ModeScanProgress:
		mainContent = m.renderScanProgress()
		borderColor = Primary
	case ModeResults:
		mainContent = m.renderResults()
		borderColor = Accent
	case ModeSelect:
		mainContent = m.renderSelect()
		borderColor = Secondary
	case ModeConfirm:
		mainContent = m.renderConfirm()
		borderColor = Danger // Red border for dangerous action confirmation
	case ModeClean:
		mainContent = m.renderClean()
		borderColor = Danger
	case ModeComplete:
		mainContent = m.renderComplete()
		borderColor = Accent
	case ModeSchedule:
		mainContent = m.renderSchedule()
		borderColor = Secondary
	case ModeDocker:
		mainContent = m.renderDockerMenu()
		borderColor = Secondary
	case ModeDockerConfirm:
		mainContent = m.renderDockerConfirm()
		borderColor = Danger
	}

	// Bordered panel (not centered yet)
	panel := borderedPanel(mainContent, borderColor, m.width)
	content.WriteString(panel)

	// Footer
	content.WriteString("\n\n")
	footer := lipgloss.NewStyle().
		Foreground(FgMuted).
		Italic(true).
		Render(m.getFooterText())
	content.WriteString(footer)

	// Center everything at the end with a single wrapper
	bgStyle := lipgloss.NewStyle().
		Width(m.width).
		Height(m.height).
		Align(lipgloss.Center, lipgloss.Top)

	screen := bgStyle.Render(content.String())
	if m.mode == ModeSelect && m.filePreviewOpen {
		return overlayCenter(screen, m.renderFilePreview(), m.width)
	}
	return screen
}

// renderWelcome renders the welcome screen (sysc-greet style)
func (m Model) renderWelcome() string {
	var content strings.Builder

	// System status with status marker
	if m.scanResults != nil {
		statusMarker := lipgloss.NewStyle().
			Foreground(Accent).
			Render("[OK]")

		lastScan := fmt.Sprintf("%s Last scan: %d files (%s)",
			statusMarker,
			m.scanResults.TotalFiles,
			utils.HumanizeBytes(m.scanResults.TotalSize))

		content.WriteString(lastScan)
		content.WriteString("\n\n")
	} else {
		infoMarker := lipgloss.NewStyle().
			Foreground(FgMuted).
			Render("[INFO]")

		content.WriteString(fmt.Sprintf("%s No previous scan found", infoMarker))
		content.WriteString("\n\n")
	}

	// Menu - simple "> Option" style like sysc-greet
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgSecondary).
		Bold(true).
		Render("Select an option:"))
	content.WriteString("\n\n")

	for i, option := range m.menuOptions {
		var line string
		if i == m.menuIndex {
			// Selected item - bold and with arrow
			line = lipgloss.NewStyle().
				Foreground(Primary).
				Bold(true).
				Render(fmt.Sprintf("> %s", option))
		} else {
			// Unselected item
			line = lipgloss.NewStyle().
				Foreground(FgPrimary).
				Render(fmt.Sprintf("  %s", option))
		}
		content.WriteString(line)
		content.WriteString("\n")
	}

	return content.String()
}

// renderScanProgress renders the scan progress screen
func (m Model) renderScanProgress() string {
	var content strings.Builder

	// Progress header
	content.WriteString(progressHeaderStyle.Render("SCANNING SYSTEM"))
	content.WriteString("\n\n")

	// Current phase with stats
	phaseText := m.currentPhase
	if m.scanActive {
		elapsed := time.Since(m.scanStarted)
		if m.filesScanned > 0 {
			phaseText = fmt.Sprintf("%s - %d files (%s) - %.1fs",
				m.currentPhase,
				m.filesScanned,
				utils.HumanizeBytes(m.bytesScanned),
				elapsed.Seconds())
		} else {
			phaseText = fmt.Sprintf("%s (%.1fs elapsed)", m.currentPhase, elapsed.Seconds())
		}
	}
	content.WriteString(phaseStyle.Render(phaseText))
	content.WriteString("\n\n")

	// Animated indeterminate progress bar with gradient while scanning
	barWidth := 50

	if m.scanActive {
		// Indeterminate progress - show moving wave with gradient
		elapsed := time.Since(m.scanStarted).Seconds()
		// Calculate position of the "wave" - moves left to right
		wavePos := int(elapsed*10) % barWidth

		var bar strings.Builder
		for i := 0; i < barWidth; i++ {
			// Create a 5-character wide "wave" of filled blocks
			dist := i - wavePos
			if dist < 0 {
				dist = -dist
			}
			if dist < 3 {
				// Calculate gradient position (0.0 to 1.0) across the bar
				gradientPos := float64(i) / float64(barWidth)
				// Interpolate between Primary (Great Old One Green) and Secondary (Watery Tomb Blue)
				color := interpolateColor(Primary, Secondary, gradientPos)
				coloredChar := lipgloss.NewStyle().
					Foreground(color).
					Render("█")
				bar.WriteString(coloredChar)
			} else {
				// Subtle empty bar color
				bar.WriteString(lipgloss.NewStyle().
					Foreground(lipgloss.Color("#323449")).
					Render("░"))
			}
		}

		content.WriteString(lipgloss.NewStyle().
			Align(lipgloss.Center).
			Render(bar.String()))
		content.WriteString("\n")
		content.WriteString(lipgloss.NewStyle().
			Foreground(Secondary).
			Bold(true).
			Align(lipgloss.Center).
			Render("Scanning..."))
	} else {
		// Static completed bar with gradient
		var bar strings.Builder
		for i := 0; i < barWidth; i++ {
			gradientPos := float64(i) / float64(barWidth)
			color := interpolateColor(Primary, Secondary, gradientPos)
			coloredChar := lipgloss.NewStyle().
				Foreground(color).
				Render("█")
			bar.WriteString(coloredChar)
		}

		content.WriteString(lipgloss.NewStyle().
			Align(lipgloss.Center).
			Render(bar.String()))
		content.WriteString("\n")
		content.WriteString(lipgloss.NewStyle().
			Foreground(Secondary).
			Bold(true).
			Align(lipgloss.Center).
			Render("Complete"))
	}
	content.WriteString("\n\n")

	// Show current file being scanned
	if m.scanActive && m.currentFile != "" {
		currentFile := m.currentFile
		if len(currentFile) > 60 {
			currentFile = "..." + currentFile[len(currentFile)-57:]
		}
		content.WriteString(statusStyle.Render(fmt.Sprintf("Current: %s", currentFile)))
		content.WriteString("\n")
	}

	return content.String()
}

// renderResults renders the results summary screen
func (m Model) renderResults() string {
	var header strings.Builder

	// Results header
	header.WriteString(resultsHeaderStyle.Render("SCAN RESULTS"))
	header.WriteString("\n\n")

	// Show error if present
	if m.scanError != "" {
		return header.String() +
			errorStyle.Render("⚠️  Error: "+m.scanError) + "\n\n" +
			nextActionStyle.Render("Press Esc to return to main menu")
	}

	// Show cleaning error if present
	if m.cleanError != "" {
		return header.String() +
			errorStyle.Render("⚠️  Cleaning failed: "+m.cleanError) + "\n\n" +
			nextActionStyle.Render("Press Esc to return to main menu")
	}

	if m.scanResults != nil && len(m.categories) > 0 {
		m.resultsViewport.SetContent(m.resultsContent())
		m.resultsViewport.SetYOffset(m.resultsViewport.YOffset)
		footer := nextActionStyle.Render("Press Enter to select categories for cleaning")
		return header.String() + m.resultsViewport.View() + "\n\n" + footer
	}

	return header.String() +
		errorStyle.Render("No scan results available") + "\n\n" +
		nextActionStyle.Render("Press Esc to return to main menu and run a scan")
}

func (m Model) resultsContent() string {
	if m.scanResults == nil {
		return ""
	}
	var viewportContent strings.Builder
	// Summary stats
	summary := fmt.Sprintf("Found %d cleanable files (%s)",
		m.scanResults.TotalFiles, utils.HumanizeBytes(m.scanResults.TotalSize))
	viewportContent.WriteString(summaryStyle.Render(summary))
	viewportContent.WriteString("\n\n")

	// Category breakdown
	viewportContent.WriteString(categoryHeaderStyle.Render("CATEGORIES"))
	viewportContent.WriteString("\n")

	for _, cat := range m.categories {
		line := fmt.Sprintf("📁 %s: %s (%d files)", cat.Name, cat.Size, cat.Files)
		if cat.Enabled {
			viewportContent.WriteString(categoryEnabledStyle.Render("  ✓ " + line))
		} else {
			viewportContent.WriteString(categoryDisabledStyle.Render("  ○ " + line))
		}
		viewportContent.WriteString("\n")
	}

	return strings.TrimSuffix(viewportContent.String(), "\n")
}

// renderSelect renders the category selection screen (sysc-greet style)
func (m Model) renderSelect() string {
	var header strings.Builder
	var viewportContent strings.Builder

	// Selection header with clean styling
	header.WriteString(lipgloss.NewStyle().
		Foreground(Secondary).
		Bold(true).
		Render("SELECT CATEGORIES TO CLEAN"))
	header.WriteString("\n\n")

	// Simple scan summary at the top
	var scanSummary string
	if m.scanResults != nil && m.scanResults.TotalFiles > 0 {
		scanSummary = lipgloss.NewStyle().
			Foreground(Accent).
			Render(fmt.Sprintf("Scan found: %d categories with %d files (%s total)",
				len(m.categories), m.scanResults.TotalFiles, utils.HumanizeBytes(m.scanResults.TotalSize)))
		scanSummary += "\n\n"
	}
	if m.scanWarning != "" {
		warning := lipgloss.NewStyle().Foreground(Warning).Render(m.scanWarning)
		m.categoryViewport.Height = max(1, m.categoryViewport.Height-lipgloss.Height(ansi.Wrap(warning, max(1, m.width-10), ""))-1)
		scanSummary += warning + "\n\n"
	}

	// Build viewport content with categories using clean checkboxes
	for i, cat := range m.categories {
		var line string
		checkbox := "[ ]"
		if cat.Enabled {
			checkbox = "[X]"
		}

		// Format the line
		catInfo := fmt.Sprintf("%s %s - %s (%d files)", checkbox, cat.Name, cat.Size, cat.Files)

		if i == m.menuIndex {
			// Selected item - bold with arrow
			line = lipgloss.NewStyle().
				Foreground(Primary).
				Bold(true).
				Render(fmt.Sprintf("> %s", catInfo))
		} else if cat.Enabled {
			// Enabled but not selected
			line = lipgloss.NewStyle().
				Foreground(Accent).
				Render(fmt.Sprintf("  %s", catInfo))
		} else {
			// Not selected, not enabled
			line = lipgloss.NewStyle().
				Foreground(FgPrimary).
				Render(fmt.Sprintf("  %s", catInfo))
		}

		viewportContent.WriteString(line)
		viewportContent.WriteString("\n")
	}

	// Action buttons with separator
	viewportContent.WriteString("\n")
	viewportContent.WriteString(lipgloss.NewStyle().
		Foreground(FgMuted).
		Render("──────────────────────────────────"))
	viewportContent.WriteString("\n\n")

	// Select All option
	selectAllIdx := len(m.categories)
	selectAllText := "[Select All / Deselect All]"
	if m.menuIndex == selectAllIdx {
		viewportContent.WriteString(lipgloss.NewStyle().
			Foreground(Primary).
			Bold(true).
			Render(fmt.Sprintf("> %s", selectAllText)))
	} else {
		viewportContent.WriteString(lipgloss.NewStyle().
			Foreground(FgPrimary).
			Render(fmt.Sprintf("  %s", selectAllText)))
	}
	viewportContent.WriteString("\n")

	// Clean Selected button
	cleanIdx := len(m.categories) + 1
	cleanText := "▶ Clean Selected"
	if m.menuIndex == cleanIdx {
		viewportContent.WriteString(lipgloss.NewStyle().
			Foreground(Accent).
			Bold(true).
			Render(fmt.Sprintf("> %s", cleanText)))
	} else {
		viewportContent.WriteString(lipgloss.NewStyle().
			Foreground(FgPrimary).
			Render(fmt.Sprintf("  %s", cleanText)))
	}
	viewportContent.WriteString("\n")

	// Back button
	backIdx := len(m.categories) + 2
	backText := "← Back"
	if m.menuIndex == backIdx {
		viewportContent.WriteString(lipgloss.NewStyle().
			Foreground(Primary).
			Bold(true).
			Render(fmt.Sprintf("> %s", backText)))
	} else {
		viewportContent.WriteString(lipgloss.NewStyle().
			Foreground(FgPrimary).
			Render(fmt.Sprintf("  %s", backText)))
	}

	// Update viewport content and ensure selected item is visible
	m.categoryViewport.SetContent(viewportContent.String())

	row := m.menuIndex
	if row >= len(m.categories) {
		row += 3 // separator and two blank lines
	}
	m.categoryViewport.SetYOffset(max(0, row-m.categoryViewport.Height+1))

	// Selection info
	selectedSize := m.calculateSelectedSize()
	footer := selectionInfoStyle.Render(fmt.Sprintf("Selected: %d/%d categories (%s)", m.selectedCount, len(m.categories), selectedSize))

	// Combine: header + scan summary + category viewport + footer
	return header.String() + scanSummary + m.categoryViewport.View() + "\n\n" + footer
}

func isShiftX(msg tea.KeyMsg) bool {
	s := msg.String()
	return s == "X" || s == "shift+x"
}

// handleFilePreviewKey keeps the popup modal: keys scroll it or close it and
// never reach the category list underneath.
func (m Model) handleFilePreviewKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	page := m.previewBodyHeight()
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc", "q", "X", "shift+x":
		m.filePreviewOpen = false
		m.filePreviewOffset = 0
		return m, nil
	case "up":
		m.filePreviewOffset--
	case "down":
		m.filePreviewOffset++
	case "pgup":
		m.filePreviewOffset -= page
	case "pgdown":
		m.filePreviewOffset += page
	case "home":
		m.filePreviewOffset = 0
	case "end":
		m.filePreviewOffset = m.categories[m.menuIndex].Files
	}
	m.filePreviewOffset = max(0, min(m.filePreviewOffset, m.categories[m.menuIndex].Files-page))
	return m, nil
}

// previewFiles returns one page of scanned files of the highlighted category.
func (m Model) previewFiles() []config.FileInfo {
	if m.menuIndex < 0 || m.menuIndex >= len(m.categories) || m.scanResults == nil || m.scanResults.ScanResults == nil {
		return nil
	}
	cat := m.categories[m.menuIndex]
	page := m.previewBodyHeight()
	skip := min(m.filePreviewOffset, max(0, cat.Files-page))
	if cat.group != nil {
		return cat.group[skip:min(skip+page, len(cat.group))]
	}
	// ponytail: interleaved caches take a linear scan per page. Index their
	// rows if a future scanner starts interleaving categories.
	files := make([]config.FileInfo, 0, page)
	for i := range m.scanResults.ScanResults.Files {
		f := &m.scanResults.ScanResults.Files[i]
		if f.CategoryName != cat.Name {
			continue
		}
		if skip > 0 {
			skip--
			continue
		}
		files = append(files, *f)
		if len(files) == page {
			break
		}
	}
	return files
}

// previewBodyHeight is how many file rows fit; the popup adds 7 rows of
// border, header and scroll hint and must leave the screen edges visible.
func (m Model) previewBodyHeight() int {
	return max(3, min(15, m.height-11))
}

func (m Model) renderFilePreview() string {
	width := min(m.width-8, 90)
	inner := width - 4 // border + padding
	sizeW := 10
	pathW := max(8, inner-sizeW-2)

	cat := m.categories[m.menuIndex]
	files := m.previewFiles()
	page := m.previewBodyHeight()
	start := min(m.filePreviewOffset, max(0, cat.Files-page))
	end := start + len(files)

	var b strings.Builder
	b.WriteString(lipgloss.NewStyle().Foreground(Secondary).Bold(true).Render(strings.ToUpper(cat.Name)))
	b.WriteString("\n")
	b.WriteString(lipgloss.NewStyle().Foreground(Accent).Render(fmt.Sprintf("%d files · %s", cat.Files, cat.Size)))
	b.WriteString("\n\n")
	if len(files) == 0 {
		b.WriteString(lipgloss.NewStyle().Foreground(FgMuted).Render("No files in this category"))
	} else {
		rows := make([]string, 0, end-start)
		for _, f := range files {
			path := f.Path
			if ansi.StringWidth(path) > pathW {
				path = ansi.TruncateLeft(path, ansi.StringWidth(path)-pathW+1, "…")
			}
			pad := strings.Repeat(" ", max(0, pathW-ansi.StringWidth(path)))
			rows = append(rows, fmt.Sprintf("%s%s  %*s", path, pad, sizeW, utils.HumanizeBytes(f.Size)))
		}
		b.WriteString(lipgloss.NewStyle().Foreground(FgPrimary).Render(strings.Join(rows, "\n")))
		b.WriteString("\n\n")
		b.WriteString(lipgloss.NewStyle().Foreground(FgMuted).Italic(true).Render(
			fmt.Sprintf("%d–%d of %d", start+1, end, cat.Files)))
	}

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(Secondary).
		Padding(0, 1).
		Width(width - 2).
		Render(b.String())
}

// overlayCenter draws fg centred over bg; bg stays visible around fg.
func overlayCenter(bg, fg string, width int) string {
	bgLines := strings.Split(bg, "\n")
	fgLines := strings.Split(fg, "\n")
	fgW := lipgloss.Width(fg)
	x := max(0, (width-fgW)/2)
	y := max(0, (len(bgLines)-len(fgLines))/2)
	for i, line := range fgLines {
		row := y + i
		if row >= len(bgLines) {
			break
		}
		left := ansi.Truncate(bgLines[row], x, "")
		left += strings.Repeat(" ", max(0, x-ansi.StringWidth(left)))
		right := ansi.TruncateLeft(bgLines[row], x+fgW, "")
		bgLines[row] = left + "\x1b[0m" + line + "\x1b[0m" + right
	}
	return strings.Join(bgLines, "\n")
}

// calculateSelectedSize calculates total size of selected categories
func (m Model) calculateSelectedSize() string {
	var total uint64
	for _, cat := range m.categories {
		if cat.Enabled {
			total += cat.Bytes
		}
	}
	return utils.HumanizeBytes(total)
}

func (m Model) confirmPageSize() int { return max(1, m.height-20) }

// renderConfirm renders the confirmation screen (Eldritch themed)
func (m Model) renderConfirm() string {
	var content strings.Builder

	// Warning marker and header - using Eldritch Primary color
	warnMarker := lipgloss.NewStyle().
		Foreground(Primary).
		Bold(true).
		Render("[WARN]")

	header := lipgloss.NewStyle().
		Foreground(Primary).
		Bold(true).
		Render("FINAL CONFIRMATION REQUIRED")

	content.WriteString(fmt.Sprintf("%s %s", warnMarker, header))
	content.WriteString("\n\n")

	// Warning text with clean formatting
	deleted, truncated := m.selectedCleanActionCounts()
	deletedLabel, truncatedLabel := fileCountLabel(deleted), fileCountLabel(truncated)
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgPrimary).
		Render(fmt.Sprintf("This will delete %d %s and truncate %d %s:", deleted, deletedLabel, truncated, truncatedLabel)))
	content.WriteString("\n\n")

	page := m.confirmPageSize()
	shown := 0
	for _, cat := range m.categories {
		if !cat.Enabled {
			continue
		}
		if shown >= m.confirmOffset+page {
			break
		}
		if shown >= m.confirmOffset {
			line := fmt.Sprintf("  • %s (%s)", cat.Name, cat.Size)
			content.WriteString(lipgloss.NewStyle().Foreground(FgSecondary).Render(ansi.Truncate(line, max(1, m.width-10), "…")) + "\n")
		}
		shown++
	}
	if m.selectedCount > page {
		fmt.Fprintf(&content, "%d–%d of %d categories · PgUp/PgDn to review\n", m.confirmOffset+1, shown, m.selectedCount)
	}
	content.WriteString(lipgloss.NewStyle().Foreground(Danger).Bold(true).Render("⚠ This action CANNOT be undone!"))
	content.WriteString("\n\n")

	// Confirm & Clean button (first option, index 0)
	if m.menuIndex == 0 {
		content.WriteString(lipgloss.NewStyle().
			Foreground(Danger).
			Bold(true).
			Render("> Confirm & Clean"))
	} else {
		content.WriteString(lipgloss.NewStyle().
			Foreground(FgPrimary).
			Render("  Confirm & Clean"))
	}
	content.WriteString("\n")

	// Cancel button (second option, index 1)
	if m.menuIndex == 1 {
		content.WriteString(lipgloss.NewStyle().
			Foreground(Primary).
			Bold(true).
			Render("> Cancel"))
	} else {
		content.WriteString(lipgloss.NewStyle().
			Foreground(FgPrimary).
			Render("  Cancel"))
	}

	return content.String()
}

func fileCountLabel(count int) string {
	if count == 1 {
		return "file"
	}
	return "files"
}

func (m Model) selectedCleanActionCounts() (deleted, truncated int) {
	for _, cat := range m.categories {
		if !cat.Enabled {
			continue
		}
		if cat.Action == config.ActionTruncate {
			truncated += cat.Files
		} else {
			deleted += cat.Files
		}
	}
	return deleted, truncated
}

// renderClean renders the cleaning progress screen
func (m Model) renderClean() string {
	var content strings.Builder

	// Cleaning header
	content.WriteString(cleaningHeaderStyle.Render("CLEANING IN PROGRESS"))
	content.WriteString("\n\n")

	// Current phase
	phaseText := m.currentPhase
	if m.cleanActive {
		elapsed := time.Since(m.cleanStarted)
		phaseText = fmt.Sprintf("%s (%.1fs elapsed)", m.currentPhase, elapsed.Seconds())
	}
	content.WriteString(phaseStyle.Render(phaseText))
	content.WriteString("\n\n")

	return content.String()
}

// renderComplete renders the completion screen (sysc-greet style)
func (m Model) renderComplete() string {
	var content strings.Builder

	// Success marker and header
	successMarker := lipgloss.NewStyle().
		Foreground(Accent).
		Bold(true).
		Render("[OK]")

	header := lipgloss.NewStyle().
		Foreground(Accent).
		Bold(true).
		Render("CLEANING COMPLETE!")

	if m.cleanWarning != "" {
		successMarker = lipgloss.NewStyle().Foreground(Warning).Render("[WARN]")
		header = "CLEANUP INCOMPLETE"
	}
	content.WriteString(fmt.Sprintf("%s %s", successMarker, header))
	content.WriteString("\n\n")

	// Stats with clean formatting
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgPrimary).
		Render(fmt.Sprintf("Files Deleted:  %d", m.cleanFilesDeleted)))
	content.WriteString("\n")
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgPrimary).
		Render(fmt.Sprintf("Files Truncated: %d", m.cleanFilesTruncated)))
	content.WriteString("\n")
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgPrimary).
		Render(fmt.Sprintf("Logical size:   %s", utils.HumanizeBytes(m.cleanBytesFreed))))
	content.WriteString("\n\n")

	// Warning if there were errors
	if m.cleanWarning != "" {
		warnMarker := lipgloss.NewStyle().
			Foreground(Warning).
			Render("[WARN]")
		if strings.HasPrefix(m.cleanWarning, "Cleanup cancelled") || strings.HasPrefix(m.cleanWarning, "Failed to clear") {
			content.WriteString(m.cleanWarning)
		} else if m.cleanActionFailures > 0 {
			content.WriteString(fmt.Sprintf("%s Some cleanup actions failed. The scan cache is retained for retry: %s", warnMarker, m.cleanWarning))
		} else {
			content.WriteString(fmt.Sprintf("%s Some cached files no longer verify against the current config and were skipped. Scan again to refresh: %s", warnMarker, m.cleanWarning))
		}
		content.WriteString("\n\n")
	}

	// Next action
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgMuted).
		Italic(true).
		Render("Press any key to return to main menu"))

	return content.String()
}

// getFooterText returns appropriate footer text (sysc-greet style)
func (m Model) getFooterText() string {
	switch m.mode {
	case ModeWelcome:
		return "↑/↓ Navigate  |  Enter Select  |  Q Quit"
	case ModeScanProgress, ModeClean:
		return "Esc / Ctrl+C Cancel"
	case ModeConfirm:
		return "↑/↓ Navigate  |  Enter Select  |  Esc Cancel"
	case ModeResults:
		return "PgUp/PgDn Scroll  |  Enter Continue  |  Esc Back  |  Q Quit"
	case ModeSelect:
		if m.filePreviewOpen {
			return "↑/↓ PgUp/PgDn Scroll files  |  Esc/Shift+X Close"
		}
		return "↑/↓ Navigate  |  Space Toggle  |  Shift+X Files  |  Enter Select  |  Esc Back"
	case ModeComplete:
		return "Press any key to continue"
	case ModeSchedule:
		return "↑/↓ Navigate  |  Enter Select  |  Esc Back  |  Q Quit"
	case ModeDocker:
		return "↑/↓ Navigate  |  Enter Select  |  Esc Back  |  Q Quit"
	case ModeDockerConfirm:
		return "↑/↓ Navigate  |  Enter Select  |  Esc Cancel"
	default:
		return "↑/↓ Navigate  |  Enter Select  |  Esc Back  |  Q Quit"
	}
}

// interpolateColor interpolates between two lipgloss colors
func interpolateColor(color1, color2 lipgloss.Color, factor float64) lipgloss.Color {
	// Parse hex colors
	c1 := string(color1)
	c2 := string(color2)

	// Extract RGB values from hex
	r1, g1, b1 := parseHexColor(c1)
	r2, g2, b2 := parseHexColor(c2)

	// Interpolate each component
	r := uint8(float64(r1)*(1-factor) + float64(r2)*factor)
	g := uint8(float64(g1)*(1-factor) + float64(g2)*factor)
	b := uint8(float64(b1)*(1-factor) + float64(b2)*factor)

	return lipgloss.Color(fmt.Sprintf("#%02x%02x%02x", r, g, b))
}

// parseHexColor parses a hex color string to RGB values
func parseHexColor(hex string) (uint8, uint8, uint8) {
	hex = strings.TrimPrefix(hex, "#")
	if len(hex) != 6 {
		// Default to white if invalid
		return 255, 255, 255
	}

	r, _ := strconv.ParseUint(hex[0:2], 16, 8)
	g, _ := strconv.ParseUint(hex[2:4], 16, 8)
	b, _ := strconv.ParseUint(hex[4:6], 16, 8)

	return uint8(r), uint8(g), uint8(b)
}

// Message types for async operations
type scanProgressMsg struct {
	Total        int
	Phase        string
	FilesScanned int
	BytesScanned uint64
	CurrentPath  string
}

type scanCompleteMsg struct {
	Cache      *config.SessionCache
	Success    bool
	Error      string
	Warning    string
	Output     string
	Categories []config.Category
	TotalSize  uint64
	TotalFiles int
}

func formatScanFailures(failures []string) string {
	if len(failures) == 0 {
		return ""
	}
	return strings.Join(failures, "; ")
}

func partialScanWarning(failures []string) string {
	if len(failures) == 0 {
		return ""
	}
	return "Partial scan; some categories could not be scanned: " + formatScanFailures(failures)
}

type cleanCompleteMsg struct {
	Cancelled      bool
	Success        bool
	Error          string
	Warning        string
	Output         string
	FilesDeleted   int
	FilesTruncated int
	BytesFreed     uint64
	FailedActions  int
}

// Style definitions based on sysc-greet patterns
var (
	headerStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(Secondary).
			Padding(1)

	statusStyle = lipgloss.NewStyle().
			Foreground(Accent).
			Padding(0, 1)

	menuItemStyle = lipgloss.NewStyle().
			Foreground(FgPrimary)

	menuItemSelectedStyle = menuItemStyle.
				Bold(true).
				Foreground(Primary)

	progressHeaderStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(Primary).
				Align(lipgloss.Center)

	resultsHeaderStyle = progressHeaderStyle.
				Foreground(Accent)

	selectionHeaderStyle = progressHeaderStyle.
				Foreground(Secondary)

	warningHeaderStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(Warning).
				Align(lipgloss.Center)

	cleaningHeaderStyle = progressHeaderStyle.
				Foreground(Danger)

	successHeaderStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(Accent).
				Align(lipgloss.Center)

	phaseStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(FgPrimary).
			Align(lipgloss.Center).
			Padding(1)

	summaryStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(Primary).
			Align(lipgloss.Center)

	progressBarStyle = lipgloss.NewStyle().
				Foreground(Primary).
				Align(lipgloss.Center)

	progressStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(Secondary).
			Align(lipgloss.Center)

	categoryHeaderStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(Secondary)

	categoryEnabledStyle = lipgloss.NewStyle().
				Foreground(Accent)

	categoryDisabledStyle = lipgloss.NewStyle().
				Foreground(FgMuted)

	categoryItemStyle = lipgloss.NewStyle().
				Foreground(FgPrimary)

	categoryItemSelectedStyle = categoryItemStyle.
					Bold(true).
					Foreground(Primary)

	categoryItemEnabledStyle = categoryItemStyle.
					Foreground(Accent).
					Bold(true)

	actionItemStyle         = menuItemStyle
	actionItemSelectedStyle = menuItemSelectedStyle

	selectionInfoStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(Accent).
				Align(lipgloss.Center)

	warningStyle = lipgloss.NewStyle().
			Foreground(Warning).
			Padding(1, 2)

	successStyle = lipgloss.NewStyle().
			Foreground(Accent).
			Padding(1, 2)

	nextActionStyle = lipgloss.NewStyle().
			Foreground(FgMuted).
			Align(lipgloss.Center)

	errorStyle = lipgloss.NewStyle().
			Foreground(Danger).
			Padding(1, 2)

	buttonStyle = lipgloss.NewStyle().
			Foreground(FgPrimary).
			Background(BgSubtle).
			Padding(0, 2)

	buttonSelectedStyle = buttonStyle.
				Background(Primary).
				Foreground(lipgloss.Color("0"))

	buttonDangerStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("0")).
				Background(Danger).
				Padding(0, 2).
				Bold(true)

	buttonDangerSelectedStyle = buttonDangerStyle.
					Background(lipgloss.Color("#ff0000")). // Brighter red when selected
					Bold(true)

	footerStyle = lipgloss.NewStyle().
			Foreground(FgMuted).
			Align(lipgloss.Center)
)

// showSchedule enters schedule mode
func (m Model) showSchedule() (tea.Model, tea.Cmd) {
	m.mode = ModeSchedule
	m.menuIndex = 0
	m.currentPhase = "" // Clear any previous status messages
	m.scheduleStatus = nil
	return m, runScheduleStatus()
}

// renderSchedule renders the schedule management screen
func (m Model) renderSchedule() string {
	var content strings.Builder

	content.WriteString(lipgloss.NewStyle().
		Foreground(FgSecondary).
		Bold(true).
		Render("Schedule Automated Cleaning"))
	content.WriteString("\n\n")

	scanEnabled, scanStatus := false, "Checking..."
	cleanEnabled, cleanStatus := false, "Checking..."
	daemonEnabled, daemonStatus := false, "Checking..."
	if m.scheduleStatus != nil {
		scanEnabled, scanStatus = m.scheduleStatus.scanEnabled, m.scheduleStatus.scanStatus
		cleanEnabled, cleanStatus = m.scheduleStatus.cleanEnabled, m.scheduleStatus.cleanStatus
		daemonEnabled, daemonStatus = m.scheduleStatus.daemonEnabled, m.scheduleStatus.daemonStatus
	}

	// Display current status
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgSecondary).
		Render("Current Status:"))
	content.WriteString("\n\n")

	// Daemon status
	daemonStatusColor := FgMuted
	if daemonEnabled {
		daemonStatusColor = Accent
	}
	content.WriteString(fmt.Sprintf("  %s  Daemon Service: %s\n",
		m.scheduleStatusIcon(daemonEnabled),
		lipgloss.NewStyle().Foreground(daemonStatusColor).Render(daemonStatus)))

	// Scan timer status
	scanStatusColor := FgMuted
	if scanEnabled {
		scanStatusColor = Accent
	}
	content.WriteString(fmt.Sprintf("  %s  Scan Timer: %s\n",
		m.scheduleStatusIcon(scanEnabled),
		lipgloss.NewStyle().Foreground(scanStatusColor).Render(scanStatus)))

	// Clean timer status
	cleanStatusColor := FgMuted
	if cleanEnabled {
		cleanStatusColor = Accent
	}
	content.WriteString(fmt.Sprintf("  %s  Clean Timer: %s\n",
		m.scheduleStatusIcon(cleanEnabled),
		lipgloss.NewStyle().Foreground(cleanStatusColor).Render(cleanStatus)))

	content.WriteString("\n")

	// Mode info
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgMuted).
		Render("• Daemon Mode: Continuous long-running service"))
	content.WriteString("\n")
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgMuted).
		Render("• Scan Timer: Runs daily at 2 AM"))
	content.WriteString("\n")
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgMuted).
		Render("• Clean Timer: Runs weekly on Sunday at 3 AM"))
	content.WriteString("\n\n")

	// Warning if both daemon and timers are active
	if daemonEnabled && (scanEnabled || cleanEnabled) {
		content.WriteString(lipgloss.NewStyle().
			Foreground(Danger).
			Bold(true).
			Render("⚠ Warning: Daemon and timers cannot run simultaneously!"))
		content.WriteString("\n\n")
	}

	// Menu options
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgSecondary).
		Bold(true).
		Render("Select an option:"))
	content.WriteString("\n\n")

	options := []string{
		"Enable Daemon Mode",
		"Disable Daemon Mode",
		"Enable Scan & Clean Timers",
		"Disable Scan & Clean Timers",
		"← Back",
	}

	for i, option := range options {
		var line string
		if i == m.menuIndex {
			line = lipgloss.NewStyle().
				Foreground(Primary).
				Bold(true).
				Render(fmt.Sprintf("> %s", option))
		} else {
			line = lipgloss.NewStyle().
				Foreground(FgPrimary).
				Render(fmt.Sprintf("  %s", option))
		}
		content.WriteString(line)
		content.WriteString("\n")
	}

	// Display status message if available
	if m.currentPhase != "" {
		content.WriteString("\n")
		msgColor := Accent
		if strings.Contains(m.currentPhase, "Failed") {
			msgColor = Danger
		}
		content.WriteString(lipgloss.NewStyle().
			Foreground(msgColor).
			Render(m.currentPhase))
	}

	return content.String()
}

func (m Model) scheduleStatusIcon(enabled bool) string {
	if m.scheduleStatus == nil {
		return "…"
	}
	return getStatusIcon(enabled)
}

func runScheduleStatus() tea.Cmd {
	return func() tea.Msg {
		scanEnabled, scanStatus := checkTimerStatus("moonbit-scan.timer")
		cleanEnabled, cleanStatus := checkTimerStatus("moonbit-clean.timer")
		daemonEnabled, daemonStatus := checkDaemonStatus()
		return scheduleStatusMsg{
			scanEnabled: scanEnabled, scanStatus: scanStatus,
			cleanEnabled: cleanEnabled, cleanStatus: cleanStatus,
			daemonEnabled: daemonEnabled, daemonStatus: daemonStatus,
		}
	}
}

type scheduleStatusMsg struct {
	scanEnabled   bool
	scanStatus    string
	cleanEnabled  bool
	cleanStatus   string
	daemonEnabled bool
	daemonStatus  string
}

// checkTimerStatus checks if a systemd timer is enabled and active
func checkTimerStatus(timerName string) (bool, string) {
	cmd := exec.Command("systemctl", "is-enabled", timerName)
	output, err := cmd.CombinedOutput()
	enabled := err == nil && strings.TrimSpace(string(output)) == "enabled"

	cmd = exec.Command("systemctl", "is-active", timerName)
	output, err = cmd.CombinedOutput()
	active := err == nil && strings.TrimSpace(string(output)) == "active"

	if enabled && active {
		return true, "Enabled & Active"
	} else if enabled {
		return true, "Enabled (Inactive)"
	}
	return false, "Disabled"
}

// checkDaemonStatus checks if moonbit-daemon.service is enabled and active
func checkDaemonStatus() (bool, string) {
	cmd := exec.Command("systemctl", "is-enabled", "moonbit-daemon.service")
	output, err := cmd.CombinedOutput()
	enabled := err == nil && strings.TrimSpace(string(output)) == "enabled"

	cmd = exec.Command("systemctl", "is-active", "moonbit-daemon.service")
	output, err = cmd.CombinedOutput()
	active := err == nil && strings.TrimSpace(string(output)) == "active"

	if enabled && active {
		return true, "Enabled & Active"
	} else if enabled {
		return true, "Enabled (Inactive)"
	}
	return false, "Disabled"
}

// getStatusIcon returns an icon for timer status
func getStatusIcon(enabled bool) string {
	if enabled {
		return "✓"
	}
	return "✗"
}

// executeDaemonCommand executes a systemctl command for the daemon service
func (m Model) executeDaemonCommand(action string) (tea.Model, tea.Cmd) {
	return m, runDaemonCommand(action)
}

// runDaemonCommand executes systemctl command for moonbit-daemon.service asynchronously
func runDaemonCommand(action string) tea.Cmd {
	return func() tea.Msg {
		auditLog, _ := audit.NewLogger()
		if auditLog != nil {
			defer auditLog.Close()
		}

		serviceName := "moonbit-daemon.service"
		if action != "enable" && action != "disable" {
			return timerCommandMsg{success: false, message: "Invalid command"}
		}

		err := units.Apply(action, serviceName)
		if auditLog != nil {
			result := "success"
			if err != nil {
				result = "failed"
			}
			auditLog.LogSystemdOperation(action, serviceName, result, err)
		}

		if err != nil {
			return timerCommandMsg{
				success: false,
				message: fmt.Sprintf("Failed to %s %s: %v", action, serviceName, err),
			}
		}
		return timerCommandMsg{
			success: true,
			message: fmt.Sprintf("Successfully %sd %s", action, serviceName),
		}
	}
}

// timerCommandMsg contains the result of a timer command
type timerCommandMsg struct {
	success bool
	message string
}

// executeTimerCommands executes commands for both timers
func (m Model) executeTimerCommands(action string) (tea.Model, tea.Cmd) {
	return m, runTimerCommands(action)
}

// runTimerCommands executes systemctl commands for both timers
func runTimerCommands(action string) tea.Cmd {
	return func() tea.Msg {
		auditLog, _ := audit.NewLogger()
		if auditLog != nil {
			defer auditLog.Close()
		}

		if action != "enable" && action != "disable" {
			return timerCommandMsg{success: false, message: "Invalid command"}
		}

		timers := strings.Join(units.Timers, ", ")

		err := units.Apply(action, units.Timers...)
		if auditLog != nil {
			result := "success"
			if err != nil {
				result = "failed"
			}
			auditLog.LogSystemdOperation(action, timers, result, err)
		}

		if err != nil {
			return timerCommandMsg{
				success: false,
				message: fmt.Sprintf("Failed to %s timers: %v", action, err),
			}
		}
		return timerCommandMsg{
			success: true,
			message: fmt.Sprintf("Successfully %sd both timers", action),
		}
	}
}

// showDockerMenu shows the Docker cleanup menu
func (m Model) showDockerMenu() (tea.Model, tea.Cmd) {
	m.mode = ModeDocker
	m.menuIndex = 0
	m.dockerOperation = ""
	m.currentPhase = "" // Clear any previous status messages
	return m, nil
}

func (m Model) showDockerConfirm(operation string) (tea.Model, tea.Cmd) {
	m.mode = ModeDockerConfirm
	m.menuIndex = 0
	m.dockerOperation = operation
	return m, nil
}

// renderDockerMenu renders the Docker cleanup screen
func (m Model) renderDockerMenu() string {
	var content strings.Builder

	content.WriteString(lipgloss.NewStyle().
		Foreground(FgSecondary).
		Bold(true).
		Render("🐳 Docker Cleanup"))
	content.WriteString("\n\n")

	content.WriteString(lipgloss.NewStyle().
		Foreground(FgMuted).
		Render("Clean unused Docker resources using Docker CLI"))
	content.WriteString("\n\n")

	// Menu options
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgSecondary).
		Bold(true).
		Render("Select an option:"))
	content.WriteString("\n\n")

	options := []string{
		"Clean Unused Images",
		"Clean All Unused Resources",
		"← Back",
	}

	for i, option := range options {
		var line string
		if i == m.menuIndex {
			line = lipgloss.NewStyle().
				Foreground(Primary).
				Bold(true).
				Render(fmt.Sprintf("> %s", option))
		} else {
			line = lipgloss.NewStyle().
				Foreground(FgPrimary).
				Render(fmt.Sprintf("  %s", option))
		}
		content.WriteString(line)
		content.WriteString("\n")
	}

	// Display status message if available
	if m.currentPhase != "" {
		content.WriteString("\n")
		msgColor := Accent
		if strings.Contains(m.currentPhase, "Failed") || strings.Contains(m.currentPhase, "❌") {
			msgColor = Danger
		} else if strings.Contains(m.currentPhase, "✅") {
			msgColor = Accent
		}
		content.WriteString(lipgloss.NewStyle().
			Foreground(msgColor).
			Render(m.currentPhase))
	}

	return content.String()
}

func (m Model) renderDockerConfirm() string {
	var content strings.Builder

	detail := "Invalid Docker cleanup operation."
	if spec, ok := docker.PruneSpecFor(m.dockerOperation); ok {
		detail = "Command: docker " + strings.Join(spec.Args, " ")
	}

	content.WriteString(lipgloss.NewStyle().
		Foreground(Danger).
		Bold(true).
		Render("Confirm Docker Cleanup"))
	content.WriteString("\n\n")
	content.WriteString(lipgloss.NewStyle().
		Foreground(FgPrimary).
		Render(detail))
	content.WriteString("\n\n")

	options := []string{"Confirm Cleanup", "Cancel"}
	for i, option := range options {
		var line string
		if i == m.menuIndex {
			line = lipgloss.NewStyle().
				Foreground(Danger).
				Bold(true).
				Render(fmt.Sprintf("> %s", option))
		} else {
			line = lipgloss.NewStyle().
				Foreground(FgPrimary).
				Render(fmt.Sprintf("  %s", option))
		}
		content.WriteString(line)
		content.WriteString("\n")
	}

	return content.String()
}

// dockerCompleteMsg contains the result of a Docker cleanup operation
type dockerCompleteMsg struct {
	success bool
	message string
}

// executeDockerCleanup executes Docker cleanup command
func (m Model) executeDockerCleanup(operation string) (tea.Model, tea.Cmd) {
	m.currentPhase = "Running Docker cleanup..."
	m.mode = ModeDocker
	m.menuIndex = 0
	return m, runDockerCleanup(operation)
}

// runDockerCleanup runs Docker cleanup command asynchronously
func runDockerCleanup(operation string) tea.Cmd {
	return func() tea.Msg {
		auditLog, _ := audit.NewLogger()
		if auditLog != nil {
			defer auditLog.Close()
		}

		spec, ok := docker.PruneSpecFor(operation)
		if !ok {
			return dockerCompleteMsg{success: false, message: "❌ Invalid Docker operation"}
		}

		// Check if Docker is available
		checkCmd := exec.Command("docker", "version")
		if err := checkCmd.Run(); err != nil {
			if auditLog != nil {
				auditLog.LogDockerOperation("check", []string{}, "failed", err)
			}
			return dockerCompleteMsg{
				success: false,
				message: "❌ Docker is not installed or not running",
			}
		}

		cmd := exec.Command("docker", spec.Args...)

		// Capture output
		var output strings.Builder
		cmd.Stdout = &output
		cmd.Stderr = &output

		err := cmd.Run()
		result := "success"
		if err != nil {
			result = "failed"
		}

		if auditLog != nil {
			auditLog.LogDockerOperation(spec.AuditOperation, spec.Args, result, err)
		}

		if err != nil {
			return dockerCompleteMsg{
				success: false,
				message: fmt.Sprintf("❌ Failed: %v", err),
			}
		}

		outputStr := output.String()
		if operation == docker.OperationImages {
			return dockerCompleteMsg{
				success: true,
				message: "✅ Docker images cleaned successfully!\n" + outputStr,
			}
		} else {
			return dockerCompleteMsg{
				success: true,
				message: "✅ All unused Docker resources cleaned successfully!\n" + outputStr,
			}
		}
	}
}

// handleDockerComplete processes Docker cleanup completion
func (m Model) handleDockerComplete(msg dockerCompleteMsg) (tea.Model, tea.Cmd) {
	m.currentPhase = msg.message
	// Stay in Docker mode to show result
	return m, nil
}
