package ui

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/charmbracelet/lipgloss"
	"github.com/revyl/cli/internal/status"
)

type dynamicStderr struct{}

func (dynamicStderr) Write(p []byte) (int, error) { return os.Stderr.Write(p) }

// stderrW routes messages.go and progress.go output to os.Stderr, wrapped by crlfWriter in raw mode.
var stderrW io.Writer = dynamicStderr{}

// crlfWriter replaces every '\n' byte with "\r\n" before writing to w.
type crlfWriter struct{ w io.Writer }

func (c *crlfWriter) Write(p []byte) (int, error) {
	if bytes.IndexByte(p, '\n') < 0 {
		return c.w.Write(p)
	}
	_, err := c.w.Write(bytes.ReplaceAll(p, []byte{'\n'}, []byte{'\r', '\n'}))
	return len(p), err
}

// SetRawMode configures UI output for raw terminal mode. When enabled, all
// newlines are written as \r\n since the kernel no longer performs OPOST
// translation. Call with true after term.MakeRaw and false before term.Restore.
func SetRawMode(enabled bool) {
	if enabled {
		stderrW = &crlfWriter{w: os.Stderr}
	} else {
		stderrW = dynamicStderr{}
	}
}

var quietMode bool

var debugMode bool

type OutputObserver func(level string, message string)

var outputObserver OutputObserver
var outputObserverMu sync.RWMutex

func SetOutputObserver(observer OutputObserver) {
	outputObserverMu.Lock()
	defer outputObserverMu.Unlock()
	outputObserver = observer
}

func observeOutput(level, message string) {
	outputObserverMu.RLock()
	observer := outputObserver
	outputObserverMu.RUnlock()
	if observer != nil {
		observer(level, message)
	}
}

// SetQuietMode enables or disables quiet mode for informational UI helpers.
// PrintSuccess, PrintError, PrintWarning, PrintBasicStatus, and PrintBasicWorkflowStatus still print.
func SetQuietMode(quiet bool) {
	quietMode = quiet
}

func IsQuietMode() bool {
	return quietMode
}

func SetDebugMode(debug bool) {
	debugMode = debug
}

func IsDebugMode() bool {
	return debugMode
}

func Println() {
	if quietMode {
		return
	}
	observeOutput("blank", "")
	fmt.Fprintln(stderrW)
}

func PrintSuccess(format string, args ...interface{}) {
	raw := fmt.Sprintf(format, args...)
	observeOutput("success", raw)
	fmt.Fprintln(stderrW, SuccessStyle.Render("✓ "+CleanTerminalText(raw)))
}

var lastPrintedError atomic.Value

// HasJustPrintedError reports whether the last PrintError already said text.
func HasJustPrintedError(text string) bool {
	last, _ := lastPrintedError.Load().(string)
	return text != "" && strings.Contains(last, text)
}

func PrintError(format string, args ...interface{}) {
	raw := fmt.Sprintf(format, args...)
	lastPrintedError.Store(raw)
	observeOutput("error", raw)
	fmt.Fprintln(stderrW, ErrorStyle.Render("✗ "+CleanTerminalText(raw)))
}

func PrintWarning(format string, args ...interface{}) {
	raw := fmt.Sprintf(format, args...)
	observeOutput("warning", raw)
	lines := strings.Split("⚠ "+CleanTerminalText(raw), "\n")
	for i, line := range lines {
		lines[i] = WarningStyle.Render(line)
	}
	fmt.Fprintln(stderrW, strings.Join(lines, "\n"))
}

func PrintInfo(format string, args ...interface{}) {
	if quietMode {
		return
	}
	raw := fmt.Sprintf(format, args...)
	observeOutput("info", raw)
	fmt.Fprintln(stderrW, InfoStyle.Render(CleanTerminalText(raw)))
}

func PrintDim(format string, args ...interface{}) {
	if quietMode {
		return
	}
	raw := fmt.Sprintf(format, args...)
	observeOutput("dim", raw)
	fmt.Fprintln(stderrW, DimStyle.Render(CleanTerminalText(raw)))
}

