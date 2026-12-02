package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/revyl/cli/internal/api"
)

func newLibraryHubModel() hubModel {
	m := newHubModel("dev", false)
	m.width = 100
	m.height = 30
	m.currentView = viewLibrary
	m.libraryTab = libTabModules
	m.libraryMode = libModeList
	m.moduleItems = []ModuleItem{
		{ID: "m1", Name: "login-flow", BlockCount: 3},
		{ID: "m2", Name: "checkout", BlockCount: 5},
	}
	m.launchVarItems = []LaunchVarItem{
		{ID: "lv1", Key: "API_URL", Value: "https://staging.example.com", Description: "shared endpoint", AttachedTestCount: 2},
		{ID: "lv2", Key: "API_TOKEN", IsSecret: true, Description: "credential", AttachedTestCount: 1},
	}
	m.varItems = []VariableItem{
		{ID: "v1", Name: "API_TOKEN", Value: "abc"},
	}
	m.scriptItems = []ScriptItem{
		{ID: "s1", Name: "parse_otp", Runtime: "python", Description: "decode SMS"},
	}
	m.fileItems = []FileItem{
		{ID: "f1", Filename: "cert.pem", FileSize: 2048, ContentType: "application/x-pem-file"},
	}
	return m
}

func newLibraryHubModelWithClient() hubModel {
	m := newLibraryHubModel()
	m.client = &api.Client{}
	return m
}

func sendKey(t *testing.T, m hubModel, key string) hubModel {
	t.Helper()
	res, _ := handleLibraryKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
	hm, ok := res.(hubModel)
	if !ok {
		t.Fatalf("expected hubModel, got %T", res)
	}
	return hm
}

func sendSpecialKey(t *testing.T, m hubModel, kt tea.KeyType) hubModel {
	t.Helper()
	res, _ := handleLibraryKey(m, tea.KeyMsg{Type: kt})
	hm, ok := res.(hubModel)
	if !ok {
		t.Fatalf("expected hubModel, got %T", res)
	}
	return hm
}

func TestLibraryTabCycleForward(t *testing.T) {
	m := newLibraryHubModel()
	want := []libraryTab{libTabLaunchVars, libTabVariables, libTabScripts, libTabFiles, libTabModules}
	for i, expected := range want {
		m = sendSpecialKey(t, m, tea.KeyTab)
		if m.libraryTab != expected {
			t.Fatalf("step %d: expected tab %d, got %d", i, expected, m.libraryTab)
		}
		if m.libraryMode != libModeList {
			t.Fatalf("step %d: tab switch should reset to list mode, got %v", i, m.libraryMode)
		}
	}
}

func TestLibraryTabCycleBackward(t *testing.T) {
	m := newLibraryHubModel()
	m = sendSpecialKey(t, m, tea.KeyShiftTab)
	if m.libraryTab != libTabFiles {
		t.Fatalf("shift+tab from modules should land on files, got %v", m.libraryTab)
	}
}

func TestLibraryTabDirectJump(t *testing.T) {
	m := newLibraryHubModel()
	cases := map[string]libraryTab{
		"2": libTabLaunchVars,
		"3": libTabVariables,
		"4": libTabScripts,
		"5": libTabFiles,
		"1": libTabModules,
	}
	for key, expected := range cases {
		m2 := sendKey(t, m, key)
		if m2.libraryTab != expected {
			t.Fatalf("key %q expected tab %d, got %d", key, expected, m2.libraryTab)
		}
	}
}

