package orgchoice

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTransport_ServerThatIgnoresTheChosenOrganization_NeverReceivesAWrite(t *testing.T) {
	const wanted, other = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	Choose(Organization{ID: wanted})
	t.Cleanup(Forget)
	for _, actedIn := range []string{"", other} {
		received := []string{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received = append(received, r.Method+" "+r.Header.Get(Header))
			if actedIn != "" {
				w.Header().Set(Header, actedIn)
			}
		}))
		t.Cleanup(server.Close)
		request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/v1/tests/create", strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer key")

		_, err := (&http.Client{Transport: Transport(nil, server.URL)}).Do(request)

		var mismatch *MismatchError
		if !errors.As(err, &mismatch) || mismatch.ActedIn != actedIn {
			t.Fatalf("acted in %q: error = %v, want a MismatchError naming it", actedIn, err)
		}
		if len(received) != 1 || received[0] != "GET "+wanted {
			t.Fatalf("acted in %q: server received %q, want only the identity check", actedIn, received)
		}
	}
}
