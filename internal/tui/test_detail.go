package tui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/sync"
	"github.com/revyl/cli/internal/ui"
)

type testDetailAction struct {
	Key  string
	Desc string
}

var testDetailActions = []testDetailAction{
	{Key: "r", Desc: "Run this test"},
	{Key: "o", Desc: "Open in browser"},
	{Key: "h", Desc: "Run history"},
	{Key: "p", Desc: "Push local → remote"},
	{Key: "l", Desc: "Pull remote → local"},
	{Key: "d", Desc: "View diff"},
	{Key: "t", Desc: "Manage tags"},
	{Key: "x", Desc: "Delete test"},
	{Key: "n", Desc: "Rename test"},
	{Key: "b", Desc: "Saved branch/build"},
	{Key: "B", Desc: "Run with branch/build override"},
}

func fetchTestDetailCmd(client *api.Client, testID, testName, platform string, devMode bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		detail := &TestDetail{
			ID:         testID,
			Name:       testName,
			Platform:   platform,
			SyncStatus: "unknown",
		}
		test, err := client.GetTest(ctx, testID)
		if err != nil {
			return TestDetailMsg{Err: err}
		}
		detail.AppID, detail.Version = test.AppID, test.Version
		detail.BuildSelection = api.BuildSelection{BranchID: test.BranchID, Mode: test.BuildSelection, BuildID: test.PinnedBuildID}
		detail.BuildLabel = buildSelectionLabel(detail.BuildSelection)
		if test.PinnedVersion != "" {
			detail.BuildLabel = "Exact build " + test.PinnedVersion
		}
		if test.BranchID != "" && test.AppID != "" {
			branch, branchErr := client.ResolveBranch(ctx, test.AppID, test.BranchID, "")
			if branchErr == nil {
				display := detail.BuildSelection
				display.BranchName = branch.Name
				detail.BuildLabel = buildSelectionLabel(display)
			}
		}

		histResp, err := client.GetTestEnhancedHistory(ctx, testID, 1, 0)
		if err == nil && histResp != nil && len(histResp.Items) > 0 {
			last := histResp.Items[0]
			detail.LastRunStatus = last.Status
			detail.LastRunTaskID = last.ID
			if last.Duration != nil {
				detail.LastRunDuration = fmt.Sprintf("%.0fs", *last.Duration)
			}
			if last.ExecutionTime != "" {
				if t, tErr := time.Parse(time.RFC3339, last.ExecutionTime); tErr == nil {
					detail.LastRunTime = t
				}
			}
		}

		tags, tErr := client.GetTestTags(ctx, testID)
		if tErr == nil {
			for _, t := range tags {
				detail.Tags = append(detail.Tags, TagItem{
					ID:    t.ID,
					Name:  t.Name,
					Color: t.Color,
				})
			}
		}

		cwd, cwdErr := os.Getwd()
		if cwdErr == nil {
			project, projectErr := config.ResolveProjectContext(cwd, "")
			if projectErr == nil {
				localTests, ltErr := config.LoadLocalTests(project.TestsDir)
				if ltErr == nil {
					resolver := sync.NewResolver(client, nil, localTests)
					statuses, sErr := resolver.GetAllStatuses(ctx, project.TestsDir)
					if sErr == nil {
						for _, s := range statuses {
							if s.RemoteID == testID || s.Name == testName {
								detail.SyncStatus = s.Status.String()
								detail.SyncVersion = fmt.Sprintf("v%d", s.RemoteVersion)
								break
							}
						}
					}
				}
			}
		}

		return TestDetailMsg{Detail: detail}
	}
}