func TestLibraryTabSwitchSetsLoadingFlagForActiveTab(t *testing.T) {
	tests := []struct {
		name              string
		startTab          libraryTab
		key               tea.KeyMsg
		wantTab           libraryTab
		moduleLoading     bool
		launchVarsLoading bool
		varsLoading       bool
		scriptsLoading    bool
		filesLoading      bool
	}{
		{
			name:              "tab to launch vars",
			startTab:          libTabModules,
			key:               tea.KeyMsg{Type: tea.KeyTab},
			wantTab:           libTabLaunchVars,
			launchVarsLoading: true,
		},
		{
			name:        "tab to variables",
			startTab:    libTabLaunchVars,
			key:         tea.KeyMsg{Type: tea.KeyTab},
			wantTab:     libTabVariables,
			varsLoading: true,
		},
		{
			name:           "tab to scripts",
			startTab:       libTabVariables,
			key:            tea.KeyMsg{Type: tea.KeyTab},
			wantTab:        libTabScripts,
			scriptsLoading: true,
		},
		{
			name:         "shift tab to files",
			startTab:     libTabModules,
			key:          tea.KeyMsg{Type: tea.KeyShiftTab},
			wantTab:      libTabFiles,
			filesLoading: true,
		},
		{
			name:          "direct jump to modules",
			startTab:      libTabFiles,
			key:           tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("1")},
			wantTab:       libTabModules,
			moduleLoading: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newLibraryHubModelWithClient()
			m.libraryTab = tt.startTab

			res, cmd := handleLibraryKey(m, tt.key)
			got, ok := res.(hubModel)
			if !ok {
				t.Fatalf("expected hubModel, got %T", res)
			}
			if cmd == nil {
				t.Fatal("expected fetch command on tab switch")
			}
			if got.libraryTab != tt.wantTab {
				t.Fatalf("expected tab %v, got %v", tt.wantTab, got.libraryTab)
			}
			if got.libraryMode != libModeList {
				t.Fatalf("expected list mode after tab switch, got %v", got.libraryMode)
			}
			if got.moduleLoading != tt.moduleLoading {
				t.Fatalf("moduleLoading = %v, want %v", got.moduleLoading, tt.moduleLoading)
			}
			if got.launchVarsLoading != tt.launchVarsLoading {
				t.Fatalf("launchVarsLoading = %v, want %v", got.launchVarsLoading, tt.launchVarsLoading)
			}
			if got.varsLoading != tt.varsLoading {
				t.Fatalf("varsLoading = %v, want %v", got.varsLoading, tt.varsLoading)
			}
			if got.scriptsLoading != tt.scriptsLoading {
				t.Fatalf("scriptsLoading = %v, want %v", got.scriptsLoading, tt.scriptsLoading)
			}
			if got.filesLoading != tt.filesLoading {
				t.Fatalf("filesLoading = %v, want %v", got.filesLoading, tt.filesLoading)
			}
		})
	}
}

func TestLibraryRenderShowsAllTabsAndActiveHighlight(t *testing.T) {
	m := newLibraryHubModel()
	out := renderLibrary(m)
	for _, label := range []string{"Modules", "Launch Vars", "Variables", "Scripts", "Files"} {
		if !strings.Contains(out, label) {
			t.Errorf("library output missing tab label %q", label)
		}
	}
	if !strings.Contains(out, "[1 Modules]") {
		t.Errorf("active tab should be bracketed, got:\n%s", out)
	}
}

func TestLibraryRenderShowsCLIHintPerTab(t *testing.T) {
	hints := map[libraryTab]string{
		libTabModules:    "revyl module create",
		libTabLaunchVars: "revyl global launch-var list",
		libTabVariables:  "revyl global var set",
		libTabScripts:    "revyl script create",
		libTabFiles:      "revyl file upload",
	}
	for tab, want := range hints {
		m := newLibraryHubModel()
		m.libraryTab = tab
		out := renderLibrary(m)
		if !strings.Contains(out, want) {
			t.Errorf("tab %d: expected CLI hint %q in render, got:\n%s", tab, want, out)
		}
	}
}

func TestLibraryVariablesCreateWizardFlow(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables

	m = sendKey(t, m, "n")
	if m.libraryMode != libModeEditing {
		t.Fatalf("expected editing mode after 'n', got %v", m.libraryMode)
	}
	if !m.varIsCreating {
		t.Fatal("expected varIsCreating to be true for new wizard")
	}
	if m.varNameInput.Value() != "" || m.varValueInput.Value() != "" {
		t.Fatal("create wizard should start with empty inputs")
	}

	for _, r := range "API_KEY" {
		res, _ := handleLibraryKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = res.(hubModel)
	}
	if m.varNameInput.Value() != "API_KEY" {
		t.Fatalf("expected name 'API_KEY', got %q", m.varNameInput.Value())
	}

	m = sendSpecialKey(t, m, tea.KeyTab)
	if m.varEditField != 1 {
		t.Fatalf("expected varEditField=1 after tab, got %d", m.varEditField)
	}

	m = sendSpecialKey(t, m, tea.KeyEsc)
	if m.libraryMode != libModeList {
		t.Fatalf("esc should return to list mode, got %v", m.libraryMode)
	}
}

