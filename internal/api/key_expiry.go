package api

import (
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// KeyExpiresAtHeader is set by the backend on responses to an API key that
// expires within 14 days, as an RFC 3339 timestamp.
const KeyExpiresAtHeader = "X-Revyl-Key-Expires-At"

var (
	keyExpiryWarner atomic.Pointer[func(expiresAt time.Time)]
	keyExpiryWarned atomic.Bool
)

// SetKeyExpiryWarner registers the function called the first time a response
// in this process reports that the API key expires soon.
func SetKeyExpiryWarner(warn func(expiresAt time.Time)) {
	keyExpiryWarner.Store(&warn)
}

func warnOnceWhenKeyExpiresSoon(resp *http.Response) {
	if resp == nil {
		return
	}
	announced := strings.TrimSpace(resp.Header.Get(KeyExpiresAtHeader))
	if announced == "" {
		return
	}
	expiresAt, err := time.Parse(time.RFC3339, announced)
	if err != nil {
		return
	}
	warn := keyExpiryWarner.Load()
	if warn == nil || *warn == nil || !keyExpiryWarned.CompareAndSwap(false, true) {
		return
	}
	(*warn)(expiresAt)
}

func observeResponseHeaders(resp *http.Response) {
	recordUpcomingMinimumVersion(resp)
	warnOnceWhenKeyExpiresSoon(resp)
	warnOnceWhenComputerOperationsRunLow(resp)
}
