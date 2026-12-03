package devicesession

import (
	"strings"
	"testing"
)

func TestParseDevicePermissionAssignments(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		want    map[string]string
		wantErr string
	}{
		{"group names", []string{"location=allow", "motion=ALLOW"}, map[string]string{"location": "allow", "motion": "allow"}, ""},
		{"android permission", []string{"android.permission.CAMERA=deny"}, map[string]string{"android.permission.CAMERA": "deny"}, ""},
		{"reset", []string{"photos=unset"}, map[string]string{"photos": "unset"}, ""},
		{"none", nil, nil, "at least one permission"},
		{"missing value", []string{"location"}, nil, "must be name=value"},
		{"empty value", []string{"location="}, nil, "must be name=value"},
		{"unknown name", []string{"gps=allow"}, nil, "unknown permission \"gps\""},
		{"unknown value", []string{"location=always"}, nil, "use allow, deny, unset"},
		{"repeated", []string{"location=allow", "location=deny"}, nil, "more than once"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseDevicePermissionAssignments(tc.args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for name, value := range tc.want {
				if got[name] != value {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestValidateDevicePermissionsForPlatform(t *testing.T) {
	cases := []struct {
		name        string
		platform    string
		permissions map[string]string
		wantErr     string
	}{
		{"ios grantable", "ios", map[string]string{"location": "allow", "motion": "allow"}, ""},
		{"ios notifications", "ios", map[string]string{"location": "allow", "notifications": "allow"}, "cannot pre-grant notifications"},
		{"ios tracking", "ios", map[string]string{"userTracking": "allow"}, "App Tracking Transparency"},
		{"ios android name", "ios", map[string]string{"android.permission.CAMERA": "allow"}, "is an Android permission"},
		{"ios all", "ios", map[string]string{"all": "allow"}, ""},
		{"ios microphone allow", "ios", map[string]string{"microphone": "allow"}, ""},
		{"ios microphone deny", "ios", map[string]string{"microphone": "deny"}, "cannot set microphone=deny: Revyl's audio injection grants the iOS microphone on every app launch"},
		{"ios microphone unset", "ios", map[string]string{"microphone": "unset"}, "cannot set microphone=unset"},
		{"ios all deny", "ios", map[string]string{"all": "deny"}, "cannot set all=deny"},
		{"ios all unset", "ios", map[string]string{"all": "unset"}, "all includes microphone"},
		{"android microphone deny", "android", map[string]string{"microphone": "deny"}, ""},
		{"ios android-only group", "ios", map[string]string{"bluetooth": "allow"}, "iOS simulators cannot set bluetooth"},
		{"android notifications", "android", map[string]string{"notifications": "allow"}, ""},
		{"android qualified name", "android", map[string]string{"android.permission.CAMERA": "allow", "all": "deny"}, ""},
		{"android ios-only group", "android", map[string]string{"motion": "allow"}, "Android sessions cannot set motion"},
		{"web", "web", map[string]string{"location": "allow"}, "only on iOS and Android"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateDevicePermissionsForPlatform(tc.platform, tc.permissions)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