func TestLibraryVariablesEditPrefillsExistingValues(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m = sendKey(t, m, "e")
	if m.libraryMode != libModeEditing {
		t.Fatalf("expected editing mode, got %v", m.libraryMode)
	}
	if m.varIsCreating {
		t.Fatal("editing existing variable should not set varIsCreating")
	}
	if m.varNameInput.Value() != "API_TOKEN" {
		t.Fatalf("expected name prefilled to 'API_TOKEN', got %q", m.varNameInput.Value())
	}
	if m.varValueInput.Value() != "abc" {
		t.Fatalf("expected value prefilled to 'abc', got %q", m.varValueInput.Value())
	}
}

func TestLibraryVariablesMaskSecrets(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m.varItems[0].IsSecret = true
	out := renderLibrary(m)
	if !strings.Contains(out, variableSecretMask) {
		t.Fatalf("expected masked secret value, got:\n%s", out)
	}
	if strings.Contains(out, "abc") {
		t.Fatalf("expected secret value hidden, got:\n%s", out)
	}
}

func TestLibraryVariablesEditPrefillsSecretMask(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m.varItems[0].IsSecret = true
	m = sendKey(t, m, "e")
	if !m.varIsSecret {
		t.Fatal("expected varIsSecret to be true for existing secret")
	}
	if m.varValueInput.Value() != variableSecretMask {
		t.Fatalf("expected secret mask prefilled, got %q", m.varValueInput.Value())
	}
}

func TestLibraryVariablesToggleSecret(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m = sendKey(t, m, "n")
	if m.varIsSecret {
		t.Fatal("new variable should start non-secret")
	}
	m = sendSpecialKey(t, m, tea.KeyCtrlS)
	if !m.varIsSecret {
		t.Fatal("expected ctrl+s to toggle secret on")
	}
}

func TestLibraryVariablesAllowsTypingLowercaseSInInputs(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m = sendKey(t, m, "n")

	m = sendKey(t, m, "s")
	if m.varNameInput.Value() != "s" {
		t.Fatalf("expected name input to receive 's', got %q", m.varNameInput.Value())
	}
	if m.varIsSecret {
		t.Fatal("typing s in name input should not toggle secret")
	}

	m = sendSpecialKey(t, m, tea.KeyTab)
	m = sendKey(t, m, "s")
	if m.varValueInput.Value() != "s" {
		t.Fatalf("expected value input to receive 's', got %q", m.varValueInput.Value())
	}
	if m.varIsSecret {
		t.Fatal("typing s in value input should not toggle secret")
	}
}

func TestLibraryVariablesToggleExistingSecretClearsMaskWhenConvertingToPlaintext(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m.varItems[0].IsSecret = true
	m = sendKey(t, m, "e")
	if m.varValueInput.Value() != variableSecretMask {
		t.Fatalf("expected initial secret mask, got %q", m.varValueInput.Value())
	}

	m = sendSpecialKey(t, m, tea.KeyCtrlS)
	if m.varIsSecret {
		t.Fatal("expected secret toggle off")
	}
	if m.varValueInput.Value() != "" {
		t.Fatalf("expected value cleared when converting secret to plaintext, got %q", m.varValueInput.Value())
	}
}

func TestLibraryVariablesSaveBlocksSecretToPlaintextWithoutReplacement(t *testing.T) {
	m := newLibraryHubModelWithClient()
	m.libraryTab = libTabVariables
	m.varItems[0].IsSecret = true
	m = sendKey(t, m, "e")

	m.varIsSecret = false
	m.varValueInput.SetValue(variableSecretMask)

	res, cmd := handleLibraryVariablesEditKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	got := res.(hubModel)
	if cmd != nil {
		t.Fatal("expected no save command when converting secret to plaintext without a replacement value")
	}
	if got.libraryMode != libModeEditing {
		t.Fatalf("expected to remain in editing mode, got %v", got.libraryMode)
	}
}

