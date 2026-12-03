package devicesession

import "encoding/json"

type NextStep struct {
	Tool   string `json:"tool"`
	Params string `json:"params,omitempty"`
	Reason string `json:"reason"`
}

type DiagnosticCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	Fix    string `json:"fix,omitempty"`
}

type DeviceDoctorOutput struct {
	Checks           []DiagnosticCheck `json:"checks"`
	AllPassed        bool              `json:"all_passed"`
	TroubleshootTips []string          `json:"troubleshoot_tips,omitempty"`
	Error            string            `json:"error,omitempty"`
	NextSteps        []NextStep        `json:"next_steps,omitempty"`
}

type DeviceStateListOutput struct {
	Success      bool                     `json:"success"`
	Platform     string                   `json:"platform,omitempty"`
	UserDefaults []map[string]interface{} `json:"userdefaults,omitempty"`
	SQLite       []map[string]interface{} `json:"sqlite,omitempty"`
	Errors       []string                 `json:"errors,omitempty"`
	Error        string                   `json:"error,omitempty"`
}

type DeviceStateSnapshotOutput struct {
	Success    bool                   `json:"success"`
	Platform   string                 `json:"platform,omitempty"`
	SnapshotID string                 `json:"snapshot_id,omitempty"`
	Line       map[string]interface{} `json:"line,omitempty"`
	Error      string                 `json:"error,omitempty"`
}

type DeviceStateDiffOutput struct {
	Success        bool                              `json:"success"`
	Platform       string                            `json:"platform,omitempty"`
	FromSnapshotID string                            `json:"from_snapshot_id,omitempty"`
	ToCursor       string                            `json:"to_cursor,omitempty"`
	UserDefaults   map[string]map[string]interface{} `json:"userdefaults,omitempty"`
	SQLite         map[string]map[string]interface{} `json:"sqlite,omitempty"`
	Error          string                            `json:"error,omitempty"`
}

type DeviceStateQueryOutput struct {
	Success   bool            `json:"success"`
	Platform  string          `json:"platform,omitempty"`
	Error     string          `json:"error,omitempty"`
	Value     json.RawMessage `json:"value,omitempty"`
	Found     *bool           `json:"found,omitempty"`
	Cols      []string        `json:"cols,omitempty"`
	Rows      [][]interface{} `json:"rows,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
}