// PrintProgressLine writes msg to stderr as one plain line even in quiet mode,
// which --json turns on, so an agent waiting on a long command can see it is
// alive. Callers decide when to print it (device instruction skips it under
// --quiet). It stays out of the command's diagnostic output tail.
func PrintProgressLine(msg string) {
	fmt.Fprintln(stderrW, CleanTerminalCell(msg))
}

func PrintDebug(format string, args ...interface{}) {
	if !debugMode {
		return
	}
	raw := fmt.Sprintf(format, args...)
	observeOutput("debug", raw)
	fmt.Fprintln(stderrW, DimStyle.Render("[debug] "+CleanTerminalText(raw)))
}

// PrintDebugUnobserved prints like PrintDebug but keeps the message out of
// the command's analytics output tail, for customer content such as a
// repository script's output.
func PrintDebugUnobserved(format string, args ...interface{}) {
	if !debugMode {
		return
	}
	fmt.Fprintln(stderrW, DimStyle.Render("[debug] "+CleanTerminalText(fmt.Sprintf(format, args...))))
}

func PrintLink(label, url string) {
	if quietMode {
		return
	}
	observeOutput("link", label+" "+url)
	cleanLabel := CleanTerminalCell(label)
	cleanURL := CleanTerminalCell(url)
	fmt.Fprintf(stderrW, "%s %s\n", DimStyle.Render(cleanLabel+":"), LinkStyle.Render(cleanURL))
}

func PrintBox(title, content string) {
	if quietMode {
		return
	}
	titleStyled := BoxTitleStyle.Render(CleanTerminalCell(title))
	box := BoxStyle.Render(titleStyled + "\n" + CleanPreservingSGR(content))
	fmt.Fprintln(stderrW, box)
}

type PreflightVerdict int

const (
	PreflightPass PreflightVerdict = iota
	PreflightFail
	PreflightWarn
)

type PreflightRow struct {
	Key   string
	Value string
	Icon  string
}

type PreflightBoxInput struct {
	Rows        []PreflightRow
	Verdict     PreflightVerdict
	VerdictText string
	Explanation string
	FixHeader   string
	FixCommands []string
	Warnings    []string
}

// PrintPreflightBox renders the pre-flight checklist box to stderrW unless quiet mode is enabled.
func PrintPreflightBox(input PreflightBoxInput) {
	if quietMode {
		return
	}

	var lines []string

	for _, row := range input.Rows {
		keyStyled := DimStyle.Render(fmt.Sprintf("  %-16s", CleanTerminalCell(row.Key)))
		valueText := CleanTerminalCell(row.Value)
		if row.Icon != "" {
			valueText = CleanTerminalCell(row.Icon) + " " + valueText
		}
		lines = append(lines, fmt.Sprintf("%s %s", keyStyled, InfoStyle.Render(valueText)))
	}

	lines = append(lines, "")

	var verdictIcon, verdictLine string
	verdictText := CleanTerminalCell(input.VerdictText)
	switch input.Verdict {
	case PreflightPass:
		verdictIcon = SuccessStyle.Render("✓")
		verdictLine = fmt.Sprintf("  %s %s", verdictIcon, SuccessStyle.Render(verdictText))
	case PreflightFail:
		verdictIcon = ErrorStyle.Render("✗")
		verdictLine = fmt.Sprintf("  %s %s", verdictIcon, ErrorStyle.Render(verdictText))
	case PreflightWarn:
		verdictIcon = WarningStyle.Render("⚠")
		verdictLine = fmt.Sprintf("  %s %s", verdictIcon, WarningStyle.Render(verdictText))
	}
	lines = append(lines, verdictLine)

	if input.Explanation != "" && input.Verdict != PreflightPass {
		lines = append(lines, "")
		for _, expLine := range strings.Split(CleanTerminalText(input.Explanation), "\n") {
			lines = append(lines, "  "+DimStyle.Render(expLine))
		}
	}

	if len(input.FixCommands) > 0 && input.Verdict == PreflightFail {
		lines = append(lines, "")
		if input.FixHeader != "" {
			lines = append(lines, "  "+InfoStyle.Render(CleanTerminalCell(input.FixHeader)))
		}
		for _, cmd := range input.FixCommands {
			lines = append(lines, "    "+AccentStyle.Render(CleanTerminalCell(cmd)))
		}
	}

	for _, w := range input.Warnings {
		lines = append(lines, "  "+WarningStyle.Render("⚠ "+CleanTerminalCell(w)))
	}

	content := strings.Join(lines, "\n")
	title := BoxTitleStyle.Render("Dev Loop Pre-flight")

	var boxStyle lipgloss.Style
	switch input.Verdict {
	case PreflightPass:
		boxStyle = ResultBoxPassedStyle
	case PreflightFail:
		boxStyle = ResultBoxFailedStyle
	default:
		boxStyle = BoxStyle
	}

	fmt.Fprintln(stderrW, boxStyle.Render(title+"\n"+content))
}