func TestLibraryLaunchVarsEditPrefillsExistingValues(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabLaunchVars
	m = sendKey(t, m, "e")
	if m.libraryMode != libModeEditing {
		t.Fatalf("expected editing mode, got %v", m.libraryMode)
	}
	if m.launchVarIsCreating {
		t.Fatal("editing existing launch variable should not set launchVarIsCreating")
	}
	if m.launchVarKeyInput.Value() != "API_URL" {
		t.Fatalf("expected key prefilled to API_URL, got %q", m.launchVarKeyInput.Value())
	}
	if m.launchVarValueInput.Value() != "https://staging.example.com" {
		t.Fatalf("expected value prefilled, got %q", m.launchVarValueInput.Value())
	}
	if m.launchVarDescriptionInput.Value() != "shared endpoint" {
		t.Fatalf("expected description prefilled, got %q", m.launchVarDescriptionInput.Value())
	}
}

func TestLibraryLaunchVarsEditPrefillsSecretMask(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabLaunchVars
	m.launchVarItems[0].IsSecret = true
	m.launchVarItems[0].Value = ""
	m = sendKey(t, m, "e")

	if !m.launchVarIsSecret {
		t.Fatal("expected launchVarIsSecret to be true for existing secret")
	}
	if m.launchVarValueInput.Value() != variableSecretMask {
		t.Fatalf("expected secret mask prefilled, got %q", m.launchVarValueInput.Value())
	}
}

func TestLibraryLaunchVarsToggleSecret(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabLaunchVars
	m = sendKey(t, m, "n")
	if m.launchVarIsSecret {
		t.Fatal("new launch variable should start non-secret")
	}

	m = sendSpecialKey(t, m, tea.KeyCtrlS)
	if !m.launchVarIsSecret {
		t.Fatal("expected ctrl+s to toggle secret on")
	}
}

func TestLibraryLaunchVarsAllowsTypingLowercaseSInInputs(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabLaunchVars
	m = sendKey(t, m, "n")

	m = sendKey(t, m, "s")
	if m.launchVarKeyInput.Value() != "s" {
		t.Fatalf("expected key input to receive 's', got %q", m.launchVarKeyInput.Value())
	}
	if m.launchVarIsSecret {
		t.Fatal("typing s in key input should not toggle secret")
	}

	m = sendSpecialKey(t, m, tea.KeyTab)
	m = sendKey(t, m, "s")
	if m.launchVarValueInput.Value() != "s" {
		t.Fatalf("expected value input to receive 's', got %q", m.launchVarValueInput.Value())
	}
	if m.launchVarIsSecret {
		t.Fatal("typing s in value input should not toggle secret")
	}

	m = sendSpecialKey(t, m, tea.KeyTab)
	m = sendKey(t, m, "s")
	if m.launchVarDescriptionInput.Value() != "s" {
		t.Fatalf("expected description input to receive 's', got %q", m.launchVarDescriptionInput.Value())
	}
	if m.launchVarIsSecret {
		t.Fatal("typing s in description input should not toggle secret")
	}
}

func TestLibraryLaunchVarsToggleExistingSecretRequiresReplacement(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabLaunchVars
	m.launchVarItems[0].IsSecret = true
	m.launchVarItems[0].Value = ""
	m = sendKey(t, m, "e")

	m = sendSpecialKey(t, m, tea.KeyCtrlS)
	if m.launchVarIsSecret {
		t.Fatal("expected secret toggle off")
	}
	if m.launchVarValueInput.Value() != "" {
		t.Fatalf("expected value cleared when converting secret to plaintext, got %q", m.launchVarValueInput.Value())
	}
}

func TestLibraryLaunchVarsSaveBlocksSecretToPlaintextWithoutReplacement(t *testing.T) {
	m := newLibraryHubModelWithClient()
	m.libraryTab = libTabLaunchVars
	m.launchVarItems[0].IsSecret = true
	m.launchVarItems[0].Value = ""
	m = sendKey(t, m, "e")

	m.launchVarIsSecret = false
	m.launchVarValueInput.SetValue(variableSecretMask)

	res, cmd := handleLibraryLaunchVarsEditKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	got := res.(hubModel)
	if cmd != nil {
		t.Fatal("expected no save command when converting secret to plaintext without a replacement value")
	}
	if got.libraryMode != libModeEditing {
		t.Fatalf("expected to remain in editing mode, got %v", got.libraryMode)
	}
}