func syncTestActionCmd(client *api.Client, action, testName, testID string, devMode bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		cwd, err := os.Getwd()
		if err != nil {
			return TestSyncActionMsg{Action: action, Err: fmt.Errorf("failed to get working directory: %w", err)}
		}

		project, err := config.ResolveProjectContext(cwd, "")
		if err != nil {
			return TestSyncActionMsg{Action: action, Err: actionableProjectConfigError(fmt.Errorf("resolve current project: %w", err))}
		}

		localTests, err := config.LoadLocalTests(project.TestsDir)
		if err != nil {
			return TestSyncActionMsg{Action: action, Err: fmt.Errorf("failed to load local tests: %w", err)}
		}

		resolver := sync.NewResolver(client, nil, localTests)

		targetName := testName
		if testID != "" {
			for localName, lt := range localTests {
				if lt != nil && lt.Meta.RemoteID == testID {
					targetName = localName
					break
				}
			}
		}

		switch action {
		case "push":
			results, sErr := resolver.SyncToRemote(ctx, targetName, project.TestsDir, false)
			if sErr != nil {
				return TestSyncActionMsg{Action: action, Err: sErr}
			}
			if len(results) == 0 {
				return TestSyncActionMsg{Action: action, Result: "No changes to push"}
			}
			r := results[0]
			if r.Error != nil {
				return TestSyncActionMsg{Action: action, Err: r.Error}
			}
			if r.Conflict {
				return TestSyncActionMsg{Action: action, Err: fmt.Errorf("conflict detected")}
			}
			pushed := fmt.Sprintf("Pushed %s → v%d", r.Name, r.NewVersion)
			if r.SessionProfileNotSaved {
				pushed += "; " + sync.SessionProfileNotSavedWarning
			}
			return TestSyncActionMsg{Action: action, Result: pushed}

		case "pull":
			hasRemoteLink := false
			if lt, ok := localTests[targetName]; ok && lt != nil && strings.TrimSpace(lt.Meta.RemoteID) != "" {
				hasRemoteLink = true
			}

			var (
				results []sync.SyncResult
				sErr    error
			)
			if hasRemoteLink {
				results, sErr = resolver.PullFromRemote(ctx, targetName, project.TestsDir, false)
			} else {
				results, sErr = resolver.ImportRemoteTest(ctx, testID, testName, project.TestsDir, false)
			}
			if sErr != nil {
				return TestSyncActionMsg{Action: action, Err: sErr}
			}
			if len(results) == 0 {
				return TestSyncActionMsg{Action: action, Result: "No changes to pull"}
			}
			r := results[0]
			if r.Error != nil {
				return TestSyncActionMsg{Action: action, Err: r.Error}
			}
			return TestSyncActionMsg{Action: action, Result: fmt.Sprintf("Pulled %s → v%d", r.Name, r.NewVersion)}

		case "diff":
			diff, dErr := resolver.GetDiff(ctx, targetName, project.TestsDir)
			if dErr != nil {
				return TestSyncActionMsg{Action: action, Err: dErr}
			}
			if diff == "" {
				return TestSyncActionMsg{Action: action, Result: "No differences found"}
			}
			return TestSyncActionMsg{Action: action, Result: diff}
		}

		return TestSyncActionMsg{Action: action, Err: fmt.Errorf("unknown sync action: %s", action)}
	}
}

func deleteTestCmd(client *api.Client, testID string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := client.DeleteTest(ctx, testID)
		return TestDeletedMsg{Err: err}
	}
}

func handleTestDetailKey(m hubModel, msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.tagPickerActive {
		return handleTagPickerKeyFromDetail(m, msg)
	}

	if m.testRenameActive {
		if m.testRenameConfirm {
			switch msg.String() {
			case "y", "Y":
				if m.selectedTestDetail == nil {
					m.testRenameConfirm = false
					m.testRenameError = "no test selected"
					m.testRenameInput.Focus()
					return m, textinput.Blink
				}
				if m.client == nil {
					m.testRenameConfirm = false
					m.testRenameError = "not authenticated"
					m.testRenameInput.Focus()
					return m, textinput.Blink
				}

				newName := strings.TrimSpace(m.testRenameTargetName)
				if err := validateTUIResourceName(newName, "test"); err != nil {
					m.testRenameConfirm = false
					m.testRenameError = err.Error()
					m.testRenameInput.Focus()
					return m, textinput.Blink
				}

				m.testRenameLoading = true
				return m, renameTestCmd(m.client, m.selectedTestDetail.ID, m.selectedTestDetail.Name, newName)

			case "n", "N", "esc":
				m.testRenameConfirm = false
				m.testRenameLoading = false
				m.testRenameError = ""
				m.testRenameInput.Focus()
				return m, textinput.Blink
			default:
				return m, nil
			}
		}

		switch msg.String() {
		case "esc":
			resetTestRenameState(&m)
			return m, nil
		case "enter":
			newName := strings.TrimSpace(m.testRenameInput.Value())
			if err := validateTUIResourceName(newName, "test"); err != nil {
				m.testRenameError = err.Error()
				return m, nil
			}
			oldName := ""
			if m.selectedTestDetail != nil {
				oldName = m.selectedTestDetail.Name
			}
			m.testRenameError = ""
			m.testRenameTargetName = newName
			m.testRenamePreview = buildTestRenamePreview(oldName, newName)
			m.testRenameConfirm = true
			m.testRenameInput.Blur()
			return m, nil
		default:
			var cmd tea.Cmd
			m.testRenameInput, cmd = m.testRenameInput.Update(msg)
			m.testRenameError = ""
			return m, cmd
		}
	}

	if m.testDetailConfirmDelete {
		switch msg.String() {
		case "y":
			m.testDetailConfirmDelete = false
			if m.client != nil && m.selectedTestDetail != nil {
				return m, deleteTestCmd(m.client, m.selectedTestDetail.ID)
			}
			return m, nil
		case "n", "esc":
			m.testDetailConfirmDelete = false
			return m, nil
		}
		return m, nil
	}

	if m.testSyncResult != "" {
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		default:
			m.testSyncResult = ""
			return m, nil
		}
	}

	if idx, ok := actionNumberIndex(msg.String(), len(testDetailActions)); ok {
		m.testDetailCursor = idx
		return executeTestDetailActionByIndex(m, idx)
	}

	switch msg.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "esc":
		resetTestRenameState(&m)
		m.currentView = viewTestList
		m.selectedTestDetail = nil
		m.testDetailCursor = 0
		return m, nil
	case "up", "k":
		if m.testDetailCursor > 0 {
			m.testDetailCursor--
		}
	case "down", "j":
		if m.testDetailCursor < len(testDetailActions)-1 {
			m.testDetailCursor++
		}
	case "enter":
		return executeTestDetailActionByIndex(m, m.testDetailCursor)
	default:
		if idx := testDetailActionIndexByKey(msg.String()); idx >= 0 {
			m.testDetailCursor = idx
			return executeTestDetailActionByIndex(m, idx)
		}
	}

	return m, nil
}