type NextStep struct {
	Label   string
	Command string
}

// PrintNextSteps prints suggested next actions unless quiet mode is enabled or steps is empty.
// Callers must guard against JSON output mode before calling.
func PrintNextSteps(steps []NextStep) {
	if quietMode || len(steps) == 0 {
		return
	}
	Println()
	PrintDim("Next:")
	for _, s := range steps {
		fmt.Fprintf(stderrW, "  %s  %s\n",
			DimStyle.Render(CleanTerminalCell(s.Label)),
			InfoStyle.Render(CleanTerminalCell(s.Command)))
	}
}

func PrintStepHeader(step, total int, title string) {
	if quietMode {
		return
	}
	separator := DimStyle.Render("─────────────────────────────────────────────────")
	stepNum := AccentStyle.Render(fmt.Sprintf("Step %d/%d", step, total))
	titleStyled := TitleStyle.Render(CleanTerminalCell(title))
	fmt.Fprintln(stderrW)
	fmt.Fprintln(stderrW, separator)
	fmt.Fprintf(stderrW, "%s  %s\n", stepNum, titleStyled)
	fmt.Fprintln(stderrW, separator)
	fmt.Fprintln(stderrW)
}

func PrintSectionHeader(title string) {
	if quietMode {
		return
	}
	separator := DimStyle.Render("─────────────────────────────────────────────────")
	titleStyled := TitleStyle.Render(CleanTerminalCell(title))
	fmt.Fprintln(stderrW)
	fmt.Fprintln(stderrW, separator)
	fmt.Fprintln(stderrW, titleStyled)
	fmt.Fprintln(stderrW, separator)
	fmt.Fprintln(stderrW)
}

func PrintKeyValue(key, value string) {
	if quietMode {
		return
	}
	keyStyled := DimStyle.Render(fmt.Sprintf("  %-16s", CleanTerminalCell(key)))
	fmt.Fprintf(stderrW, "%s %s\n", keyStyled, InfoStyle.Render(CleanPreservingSGR(value)))
}

type WizardSummaryItem struct {
	Title  string
	OK     bool
	Detail string
}

// PrintWizardSummary renders a boxed summary of wizard items using check and dim dash markers unless quiet.
func PrintWizardSummary(items []WizardSummaryItem) {
	if quietMode || len(items) == 0 {
		return
	}

	var lines []string
	for _, item := range items {
		var icon, line string
		if item.OK {
			icon = SuccessStyle.Render("✓")
		} else {
			icon = DimStyle.Render("–")
		}
		if item.Detail != "" {
			line = fmt.Sprintf("%s %s  %s", icon, InfoStyle.Render(CleanTerminalCell(item.Title)), DimStyle.Render(CleanTerminalCell(item.Detail)))
		} else {
			line = fmt.Sprintf("%s %s", icon, InfoStyle.Render(CleanTerminalCell(item.Title)))
		}
		lines = append(lines, line)
	}

	content := strings.Join(lines, "\n")
	box := BoxStyle.Render(BoxTitleStyle.Render("Setup Complete") + "\n" + content)
	fmt.Fprintln(stderrW, box)
}