func TestSaveLaunchVarCmdSendsSecrecy(t *testing.T) {
	replacement := "replacement"
	tests := []struct {
		name      string
		id        string
		method    string
		path      string
		value     *string
		isSecret  bool
		wantValue bool
	}{
		{
			name:      "create secret",
			method:    http.MethodPost,
			path:      "/api/v1/variables/org_launch_env",
			value:     &replacement,
			isSecret:  true,
			wantValue: true,
		},
		{
			name:      "preserve secret",
			id:        "lv1",
			method:    http.MethodPut,
			path:      "/api/v1/variables/org_launch_env/lv1",
			isSecret:  true,
			wantValue: false,
		},
		{
			name:      "demote with replacement",
			id:        "lv1",
			method:    http.MethodPut,
			path:      "/api/v1/variables/org_launch_env/lv1",
			value:     &replacement,
			isSecret:  false,
			wantValue: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tt.method {
					t.Errorf("method = %s, want %s", r.Method, tt.method)
				}
				if r.URL.Path != tt.path {
					t.Errorf("path = %s, want %s", r.URL.Path, tt.path)
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode request body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]any{
					"message": "ok",
					"result": map[string]any{
						"id":        "lv1",
						"key":       "API_TOKEN",
						"is_secret": tt.isSecret,
					},
				}); err != nil {
					t.Errorf("encode response body: %v", err)
				}
			}))
			defer server.Close()

			msg := saveLaunchVarCmd(
				api.NewClientWithBaseURL("test-key", server.URL),
				tt.id,
				"API_TOKEN",
				tt.value,
				"credential",
				tt.isSecret,
			)()
			saved, ok := msg.(LaunchVarSavedMsg)
			if !ok {
				t.Fatalf("expected LaunchVarSavedMsg, got %T", msg)
			}
			if saved.Err != nil {
				t.Fatalf("save launch variable: %v", saved.Err)
			}
			if got := body["is_secret"]; got != tt.isSecret {
				t.Errorf("is_secret = %v, want %v", got, tt.isSecret)
			}
			_, hasValue := body["value"]
			if hasValue != tt.wantValue {
				t.Errorf("value present = %v, want %v", hasValue, tt.wantValue)
			}
		})
	}
}

func TestLibraryLaunchVarsShowPlaintextAndKeepSecretsMasked(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabLaunchVars
	out := renderLibrary(m)
	if !strings.Contains(out, "https://staging") {
		t.Fatalf("expected visible non-secret value, got:\n%s", out)
	}
	if !strings.Contains(out, "********") {
		t.Fatalf("expected secret value mask, got:\n%s", out)
	}
}

func TestLibraryDeleteConfirmRequiresExplicitYes(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m = sendKey(t, m, "d")
	if m.libraryMode != libModeConfirmDelete {
		t.Fatalf("expected confirm mode after 'd', got %v", m.libraryMode)
	}
	m = sendKey(t, m, "n")
	if m.libraryMode != libModeList {
		t.Fatalf("'n' should cancel back to list, got %v", m.libraryMode)
	}
}

func TestLibraryVariableDeletedMsgReturnsToListMode(t *testing.T) {
	m := newLibraryHubModelWithClient()
	m.libraryTab = libTabVariables
	m.libraryMode = libModeEditing
	m.selectedVar = &m.varItems[0]

	res, cmd := m.Update(VariableDeletedMsg{})
	got, ok := res.(hubModel)
	if !ok {
		t.Fatalf("expected hubModel, got %T", res)
	}
	if cmd == nil {
		t.Fatal("expected refetch command after variable delete")
	}
	if got.libraryMode != libModeList {
		t.Fatalf("expected list mode after VariableDeletedMsg, got %v", got.libraryMode)
	}
	if got.selectedVar != nil {
		t.Fatalf("expected selectedVar cleared after VariableDeletedMsg, got %+v", got.selectedVar)
	}
}

