package app

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"
)

// intake's refusal statuses must come back to the caller as they were, on both
// guards. Until the SDKs' two guards were exercised by a route that calls the
// second one, a guard could drop intake's status for releases without a test
// going red, and "a pass/fail count over these apps cannot see a code path
// nothing calls". /whoami is that route, so these tests pin both.

var refusals = []struct {
	name   string
	status int
	body   string
	want   string // what the caller's error message must contain
}{
	{"401 credential rejected", 401, `{"error":"invalid_credentials"}`, "invalid_credentials"},
	{"403 refused", 403, `{"error":"access_denied"}`, "access_denied"},
	{"404 unknown endpoint", 404, `{"error":"missing_target_endpoint"}`, "missing_target_endpoint"},
	{"429 throttled", 429, `{"error":"rate_limited"}`, "rate_limited"},
	{"500 intake error", 500, `{"error":"boom"}`, "boom"},
	{"502 from a proxy, with an HTML body", 502, `<html>Bad Gateway</html>`, "Bad Gateway"},
}

func TestWhoamiPassesIntakesRefusalStatusThrough(t *testing.T) {
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			in := newIntake(t)
			in.refuseWith(tc.status, tc.body)
			a := startApp(t, in)

			got := a.get(t, "/whoami")

			if got.Status != tc.status {
				t.Fatalf("status = %d, want %d: %s", got.Status, tc.status, got.Raw)
			}
			msg, _ := got.json(t)["error"].(string)
			if !strings.HasPrefix(msg, "Authentication failed: ") || !strings.Contains(msg, tc.want) {
				t.Errorf("error = %q, want it to say the authentication failed and carry %q", msg, tc.want)
			}
			if ct := got.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q, want JSON", ct)
			}
		})
	}
}

func TestTheAuthorizeGuardAgreesWithTheAuthenticateGuard(t *testing.T) {
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			in := newIntake(t)
			in.refuseWith(tc.status, tc.body)
			a := startApp(t, in)

			authenticated := a.get(t, "/whoami")
			authorized := a.get(t, "/books")

			if authenticated.Status != tc.status || authorized.Status != tc.status {
				t.Errorf("whoami = %d, books = %d, both want %d", authenticated.Status, authorized.Status, tc.status)
			}
			if msg, _ := authorized.json(t)["error"].(string); !strings.HasPrefix(msg, "Authorization failed: ") {
				t.Errorf("books error = %q, want an authorization failure", msg)
			}
		})
	}
}

func TestAnUnreachableIntakeIs503OnBothGuards(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)
	in.Close() // the SDK was configured with this address; now nothing listens

	for _, path := range []string{"/whoami", "/books"} {
		got := a.get(t, path)
		if got.Status != 503 {
			t.Errorf("%s with intake unreachable: status = %d, want 503: %s", path, got.Status, got.Raw)
		}
	}
}

func TestAGrantedWhoamiNamesTheApplication(t *testing.T) {
	a := startApp(t, newIntake(t))

	got := a.get(t, "/whoami")

	if got.Status != 200 {
		t.Fatalf("status = %d: %s", got.Status, got.Raw)
	}
	want := `{"application":"epb-test-go","authenticated":true}`
	if compact(t, got.Raw) != want {
		t.Errorf("body = %s, want %s", got.Raw, want)
	}
}

func TestWhoamiAsksIntakeAboutThePathItIsRegisteredUnder(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)
	callerAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("caller:s3cret"))

	a.do(t, request{Method: "GET", Path: "/whoami", Headers: map[string]string{"Authorization": callerAuth}})

	calls := in.callsTo("/api/authorize")
	if len(calls) != 1 {
		t.Fatalf("intake saw %d authorize calls, want 1", len(calls))
	}
	body := calls[0].Body
	// A route intake was never told about answers missing_target_endpoint, so
	// the path asked about and the path registered are one fact.
	if body["path"] != "/whoami" || body["http_method"] != "GET" {
		t.Errorf("asked about %v %v, want GET /whoami", body["http_method"], body["path"])
	}
	if body["client_auth"] != callerAuth {
		t.Errorf("client_auth = %v, want the caller's header verbatim", body["client_auth"])
	}
	if body["application"] != "epb-test-go" {
		t.Errorf("application = %v", body["application"])
	}
	wantProvider := "Basic " + base64.StdEncoding.EncodeToString([]byte(testClientID+":"+testClientSecret))
	if got := calls[0].Header.Get("Authorization"); got != wantProvider {
		t.Errorf("the call to intake carried %q, want the application's own credential", got)
	}
}

// Authentication is never cached, and a cache that served the second call
// would hide a credential intake has since revoked.
func TestEveryWhoamiAsksIntakeAgain(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in, func(c *Config) { ttl := 5 * time.Minute; c.CacheTTL = &ttl })
	same := map[string]string{"Authorization": "Basic Zm9vOmJhcg=="}

	a.do(t, request{Method: http.MethodGet, Path: "/whoami", Headers: same})
	a.do(t, request{Method: http.MethodGet, Path: "/whoami", Headers: same})

	if n := len(in.callsTo("/api/authorize")); n != 2 {
		t.Errorf("intake saw %d authenticate calls for two requests, want 2", n)
	}
}