func PrintDiff(diff string) {
	if quietMode {
		return
	}
	lines := strings.Split(CleanTerminalText(diff), "\n")
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "+"):
			fmt.Fprintln(stderrW, DiffAddStyle.Render(line))
		case strings.HasPrefix(line, "-"):
			fmt.Fprintln(stderrW, DiffRemoveStyle.Render(line))
		default:
			fmt.Fprintln(stderrW, DiffContextStyle.Render(line))
		}
	}
}

func PrintVerboseStatus(statusStr string, progress int, currentStep string, completedSteps, totalSteps int, duration string) {
	if quietMode {
		return
	}

	clearLine()

	statusIcon := getStyledStatusIcon(statusStr)

	statusLower := strings.ToLower(statusStr)
	var displayStatus string
	switch statusLower {
	case "starting", "queued":
		displayStatus = "Setting up device..."
	case "verifying":
		displayStatus = "Verifying results..."
	case "stopping":
		displayStatus = "Stopping device..."
	case "cancelled":
		displayStatus = "Test cancelled"
	case "timeout":
		displayStatus = "Test timed out"
	}
	if displayStatus != "" {
		statusLine := fmt.Sprintf("%s %s", statusIcon, InfoStyle.Render(displayStatus))
		if duration != "" {
			statusLine += DimStyle.Render(fmt.Sprintf(" (%s)", CleanTerminalCell(duration)))
		}
		fmt.Fprintln(stderrW, statusLine)
		return
	}

	statusLine := fmt.Sprintf("%s %s", statusIcon, InfoStyle.Render(CleanTerminalCell(statusStr)))

	if totalSteps > 0 {
		statusLine += fmt.Sprintf(" [%d/%d steps]", completedSteps, totalSteps)
	} else if progress > 0 {
		statusLine += fmt.Sprintf(" [%d%%]", progress)
	}

	if duration != "" {
		statusLine += DimStyle.Render(fmt.Sprintf(" (%s)", CleanTerminalCell(duration)))
	}

	fmt.Fprintln(stderrW, statusLine)

	if currentStep != "" {
		fmt.Fprintf(stderrW, "  %s %s\n", DimStyle.Render("→"), CleanTerminalCell(currentStep))
	}
}

func PrintBasicStatus(statusStr string, progress int, currentStep string, completedSteps, totalSteps int) {
	clearLine()

	statusIcon := getStyledStatusIcon(statusStr)

	statusLower := strings.ToLower(statusStr)
	var displayStatus string
	switch statusLower {
	case "starting", "queued":
		displayStatus = "Setting up device..."
	case "verifying":
		displayStatus = "Verifying results..."
	case "stopping":
		displayStatus = "Stopping device..."
	case "cancelled":
		displayStatus = "Test cancelled"
	case "timeout":
		displayStatus = "Test timed out"
	}
	if displayStatus != "" {
		printStatusLine(fmt.Sprintf("%s %s", statusIcon, InfoStyle.Render(displayStatus)))
		return
	}

	statusLine := fmt.Sprintf("%s %s", statusIcon, CleanTerminalCell(statusStr))

	if totalSteps > 0 {
		statusLine += fmt.Sprintf(" [%d/%d steps]", completedSteps, totalSteps)
	} else if progress > 0 {
		statusLine += fmt.Sprintf(" [%d%%]", progress)
	}

	if currentStep != "" {
		statusLine += DimStyle.Render(fmt.Sprintf(" → %s", CleanTerminalCell(currentStep)))
	}

	printStatusLine(statusLine)
}

var statusLineOpen bool

var lastStatusLine string

func printStatusLine(statusLine string) {
	if isTTY {
		fmt.Fprint(stderrW, statusLine)
		statusLineOpen = true
		return
	}
	if statusLine == lastStatusLine {
		return
	}
	fmt.Fprintln(stderrW, statusLine)
	lastStatusLine = statusLine
}

