package skillguide

import "testing"

func TestParseCallerReturnsBoundedGuideAndVersion(t *testing.T) {
	cases := []struct {
		value       string
		wantGuide   Guide
		wantVersion string
	}{
		{"", "", ""},
		{"  ", "", ""},
		{"skill:revyl-cli/dev-loop@1.0.0", DevLoop, "1.0.0"},
		{" skill:revyl-cli/router@2 ", Router, "2"},
		{"skill:revyl-cli/auth-bypass@1.0.0", AuthBypass, "1.0.0"},
		{"skill:revyl-cli/revyl-cli-dev-loop@1.0.0", Invalid, ""},
		{"skill:revyl-cli/unknown@1.0.0", Invalid, ""},
		{"skill:revyl-cli/dev-loop", Invalid, ""},
		{"skill:revyl-cli/dev-loop@123456789012345678901", Invalid, ""},
		{"skill:other/dev-loop@1", Invalid, ""},
		{"my secret token", Invalid, ""},
		{"skill:revyl-cli/dev-loop@1.0.0\nextra", Invalid, ""},
	}
	for _, tc := range cases {
		guide, version := ParseCaller(tc.value)
		if guide != tc.wantGuide || version != tc.wantVersion {
			t.Errorf("ParseCaller(%q) = %q, %q; want %q, %q", tc.value, guide, version, tc.wantGuide, tc.wantVersion)
		}
	}
}

func TestLookupResolvesGuideAndPackageNames(t *testing.T) {
	for _, name := range []string{"dev-loop", "revyl-cli-dev-loop", " dev-loop "} {
		info, ok := Lookup(name)
		if !ok || info.Guide != DevLoop || info.ReferencePath() != "references/dev-loop.md" {
			t.Errorf("Lookup(%q) = %+v, %v", name, info, ok)
		}
	}
	info, ok := Lookup("auth-bypass")
	if !ok || !info.ExplicitOnly || info.ReferencePath() != "" {
		t.Errorf("auth-bypass must be explicit-only without a router reference: %+v", info)
	}
	if _, ok := Lookup("revyl-cli"); ok {
		t.Error("the router package is not a guide")
	}
	if !InRouter("revyl-cli-atlas") || InRouter("revyl-cli-atlas-review") || InRouter("revyl-mcp-create") {
		t.Error("InRouter must cover exactly the model-invocable leaves")
	}
}
