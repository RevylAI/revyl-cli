package main

import "testing"

func TestValidateLiveNetworkPlatformAcceptsEveryPlatformThatServesRequests(t *testing.T) {
	t.Parallel()

	for _, platform := range []string{"ios", "android", "web", "Android"} {
		if err := validateLiveNetworkPlatform(platform); err != nil {
			t.Fatalf("validateLiveNetworkPlatform(%s) error = %v, want nil", platform, err)
		}
	}

	err := validateLiveNetworkPlatform("macos")
	if err == nil {
		t.Fatal("validateLiveNetworkPlatform(macos) error = nil, want non-nil")
	}
	if got := err.Error(); got != "live network requests are supported only for iOS, Android, and Web sessions (got macos)" {
		t.Fatalf("validateLiveNetworkPlatform(macos) = %q", got)
	}
}