func testDetailActionIndexByKey(key string) int {
	for i, action := range testDetailActions {
		if action.Key == key {
			return i
		}
	}
	return -1
}

func executeTestDetailActionByIndex(m hubModel, idx int) (tea.Model, tea.Cmd) {
	if idx < 0 || idx >= len(testDetailActions) {
		return m, nil
	}
	return executeTestDetailActionByKey(m, testDetailActions[idx].Key)
}

func executeTestDetailActionByKey(m hubModel, key string) (tea.Model, tea.Cmd) {
	switch key {
	case "b", "B":
		if m.selectedTestDetail != nil {
			target, title, currentBranchID := "test-save", "Saved test branch/build", m.selectedTestDetail.BuildSelection.BranchID
			if key == "B" {
				target, title, currentBranchID = "test-run", "Run override (saved settings stay unchanged)", ""
			}
			return m.beginBuildPicker(m.selectedTestDetail.AppID, title, target, currentBranchID)
		}
	case "r":
		if m.selectedTestDetail != nil {
			return startTestExecution(m, m.selectedTestDetail.ID, m.selectedTestDetail.Name)
		}
	case "o":
		if m.selectedTestDetail != nil {
			testURL := config.GetAppURL(m.devMode) + "/tests/" + m.selectedTestDetail.ID
			_ = ui.OpenBrowser(testURL)
		}
	case "h":
		if m.selectedTestDetail != nil {
			m.selectedTestID = m.selectedTestDetail.ID
			m.selectedTestName = m.selectedTestDetail.Name
			m.testRunCursor = 0
			m.testRuns = nil
			m.reportLoading = true
			m.reportReturnView = viewTestDetail
			m.currentView = viewTestRuns
			if m.client != nil {
				return m, fetchTestHistoryCmd(m.client, m.selectedTestDetail.ID)
			}
		}
	case "p":
		if m.client != nil && m.selectedTestDetail != nil {
			m.testDetailLoading = true
			return m, syncTestActionCmd(m.client, "push", m.selectedTestDetail.Name, m.selectedTestDetail.ID, m.devMode)
		}
	case "l":
		if m.client != nil && m.selectedTestDetail != nil {
			m.testDetailLoading = true
			return m, syncTestActionCmd(m.client, "pull", m.selectedTestDetail.Name, m.selectedTestDetail.ID, m.devMode)
		}
	case "d":
		if m.client != nil && m.selectedTestDetail != nil {
			m.testDetailLoading = true
			return m, syncTestActionCmd(m.client, "diff", m.selectedTestDetail.Name, m.selectedTestDetail.ID, m.devMode)
		}
	case "t":
		if m.client != nil && m.selectedTestDetail != nil {
			m.tagPickerActive = true
			m.tagPickerLoading = true
			return m, fetchTagPickerDataCmd(m.client, m.selectedTestDetail.ID)
		}
	case "x":
		m.testDetailConfirmDelete = true
	case "n":
		if m.selectedTestDetail != nil {
			m.testRenameActive = true
			m.testRenameConfirm = false
			m.testRenameLoading = false
			m.testRenameError = ""
			m.testRenameTargetName = ""
			m.testRenamePreview = ""
			m.testRenameInput.SetValue(m.selectedTestDetail.Name)
			m.testRenameInput.Focus()
			return m, textinput.Blink
		}
	}
	return m, nil
}

