package app

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAnAuthorizationNamesTheRouteNotTheURL(t *testing.T) {
	for _, tc := range []struct {
		method, requested, wantPath string
	}{
		{"GET", "/books", "/books"},
		{"POST", "/books", "/books"},
		{"DELETE", "/books/2", "/books/{id}"},
		{"GET", "/computers", "/computers"},
		{"GET", "/projectors", "/projectors"},
		{"GET", "/errors", "/errors"},
		{"POST", "/mesh/relay", "/mesh/relay"},
		{"POST", "/mesh/reports", "/mesh/reports"},
	} {
		t.Run(tc.method+" "+tc.requested, func(t *testing.T) {
			in := newIntake(t)
			a := startApp(t, in)
			body := ""
			if tc.method == "POST" {
				body = `{"title":"t","author":"a"}`
			}

			a.do(t, request{Method: tc.method, Path: tc.requested, Body: body})

			calls := in.callsTo("/api/authorize")
			if len(calls) != 1 {
				t.Fatalf("intake saw %d authorize calls, want 1", len(calls))
			}
			if calls[0].Body["path"] != tc.wantPath || calls[0].Body["http_method"] != tc.method {
				t.Errorf("asked about %v %v, want %s %s", calls[0].Body["http_method"], calls[0].Body["path"], tc.method, tc.wantPath)
			}
		})
	}
}

// Intake matches a grant on (path, method, version). The routes are
// registered under "1" and the callers ask under the version in Accept, which
// the SDK reads as "1" from application/vnd.api.v1+json.
func TestAnAuthorizationCarriesTheVersionHostAndCaller(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)

	a.do(t, request{Method: http.MethodGet, Path: "/books", Headers: map[string]string{"Authorization": "Basic Y2FsbGVyOnB3"}})

	calls := in.callsTo("/api/authorize")
	if len(calls) != 1 {
		t.Fatalf("intake saw %d authorize calls, want 1", len(calls))
	}
	body := calls[0].Body
	if body["endpoint_version"] != "1" {
		t.Errorf("endpoint_version = %v, want \"1\"", body["endpoint_version"])
	}
	if body["target_hostname"] != testHost {
		t.Errorf("target_hostname = %v, want %s", body["target_hostname"], testHost)
	}
	if body["client_auth"] != "Basic Y2FsbGVyOnB3" {
		t.Errorf("client_auth = %v, want the caller's header verbatim", body["client_auth"])
	}
	if body["application"] != "epb-test-go" {
		t.Errorf("application = %v", body["application"])
	}
}

// This application is exposed directly, with no proxy in front of it, so a
// forwarding header is whatever the caller chose to send. The SDK trusts
// X-Forwarded-Proto/-Host/-Port by default and writes them into the request
// record as the base URL the caller used; this application must not let a
// caller write that.
//
// What this does not cover, because the SDK does not offer a way: target_hostname
// is always the Host header whatever the option says (the SDK documents why),
// and source_ip is the first X-Forwarded-For hop even with the option off (the
// SDK documents it as informational, never an access control).
func TestAForgedForwardingHeaderDoesNotWriteTheReportedBaseURL(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)

	a.do(t, request{Method: http.MethodGet, Path: "/books", Headers: map[string]string{
		"X-Forwarded-Host":  "victim.endpointblank.in",
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Port":  "8443",
	}})

	requests := in.records(t, "requests")
	if len(requests) != 1 {
		t.Fatalf("%d request records, want 1", len(requests))
	}
	r := requests[0]
	if r["host"] != testHost {
		t.Errorf("request record host = %v, want the Host header (%s), not X-Forwarded-Host", r["host"], testHost)
	}
	if r["scheme"] != "http" {
		t.Errorf("request record scheme = %v, want http (the connection's), not X-Forwarded-Proto", r["scheme"])
	}
	if port, present := r["port"]; present && port == float64(8443) {
		t.Errorf("request record port = %v: X-Forwarded-Port was trusted", port)
	}
	// And intake is asked about the host the caller really reached.
	calls := in.callsTo("/api/authorize")
	if len(calls) != 1 || calls[0].Body["target_hostname"] != testHost {
		t.Errorf("authorize calls = %v, want one for target_hostname %s", calls, testHost)
	}
}