// EndStatusLine moves terminal output below the in-place status line, so a
// line that must stay readable, such as the Definition: line, starts at the
// left margin instead of running on from the status. No-op when no status
// line is open.
func EndStatusLine() {
	if !statusLineOpen {
		return
	}
	fmt.Fprintln(stderrW)
	statusLineOpen = false
}

type ChildTestInfo struct {
	TestName string
	Platform string
	Status   string
	Success  *bool
	Duration string
}

func workflowProgressCounts(children []ChildTestInfo, total, completed, passed, failed int) (int, int, int) {
	if len(children) == 0 || len(children) > total {
		return completed, passed, failed
	}
	var done, successes, failures int
	for _, child := range children {
		if child.Success != nil {
			done++
			if *child.Success {
				successes++
			} else {
				failures++
			}
		} else if status.IsTerminal(child.Status) {
			done++
		}
	}
	if len(children) == total {
		return done, successes, failures
	}
	passed, failed = max(successes, passed), max(failures, failed)
	return max(done, completed, passed+failed), passed, failed
}

func PrintVerboseWorkflowStatus(statusStr string, completedTests, totalTests, passedTests, failedTests int, duration string, childTests []ChildTestInfo) {
	if quietMode {
		return
	}

	clearLine()

	statusIcon := getStyledStatusIcon(statusStr)

	statusLine := fmt.Sprintf("%s %s", statusIcon, InfoStyle.Render(CleanTerminalCell(statusStr)))

	completedTests, passedTests, failedTests = workflowProgressCounts(childTests, totalTests, completedTests, passedTests, failedTests)
	if totalTests > 0 {
		statusLine += fmt.Sprintf(" [%d/%d tests completed]", completedTests, totalTests)
	}

	if passedTests > 0 || failedTests > 0 {
		statusLine += fmt.Sprintf(" (%s passed, %s failed)",
			SuccessStyle.Render(fmt.Sprintf("%d", passedTests)),
			ErrorStyle.Render(fmt.Sprintf("%d", failedTests)))
	}

	if duration != "" {
		statusLine += DimStyle.Render(fmt.Sprintf(" (%s)", CleanTerminalCell(duration)))
	}

	fmt.Fprintln(stderrW, statusLine)
	printChildTestLines(childTests)
}

func PrintBasicWorkflowStatus(statusStr string, completedTests, totalTests int, childTests []ChildTestInfo) {
	clearLine()

	statusIcon := getStyledStatusIcon(statusStr)

	statusLine := fmt.Sprintf("%s %s", statusIcon, CleanTerminalCell(statusStr))

	completedTests, _, _ = workflowProgressCounts(childTests, totalTests, completedTests, 0, 0)
	if totalTests > 0 {
		statusLine += fmt.Sprintf(" [%d/%d tests completed]", completedTests, totalTests)
	}

	if !isTTY {
		fmt.Fprintln(stderrW, statusLine)
		printChildTestLines(childTests)
		return
	}

	fmt.Fprint(stderrW, statusLine)
	statusLineOpen = true
}

func printChildTestLines(children []ChildTestInfo) {
	for _, ct := range children {
		icon := "  " + status.StatusIcon(ct.Status)
		result := CleanTerminalCell(ct.Status)
		if ct.Success != nil {
			if *ct.Success {
				icon = "  ✓"
				result = "passed"
			} else {
				icon = "  ✗"
				result = "failed"
			}
		}
		line := fmt.Sprintf("%s %s", icon, CleanTerminalCell(ct.TestName))
		if ct.Platform != "" {
			line += fmt.Sprintf(" (%s)", CleanTerminalCell(ct.Platform))
		}
		line += fmt.Sprintf("  %s", result)
		if ct.Duration != "" {
			line += fmt.Sprintf("  %s", CleanTerminalCell(ct.Duration))
		}
		fmt.Fprintln(stderrW, line)
	}
}