func TestLibraryScriptsEditOpensNameField(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabScripts
	m = sendKey(t, m, "e")
	if m.libraryMode != libModeEditing {
		t.Fatalf("expected editing mode after 'e', got %v", m.libraryMode)
	}
	if m.selectedScript == nil || m.selectedScript.ID != "s1" {
		t.Fatalf("expected selectedScript=s1, got %+v", m.selectedScript)
	}
	if m.scriptEditNameInput.Value() != "parse_otp" {
		t.Fatalf("expected name prefilled, got %q", m.scriptEditNameInput.Value())
	}
	if m.scriptEditDescInput.Value() != "decode SMS" {
		t.Fatalf("expected description prefilled, got %q", m.scriptEditDescInput.Value())
	}
}

func TestLibraryFilesEditOpensDescriptionField(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabFiles
	m.fileItems[0].Description = "TLS cert"
	m = sendKey(t, m, "e")
	if m.libraryMode != libModeEditing {
		t.Fatalf("expected editing mode, got %v", m.libraryMode)
	}
	if m.fileEditDescInput.Value() != "TLS cert" {
		t.Fatalf("expected description prefilled, got %q", m.fileEditDescInput.Value())
	}
}

func TestLibraryEscapeFromListReturnsToDashboard(t *testing.T) {
	m := newLibraryHubModel()
	m = sendSpecialKey(t, m, tea.KeyEsc)
	if m.currentView != viewDashboard {
		t.Fatalf("esc from library list should return to dashboard, got %v", m.currentView)
	}
}

