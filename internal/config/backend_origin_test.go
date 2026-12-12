package config

import "testing"

func TestBackendOriginComparesSpellingsOfOneBackendEqual(t *testing.T) {
	cases := map[string]string{
		"https://backend.revyl.ai":                "https://backend.revyl.ai",
		"HTTPS://Backend.Revyl.AI:443/api/v1":     "https://backend.revyl.ai",
		"http://localhost:80":                     "http://localhost",
		"http://127.0.0.1:8000/":                  "http://127.0.0.1:8000",
		"http://[::1]:8000":                       "http://[::1]:8000",
		"http://[::1]":                            "http://[::1]",
		"https://person:secret@backend.test:8443": "https://backend.test:8443",
	}
	for backendURL, want := range cases {
		got, err := BackendOrigin(backendURL)
		if err != nil || got != want {
			t.Errorf("BackendOrigin(%q) = %q, %v; want %q", backendURL, got, err, want)
		}
	}
	for _, backendURL := range []string{"", "backend.revyl.ai", "https://", "://secret@x"} {
		if _, err := BackendOrigin(backendURL); err == nil {
			t.Errorf("BackendOrigin(%q) succeeded, want an error", backendURL)
		}
	}
}
