package devicesession

import (
	"strings"
	"testing"
)

func TestResolveDeviceTypeText(t *testing.T) {
	t.Setenv("TYPE_TEST_INPUT", "synthetic-value")
	t.Setenv("EMPTY_TYPE_TEST_INPUT", "")
	for _, tc := range []struct {
		name, text, envName, want string
		wantErr                   bool
	}{
		{name: "inline", text: "inline", want: "inline"},
		{name: "environment", envName: "TYPE_TEST_INPUT", want: "synthetic-value"},
		{name: "missing input", wantErr: true},
		{name: "exclusive inputs", text: "synthetic-value", envName: "TYPE_TEST_INPUT", wantErr: true},
		{name: "empty variable", envName: "EMPTY_TYPE_TEST_INPUT", wantErr: true},
		{name: "invalid name", envName: "synthetic-value=not-a-name", wantErr: true},
		{name: "oversized name", envName: strings.Repeat("A", 129), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, err := ResolveDeviceTypeText(tc.text, tc.envName)
			if (err != nil) != tc.wantErr || text != tc.want {
				t.Fatalf("resolution failed for case %s", tc.name)
			}
			if err != nil && strings.Contains(err.Error(), "synthetic-value") {
				t.Fatal("validation error echoed input")
			}
		})
	}
}