func TestLibraryFormatFileSize(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{2048, "2.0 KB"},
		{5 * 1024 * 1024, "5.0 MB"},
		{2 * 1024 * 1024 * 1024, "2.0 GB"},
	}
	for _, c := range cases {
		got := formatLibraryFileSize(c.in)
		if got != c.want {
			t.Errorf("formatLibraryFileSize(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLibraryMessageHandlersPopulateSlices(t *testing.T) {
	m := newHubModel("dev", false)
	m.currentView = viewLibrary

	res, _ := m.Update(ScriptListMsg{Scripts: []ScriptItem{{ID: "s1", Name: "x"}}})
	m = res.(hubModel)
	if len(m.scriptItems) != 1 || m.scriptItems[0].Name != "x" {
		t.Fatalf("ScriptListMsg should populate scriptItems, got %+v", m.scriptItems)
	}

	res, _ = m.Update(FileListMsg{Files: []FileItem{{ID: "f1", Filename: "a"}}})
	m = res.(hubModel)
	if len(m.fileItems) != 1 || m.fileItems[0].Filename != "a" {
		t.Fatalf("FileListMsg should populate fileItems, got %+v", m.fileItems)
	}

	res, _ = m.Update(VariableListMsg{Variables: []VariableItem{{ID: "v1", Name: "K", Value: "V"}}})
	m = res.(hubModel)
	if len(m.varItems) != 1 || m.varItems[0].Name != "K" {
		t.Fatalf("VariableListMsg should populate varItems, got %+v", m.varItems)
	}

	res, _ = m.Update(LaunchVarListMsg{LaunchVars: []LaunchVarItem{{ID: "lv1", Key: "API_URL", Value: "x"}}})
	m = res.(hubModel)
	if len(m.launchVarItems) != 1 || m.launchVarItems[0].Key != "API_URL" {
		t.Fatalf("LaunchVarListMsg should populate launchVarItems, got %+v", m.launchVarItems)
	}
}

func TestLibraryModuleDetailMsgRoutesToLibraryMode(t *testing.T) {
	m := newHubModel("dev", false)
	m.currentView = viewLibrary
	m.libraryTab = libTabModules
	m.libraryMode = libModeList
	res, _ := m.Update(ModuleDetailMsg{Module: &ModuleItem{ID: "m1", Name: "x"}})
	m = res.(hubModel)
	if m.libraryMode != libModeDetail {
		t.Fatalf("ModuleDetailMsg in library should set libModeDetail, got %v", m.libraryMode)
	}
	if m.currentView != viewLibrary {
		t.Fatalf("currentView should remain viewLibrary, got %v", m.currentView)
	}
}

func TestLibraryVariablesSecretMasksTypedValue(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m = sendKey(t, m, "n")
	m = sendSpecialKey(t, m, tea.KeyTab)
	m = sendSpecialKey(t, m, tea.KeyCtrlS)
	for _, r := range "hunter2" {
		m = sendKey(t, m, string(r))
	}

	if m.varValueInput.Value() != "hunter2" {
		t.Fatalf("expected value input to hold the typed value, got %q", m.varValueInput.Value())
	}
	if strings.Contains(m.varValueInput.View(), "hunter2") {
		t.Fatal("secret value should not render in plain text")
	}

	m = sendSpecialKey(t, m, tea.KeyCtrlS)
	if !strings.Contains(m.varValueInput.View(), "hunter2") {
		t.Fatal("value should render in plain text once secret is turned off")
	}
}

func TestLibraryVariablesEditExistingSecretMasksValue(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m.varItems[0].IsSecret = true
	m = sendKey(t, m, "e")
	if m.varValueInput.EchoMode != textinput.EchoPassword {
		t.Fatal("expected an existing secret's value input to be masked")
	}

	m = sendSpecialKey(t, m, tea.KeyEsc)
	m.varItems[0].IsSecret = false
	m = sendKey(t, m, "e")
	if m.varValueInput.EchoMode != textinput.EchoNormal {
		t.Fatal("expected a plain variable's value input to be unmasked")
	}
}

func TestLibraryLaunchVarsSecretMasksTypedValue(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabLaunchVars
	m = sendKey(t, m, "n")
	m = sendSpecialKey(t, m, tea.KeyTab)
	m = sendSpecialKey(t, m, tea.KeyCtrlS)
	for _, r := range "hunter2" {
		m = sendKey(t, m, string(r))
	}

	if m.launchVarValueInput.Value() != "hunter2" {
		t.Fatalf("expected value input to hold the typed value, got %q", m.launchVarValueInput.Value())
	}
	if strings.Contains(m.launchVarValueInput.View(), "hunter2") {
		t.Fatal("secret value should not render in plain text")
	}

	m = sendSpecialKey(t, m, tea.KeyCtrlS)
	if !strings.Contains(m.launchVarValueInput.View(), "hunter2") {
		t.Fatal("value should render in plain text once secret is turned off")
	}
}

func TestLibraryLaunchVarsEditExistingSecretMasksValue(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabLaunchVars
	m.launchVarItems[0].IsSecret = true
	m.launchVarItems[0].Value = ""
	m = sendKey(t, m, "e")
	if m.launchVarValueInput.EchoMode != textinput.EchoPassword {
		t.Fatal("expected an existing secret's value input to be masked")
	}
}

func TestLibraryVariablesTypingReplacesSecretPlaceholder(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m.varItems[0].IsSecret = true
	m = sendKey(t, m, "e")
	m = sendSpecialKey(t, m, tea.KeyTab)
	for _, r := range "new" {
		m = sendKey(t, m, string(r))
	}
	if m.varValueInput.Value() != "new" {
		t.Fatalf("expected typing to replace the secret placeholder, got %q", m.varValueInput.Value())
	}
}

func TestLibraryLaunchVarsBackspaceClearsSecretPlaceholder(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabLaunchVars
	m.launchVarItems[0].IsSecret = true
	m.launchVarItems[0].Value = ""
	m = sendKey(t, m, "e")
	m = sendSpecialKey(t, m, tea.KeyTab)
	m = sendSpecialKey(t, m, tea.KeyBackspace)
	if m.launchVarValueInput.Value() != "" {
		t.Fatalf("expected backspace to clear the secret placeholder, got %q", m.launchVarValueInput.Value())
	}
	m = sendKey(t, m, "s")
	if m.launchVarValueInput.Value() != "s" {
		t.Fatalf("expected the value input to hold the typed value, got %q", m.launchVarValueInput.Value())
	}
}
func TestLibraryVariablesCtrlHClearsSecretPlaceholder(t *testing.T) {
	m := newLibraryHubModel()
	m.libraryTab = libTabVariables
	m.varItems[0].IsSecret = true
	m = sendKey(t, m, "e")
	m = sendSpecialKey(t, m, tea.KeyTab)
	m = sendSpecialKey(t, m, tea.KeyCtrlH)
	if m.varValueInput.Value() != "" {
		t.Fatalf("expected ctrl+h to clear the secret placeholder, got %q", m.varValueInput.Value())
	}
}