// Every request this application serves is attributed to the caller intake
// named, on every record the SDK writes: that is what lets a log, an error and
// a response be traced back to who made the call.
func TestAGrantNamesTheCallerOnEveryRecord(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)

	if got := a.get(t, "/books"); got.Status != 200 {
		t.Fatalf("status = %d: %s", got.Status, got.Raw)
	}

	responses := in.records(t, "responses")
	if len(responses) != 1 {
		t.Fatalf("%d response records, want 1", len(responses))
	}
	if responses[0]["source_application_environment_id"] != callerEnvID {
		t.Errorf("response record names caller %v, want %s", responses[0]["source_application_environment_id"], callerEnvID)
	}
	if responses[0]["route"] != "/books" || responses[0]["status"] != float64(200) {
		t.Errorf("response record = route %v status %v, want /books 200", responses[0]["route"], responses[0]["status"])
	}

	logs := in.records(t, "logs")
	if len(logs) != 1 || logs[0]["message"] != "Fetching books list" {
		t.Fatalf("log records = %v, want one 'Fetching books list'", logs)
	}
	if logs[0]["source_application_environment_id"] != callerEnvID {
		t.Errorf("log record names caller %v, want %s", logs[0]["source_application_environment_id"], callerEnvID)
	}
}

// Each list route writes its own log line on the log plane, as the other
// applications do; the log plane is where an operator sees that a route ran.
func TestEachListRouteLogsItsOwnLine(t *testing.T) {
	for path, want := range map[string]string{
		"/books":      "Fetching books list",
		"/computers":  "Fetching computers list",
		"/projectors": "Fetching projectors list",
	} {
		t.Run(path, func(t *testing.T) {
			in := newIntake(t)
			a := startApp(t, in)

			if got := a.get(t, path); got.Status != 200 {
				t.Fatalf("status = %d: %s", got.Status, got.Raw)
			}
			logs := in.records(t, "logs")
			if len(logs) != 1 || logs[0]["message"] != want {
				t.Errorf("GET %s wrote log records %v, want one %q", path, logs, want)
			}
		})
	}
}

// Adding and removing a book log the title, as js and dotnet do, and only when
// the change was made: a rejected request is not a book added or removed.
func TestAddingAndRemovingABookLogTheTitleOnlyWhenTheyHappen(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  request
		want []string // log messages; none when the request changed nothing
	}{
		{"add", request{Method: "POST", Path: "/books", Body: `{"title":"Dune","author":"Frank Herbert"}`}, []string{"Added book: Dune"}},
		{"remove", request{Method: "DELETE", Path: "/books/2"}, []string{"Removed book: To Kill a Mockingbird"}},
		{"add rejected", request{Method: "POST", Path: "/books", Body: `{}`}, nil},
		{"remove of a missing book", request{Method: "DELETE", Path: "/books/99"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newIntake(t)
			a := startApp(t, in)

			a.do(t, tc.req)

			var got []string
			for _, rec := range in.records(t, "logs") {
				got = append(got, fmt.Sprint(rec["message"]))
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("log messages = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEveryRequestIsReportedToTheLogPlane(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)

	a.do(t, request{Method: http.MethodGet, Path: "/books"})

	requests := in.records(t, "requests")
	if len(requests) != 1 {
		t.Fatalf("%d request records, want 1", len(requests))
	}
	if requests[0]["path"] != "/books" || requests[0]["http_method"] != "GET" || requests[0]["app_name"] != "epb-test-go" {
		t.Errorf("request record = %v", requests[0])
	}
	if requests[0]["endpoint_version"] != "1" {
		t.Errorf("request record endpoint_version = %v, want \"1\"", requests[0]["endpoint_version"])
	}
}