func getStyledStatusIcon(statusStr string) string {
	icon := status.StatusIcon(statusStr)
	category := status.StatusCategory(statusStr)

	switch category {
	case "dim":
		return DimStyle.Render(icon)
	case "info":
		return InfoStyle.Render(icon)
	case "success":
		return SuccessStyle.Render(icon)
	case "error":
		return ErrorStyle.Render(icon)
	case "warning":
		return WarningStyle.Render(icon)
	default:
		return DimStyle.Render(icon)
	}
}

// OpenBrowser opens a URL in the default browser after validating it uses
// http or https scheme. Non-HTTP schemes are rejected to prevent OS handler abuse.
func OpenBrowser(rawURL string) error {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return fmt.Errorf("refusing to open non-HTTP URL: %s", rawURL)
	}

	var cmd *exec.Cmd

	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "linux":
		cmd = exec.Command("xdg-open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		return fmt.Errorf("unsupported platform: %s", runtime.GOOS)
	}

	return cmd.Start()
}

type Table struct {
	Headers   []string
	Rows      [][]string
	MinWidths map[int]int
	// MaxWidths specifies maximum byte width per column index (truncating with "..." when width > 3).
	MaxWidths map[int]int
}

func NewTable(headers ...string) *Table {
	cleanHeaders := make([]string, len(headers))
	for i, h := range headers {
		cleanHeaders[i] = CleanTerminalCell(h)
	}
	return &Table{
		Headers:   cleanHeaders,
		Rows:      make([][]string, 0),
		MinWidths: make(map[int]int),
		MaxWidths: make(map[int]int),
	}
}

func (t *Table) AddRow(values ...string) {
	cleanValues := make([]string, len(values))
	for i, v := range values {
		cleanValues[i] = CleanTerminalCell(v)
	}
	t.Rows = append(t.Rows, cleanValues)
}

// SetMinWidth sets the minimum byte width for column index col.
func (t *Table) SetMinWidth(col, width int) {
	t.MinWidths[col] = width
}

// SetMaxWidth sets the maximum byte width for column index col (truncating with "..." when width > 3).
func (t *Table) SetMaxWidth(col, width int) {
	t.MaxWidths[col] = width
}

func (t *Table) calculateColumnWidths() []int {
	numCols := len(t.Headers)
	widths := make([]int, numCols)

	for i, header := range t.Headers {
		widths[i] = len(header)
	}

	for _, row := range t.Rows {
		for i, val := range row {
			if i < numCols && len(val) > widths[i] {
				widths[i] = len(val)
			}
		}
	}

	for i := range widths {
		if min, ok := t.MinWidths[i]; ok && widths[i] < min {
			widths[i] = min
		}
		if max, ok := t.MaxWidths[i]; ok && widths[i] > max {
			widths[i] = max
		}
	}

	return widths
}

func truncateWithEllipsis(s string, width int) string {
	if len(s) <= width {
		return s
	}
	if width <= 3 {
		return s[:width]
	}
	return s[:width-3] + "..."
}

func padRight(s string, width int) string {
	if len(s) >= width {
		return s
	}
	return s + strings.Repeat(" ", width-len(s))
}

func (t *Table) Render() {
	if quietMode {
		return
	}

	if len(t.Headers) == 0 {
		return
	}

	widths := t.calculateColumnWidths()
	colGap := "  "

	var headerCells []string
	for i, header := range t.Headers {
		cell := padRight(header, widths[i])
		headerCells = append(headerCells, TableHeaderStyle.Render(cell))
	}
	fmt.Fprintln(stderrW, strings.Join(headerCells, colGap))

	totalWidth := 0
	for _, w := range widths {
		totalWidth += w
	}
	totalWidth += len(colGap) * (len(widths) - 1)
	fmt.Fprintln(stderrW, DimStyle.Render(strings.Repeat("─", totalWidth)))

	for _, row := range t.Rows {
		var cells []string
		for i := 0; i < len(t.Headers); i++ {
			val := ""
			if i < len(row) {
				val = row[i]
			}

			if max, ok := t.MaxWidths[i]; ok {
				val = truncateWithEllipsis(val, max)
			}

			cell := padRight(val, widths[i])
			cells = append(cells, TableCellStyle.Render(cell))
		}
		fmt.Fprintln(stderrW, strings.Join(cells, colGap))
	}
}