func resetTestRenameState(m *hubModel) {
	m.testRenameActive = false
	m.testRenameConfirm = false
	m.testRenameLoading = false
	m.testRenameTargetName = ""
	m.testRenamePreview = ""
	m.testRenameError = ""
	m.testRenameInput.Blur()
	m.testRenameInput.SetValue("")
}

func buildTestRenamePreview(oldName, newName string) string {
	var lines []string
	if oldName == "" {
		lines = append(lines, fmt.Sprintf("Remote: -> %s", newName))
	} else if oldName == newName {
		lines = append(lines, fmt.Sprintf("Remote: already named %s", newName))
	} else {
		lines = append(lines, fmt.Sprintf("Remote: %s -> %s", oldName, newName))
	}
	lines = append(lines, "Local alias/file updates: applied when mappings are unambiguous.")
	lines = append(lines, "Conflicts are blocked to avoid overwriting another test.")
	return strings.Join(lines, "\n")
}

func renderTestDetail(m hubModel) string {
	var b strings.Builder
	w := m.width
	if w == 0 {
		w = 80
	}
	innerW := min(w-4, 58)

	detail := m.selectedTestDetail
	if detail == nil {
		if m.err != nil {
			return "  " + errorStyle.Render("Could not load test: "+m.err.Error()) + "\n  esc back\n"
		}
		b.WriteString("  " + m.spinner.View() + " Loading test detail...\n")
		return b.String()
	}

	bannerContent := titleStyle.Render("REVYL") + "  " + dimStyle.Render(detail.Name)
	idPrefix := detail.ID
	if len(idPrefix) > 8 {
		idPrefix = idPrefix[:8]
	}
	idBadge := dimStyle.Render(detail.Platform + "  " + idPrefix)
	headerLine := bannerContent + strings.Repeat(" ", max(1, innerW-lipgloss.Width(bannerContent)-lipgloss.Width(idBadge)+4)) + idBadge
	banner := headerBannerStyle.Width(innerW).Render(headerLine)
	b.WriteString(banner + "\n")
	if m.err != nil {
		b.WriteString("  " + errorStyle.Render(m.err.Error()) + "\n")
	}
	if detail.BuildLabel != "" {
		b.WriteString("  Build: " + dimStyle.Render(detail.BuildLabel) + "\n")
	}

	b.WriteString(sectionStyle.Render("  STATUS") + "\n")
	b.WriteString("  " + separator(innerW) + "\n")

	if detail.LastRunStatus != "" {
		icon := statusIcon(detail.LastRunStatus)
		timeAgo := relativeTime(detail.LastRunTime)
		dur := ""
		if detail.LastRunDuration != "" {
			dur = dimStyle.Render("  (" + detail.LastRunDuration + ")")
		}
		b.WriteString(fmt.Sprintf("  %-12s %s %s  %s%s\n",
			dimStyle.Render("Last Run"),
			icon,
			statusStyle(detail.LastRunStatus).Render(detail.LastRunStatus),
			dimStyle.Render(timeAgo),
			dur))
	} else {
		b.WriteString(fmt.Sprintf("  %-12s %s\n", dimStyle.Render("Last Run"), dimStyle.Render("no runs yet")))
	}

	syncIcon := syncStatusIcon(detail.SyncStatus)
	syncColor := syncStatusStyle(detail.SyncStatus)
	syncVer := ""
	if detail.SyncVersion != "" {
		syncVer = dimStyle.Render("  (" + detail.SyncVersion + ")")
	}
	b.WriteString(fmt.Sprintf("  %-12s %s %s%s\n",
		dimStyle.Render("Sync"),
		syncIcon,
		syncColor.Render(detail.SyncStatus),
		syncVer))

	tagStr := dimStyle.Render("none")
	if len(detail.Tags) > 0 {
		names := make([]string, len(detail.Tags))
		for i, t := range detail.Tags {
			if t.Color != "" {
				names[i] = lipgloss.NewStyle().Foreground(lipgloss.Color(t.Color)).Render(t.Name)
			} else {
				names[i] = normalStyle.Render(t.Name)
			}
		}
		tagStr = strings.Join(names, ", ")
	}
	b.WriteString(fmt.Sprintf("  %-12s %s\n", dimStyle.Render("Tags"), tagStr))

	if m.testSyncResult != "" {
		b.WriteString("\n")
		b.WriteString(sectionStyle.Render("  RESULT") + "\n")
		b.WriteString("  " + separator(innerW) + "\n")
		for _, line := range strings.Split(m.testSyncResult, "\n") {
			b.WriteString("  " + normalStyle.Render(line) + "\n")
		}
		b.WriteString("\n  " + dimStyle.Render("press any key to dismiss") + "\n")
		return b.String()
	}

	if m.testDetailLoading {
		b.WriteString("\n  " + m.spinner.View() + " Working...\n")
		return b.String()
	}

	if m.testDetailConfirmDelete {
		b.WriteString("\n  " + errorStyle.Render("Delete test \""+detail.Name+"\"? (y/n)") + "\n")
		return b.String()
	}

	if m.tagPickerActive {
		b.WriteString("\n")
		b.WriteString(renderTagPickerOverlay(m, innerW))
		return b.String()
	}

	if m.testRenameActive {
		b.WriteString("\n")
		b.WriteString(renderTestRenameOverlay(m, innerW))
		return b.String()
	}

	b.WriteString("\n")
	b.WriteString(sectionStyle.Render("  ACTIONS") + "\n")
	b.WriteString("  " + separator(innerW) + "\n")

	for i, a := range testDetailActions {
		cursor := "  "
		descStyle := dimStyle
		if i == m.testDetailCursor {
			cursor = selectedStyle.Render("▸ ")
			descStyle = normalStyle
		}
		num := lipgloss.NewStyle().Foreground(purple).Bold(true).Render(fmt.Sprintf("[%d]", i+1))
		b.WriteString(fmt.Sprintf("  %s%s %s\n", cursor, num, descStyle.Render(a.Desc)))
	}

	b.WriteString("\n  " + separator(innerW) + "\n")
	jumpLabel := fmt.Sprintf("1-%d", len(testDetailActions))
	keys := []string{
		helpKeyRender("↑/↓", "move"),
		helpKeyRender("enter", "select"),
		helpKeyRender(jumpLabel, "jump"),
		helpKeyRender("esc", "back"),
		helpKeyRender("q", "quit"),
	}
	b.WriteString("  " + strings.Join(keys, "  ") + "\n")

	return b.String()
}

