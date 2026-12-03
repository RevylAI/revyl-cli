package runinspect

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBuildSummaryListsNoRuntimeCheckerFindingsAsAnEmptyArray(t *testing.T) {
	summary := BuildSummary(&Report{TaskID: "task-1"}, nil)

	data, err := json.Marshal(summary)

	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	if !strings.Contains(string(data), `"runtime_checker_findings":[]`) {
		t.Fatalf("summary JSON = %s, want runtime_checker_findings as an empty array", data)
	}
}

func TestBuildSummaryListsNoStepsOrIdentityHighlightsAsEmptyArrays(t *testing.T) {
	summary := BuildSummary(&Report{TaskID: "task-1"}, nil)

	data, err := json.Marshal(summary)

	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	for _, want := range []string{`"steps":[]`, `"identity_highlights":[]`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("summary JSON = %s, want %s", data, want)
		}
	}
}

func TestSQLiteTableSnapshotKeepsAnEmptyTableAndOmitsColumnsForAnError(t *testing.T) {
	var empty, failed SQLiteTableSnapshot
	if err := json.Unmarshal([]byte(`{"count":0,"cols":["id"],"rows":[]}`), &empty); err != nil {
		t.Fatalf("decode empty table: %v", err)
	}
	if err := json.Unmarshal([]byte(`{"error":"locked"}`), &failed); err != nil {
		t.Fatalf("decode failed table: %v", err)
	}

	emptyJSON, _ := json.Marshal(empty)
	failedJSON, _ := json.Marshal(failed)

	if !strings.Contains(string(emptyJSON), `"rows":[]`) {
		t.Errorf("empty table JSON = %s, want rows as an empty array", emptyJSON)
	}
	if strings.Contains(string(failedJSON), `"rows"`) || strings.Contains(string(failedJSON), `"cols"`) {
		t.Errorf("failed table JSON = %s, want no rows or cols", failedJSON)
	}
}