func BranchFallbackNotice(gitBranchName, defaultBranchName string) string {
	return AppBranchFallbackNotice("", gitBranchName, defaultBranchName)
}

func AppBranchFallbackNotice(appName, gitBranchName, defaultBranchName string) string {
	gitBranch := "Your Git branch"
	if gitBranchName != "" {
		gitBranch = fmt.Sprintf("Git branch %q", gitBranchName)
	}
	onApp := ""
	if appName != "" {
		onApp = fmt.Sprintf(" on %q", appName)
	}
	defaultBranch := "the app's default branch"
	if defaultBranchName != "" {
		defaultBranch += fmt.Sprintf(" %q", defaultBranchName)
	}
	return fmt.Sprintf("%s has no usable build%s; using %s.", gitBranch, onApp, defaultBranch)
}

func BranchSelectionNotice(gitBranchName, defaultBranchName string, source string, enabled *bool) string {
	return AppBranchSelectionNotice("", gitBranchName, defaultBranchName, source, enabled)
}

func AppBranchSelectionNotice(appName, gitBranchName, defaultBranchName string, source string, enabled *bool) string {
	if source == "default_branch" && enabled != nil && !*enabled {
		branch := "app default branch"
		if defaultBranchName != "" {
			branch += fmt.Sprintf(" %q", defaultBranchName)
		}
		if appName != "" {
			branch += fmt.Sprintf(" on %q", appName)
		}
		return fmt.Sprintf("Using %s because automatic Git branch detection is off.", branch)
	}
	if source == "default_branch" && gitBranchName != "" {
		return AppBranchFallbackNotice(appName, gitBranchName, defaultBranchName)
	}
	return ""
}

// NoticeWithTestDefinitionGitBranch adds to a run's branch notice the Git
// branch its test files were read from, which a build fallback doesn't change.
func NoticeWithTestDefinitionGitBranch(notice, testDefinitionGitBranchName string) string {
	if notice == "" || testDefinitionGitBranchName == "" {
		return notice
	}
	return fmt.Sprintf("%s The tests come from Git branch %q.", notice, testDefinitionGitBranchName)
}

// BranchFallbackNotices deduplicates fallback notices: Notice keys on (appID, branchID),
// while SelectionNotice appends TestDefinitionGitBranchName and keys on (appID, branchID, notice).
type BranchFallbackNotices struct {
	TestDefinitionGitBranchName string

	seen          map[[2]string]struct{}
	selectionSeen map[[3]string]struct{}
}

func (notices *BranchFallbackNotices) SelectionNotice(appID, appName, branchID, branchName, gitBranchName string, source string, enabled *bool) string {
	if appName == "" {
		appName = appID
	}
	notice := NoticeWithTestDefinitionGitBranch(AppBranchSelectionNotice(appName, gitBranchName, branchName, source, enabled), notices.TestDefinitionGitBranchName)
	if notice == "" {
		return ""
	}
	key := [3]string{appID, branchID, notice}
	if _, exists := notices.selectionSeen[key]; exists {
		return ""
	}
	if notices.selectionSeen == nil {
		notices.selectionSeen = make(map[[3]string]struct{})
	}
	notices.selectionSeen[key] = struct{}{}
	return notice
}

func (notices *BranchFallbackNotices) Notice(appID, appName, branchID, branchName, gitBranchName string, fellBack bool) string {
	if !fellBack {
		return ""
	}
	key := [2]string{appID, branchID}
	if _, exists := notices.seen[key]; exists {
		return ""
	}
	if notices.seen == nil {
		notices.seen = make(map[[2]string]struct{})
	}
	notices.seen[key] = struct{}{}
	if appName == "" {
		appName = appID
	}
	return AppBranchFallbackNotice(appName, gitBranchName, branchName)
}