func renderTestRenameOverlay(m hubModel, innerW int) string {
	var b strings.Builder

	b.WriteString(sectionStyle.Render("  RENAME TEST") + "\n")
	b.WriteString("  " + separator(innerW) + "\n")

	if m.testRenameLoading {
		b.WriteString("  " + m.spinner.View() + " Renaming...\n")
		return b.String()
	}

	if m.testRenameConfirm {
		if m.testRenamePreview != "" {
			for _, line := range strings.Split(m.testRenamePreview, "\n") {
				b.WriteString("  " + normalStyle.Render(line) + "\n")
			}
			b.WriteString("\n")
		}
		b.WriteString("  " + warningStyle.Render("Apply rename? (y/n)") + "\n")
		return b.String()
	}

	b.WriteString("  New name: " + m.testRenameInput.View() + "\n")
	if m.testRenameError != "" {
		b.WriteString("  " + errorStyle.Render(m.testRenameError) + "\n")
	}

	b.WriteString("\n  ")
	keys := []string{
		helpKeyRender("enter", "preview"),
		helpKeyRender("esc", "cancel"),
	}
	b.WriteString(strings.Join(keys, "  ") + "\n")
	return b.String()
}

func syncStatusIcon(status string) string {
	switch status {
	case "synced":
		return successStyle.Render("✓")
	case "modified", "outdated":
		return warningStyle.Render("~")
	case "conflict":
		return errorStyle.Render("✗")
	case "local-only":
		return warningStyle.Render("L")
	case "remote-only":
		return runningStyle.Render("R")
	case "stale":
		return warningStyle.Render("!")
	default:
		return dimStyle.Render("?")
	}
}

func syncStatusStyle(status string) lipgloss.Style {
	switch status {
	case "synced":
		return successStyle
	case "modified", "outdated":
		return warningStyle
	case "conflict":
		return errorStyle
	case "local-only", "stale":
		return warningStyle
	case "remote-only":
		return runningStyle
	default:
		return dimStyle
	}
}

func startTestExecution(m hubModel, testID, testName string) (tea.Model, tea.Cmd) {
	em := newExecutionModel(testID, testName, m.apiKey, m.devMode, m.width, m.height)
	m.executionModel = &em
	m.currentView = viewExecution
	return m, m.executionModel.Init()
}
