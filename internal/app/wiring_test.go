package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	endpointblank "github.com/EndPointBlank/end_point_blank_go"
)

// /status is registered before the EndPointBlank middleware so a health check
// is not tracked, authorized, or recorded.
func TestStatusIsUntracked(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)

	got := a.get(t, "/status")
	flush(t)

	if got.Status != 200 || got.Raw != "ok" {
		t.Errorf("GET /status = %d %q, want 200 ok", got.Status, got.Raw)
	}
	if n := in.callCount(); n != 0 {
		t.Errorf("a health check made %d calls to intake, want 0 (not authorized, not recorded)", n)
	}
}

// Every guarded route must be refused when intake refuses, as JSON, and its
// handler must not have run. A route that is missing its guard answers 200.
func TestEveryGuardedRouteIsRefusedWhenIntakeRefuses(t *testing.T) {
	routes := []struct{ method, path, body string }{
		{"GET", "/books", ""},
		{"POST", "/books", `{"title":"t","author":"a"}`},
		{"DELETE", "/books/1", ""},
		{"GET", "/computers", ""},
		{"GET", "/projectors", ""},
		{"GET", "/errors", ""},
		{"POST", "/mesh/relay", `{"payload":"p"}`},
		{"POST", "/mesh/reports", `{"payload":"p"}`},
		{"GET", "/whoami", ""},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			in := newIntake(t)
			in.refuseWith(403, `{"error":"access_denied"}`)
			a := startApp(t, in)
			before := a.store.bookTitles()

			got := a.do(t, request{
				Method: rt.method, Path: rt.path, Body: rt.body,
				Headers: map[string]string{"X-EPB-Test-Hops": "3"},
			})

			if got.Status != 403 {
				t.Fatalf("status = %d, want 403: %s", got.Status, got.Raw)
			}
			if ct := got.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q: a refusal must be JSON, not a framework error page", ct)
			}
			if msg, _ := got.json(t)["error"].(string); !strings.Contains(msg, "access_denied") {
				t.Errorf("error = %q, want intake's reason", msg)
			}
			if after := a.store.bookTitles(); strings.Join(after, "|") != strings.Join(before, "|") {
				t.Errorf("a refused request changed the data: %v -> %v", before, after)
			}
		})
	}
}

// The routes are published to intake with the versions they serve. An endpoint
// intake was never told about answers missing_target_endpoint, and a version
// spelled differently here than in the Accept header matches no grant.
func TestRegisterPublishesEveryRouteWithItsVersion(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)

	if err := a.app.Register(context.Background()); err != nil {
		t.Fatal(err)
	}

	calls := in.callsTo("/api/application_updates")
	if len(calls) != 1 {
		t.Fatalf("intake saw %d application updates, want 1", len(calls))
	}
	var got []string
	endpoints, _ := calls[0].Body["endpoints"].([]any)
	for _, e := range endpoints {
		m := e.(map[string]any)
		versions, _ := json.Marshal(m["endpoint_versions"])
		got = append(got, fmt.Sprintf("%s %s %s", m["http_method"], m["path"], versions))
	}
	want := []string{
		"GET /books [\"1\"]",
		"POST /books [\"1\"]",
		"DELETE /books/{id} [\"1\"]",
		"GET /computers [\"1\"]",
		"GET /projectors [\"1\"]",
		"GET /errors [\"1\"]",
		"POST /mesh/relay [\"1\"]",
		"POST /mesh/reports [\"1\"]",
		// Authentication judges the credential, not a version of an endpoint.
		"GET /whoami []",
	}
	if strings.Join(sortedStrings(got), "\n") != strings.Join(sortedStrings(want), "\n") {
		t.Errorf("registered\n%s\nwant\n%s", strings.Join(sortedStrings(got), "\n"), strings.Join(sortedStrings(want), "\n"))
	}
	if calls[0].Body["application"] != "epb-test-go" || calls[0].Body["app_version"] != "test-sha" || calls[0].Body["environment"] != "test" {
		t.Errorf("update = application %v, app_version %v, environment %v",
			calls[0].Body["application"], calls[0].Body["app_version"], calls[0].Body["environment"])
	}
}

// An application intake was never told about authorizes nothing, so a
// registration that did not land must reach the caller as an error.
func TestRegisterReportsAnIntakeRefusalLoudly(t *testing.T) {
	in := newIntake(t)
	in.refuseUpdatesWith(401)
	a := startApp(t, in)

	err := a.app.Register(context.Background())

	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("Register = %v, want an error naming intake's 401", err)
	}
}

// The whole path, with the real registration: intake refuses it, and the
// application serves anyway. Two lines say why, and an operator needs both.
// The SDK's own (on its logger, at error level) carries intake's status and
// body, which the error Register returns does not; the application's carries
// that returned error and says the application is serving anyway.
func TestARefusedRegistrationIsLoggedWithIntakesAnswerAndTheApplicationKeepsServing(t *testing.T) {
	in := newIntake(t)
	in.refuseUpdatesWith(401) // answers {"error":"invalid_credentials"}
	a := startApp(t, in)
	sdkLogs := &logSink{}
	if err := endpointblank.Configure(endpointblank.WithLogger(slog.New(slog.NewTextHandler(sinkWriter{sdkLogs}, nil)))); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	appLogs := &logSink{}
	result := make(chan error, 1)
	go func() {
		result <- Serve(ctx, &http.Server{Handler: a.app.Handler}, l, a.app.Register, appLogs.logf)
	}()

	appLogs.waitFor(t, "endpoint registration with intake failed")

	if line := appLogs.text(); !strings.HasPrefix(line, "ERROR") || !strings.Contains(line, "401") {
		t.Errorf("the application logged %q, want an ERROR line naming intake's 401", line)
	}
	sdk := sdkLogs.text()
	for _, want := range []string{"level=ERROR", "401", "invalid_credentials"} {
		if !strings.Contains(sdk, want) {
			t.Errorf("the SDK's log is %q, want it to carry intake's answer (missing %q)", sdk, want)
		}
	}
	res, err := http.Get("http://" + l.Addr().String() + "/status")
	if err != nil {
		t.Fatalf("GET /status after a refused registration: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Errorf("GET /status = %d, want 200: the application must keep serving", res.StatusCode)
	}
	select {
	case err := <-result:
		t.Fatalf("Serve returned %v after a refused registration, want it to keep serving", err)
	case <-time.After(200 * time.Millisecond):
	}
	stop()
	select {
	case err := <-result:
		if err != nil {
			t.Errorf("a stop signal returned %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return within 10s of the stop signal")
	}
}

func TestRegisterReportsAnUnreachableIntakeLoudly(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)
	in.Close()

	if err := a.app.Register(context.Background()); err == nil {
		t.Fatal("Register reported success with intake unreachable")
	}
}

// A panic is reported to intake with its stack as an array of lines, and the
// caller still gets a JSON 500: the SDK re-panics after reporting, so the
// recovery has to sit outside it.
func TestAPanickingRouteIsReportedAndAnswers500JSON(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)

	got := a.get(t, "/errors")

	if got.Status != 500 {
		t.Fatalf("status = %d, want 500: %s", got.Status, got.Raw)
	}
	if ct := got.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want JSON", ct)
	}
	// The other test applications answer the error's message (js
	// {error: err.message}, dotnet the same text), and the error-tracking probe
	// is how a client checks that a failure reached it.
	if compact(t, got.Raw) != `{"error":"This is a test error for error tracking."}` {
		t.Errorf("body = %s, want the panic's message as {\"error\": <message>}", got.Raw)
	}

	errs := in.records(t, "errors")
	if len(errs) != 1 {
		t.Fatalf("%d error records, want 1", len(errs))
	}
	if errs[0]["message"] != "This is a test error for error tracking." {
		t.Errorf("error record message = %v", errs[0]["message"])
	}
	stack, ok := errs[0]["stacktrace"].([]any)
	if !ok || len(stack) < 2 {
		t.Errorf("stacktrace = %T %v, want an array of lines, never a string", errs[0]["stacktrace"], errs[0]["stacktrace"])
	}
	if errs[0]["source_application_environment_id"] != callerEnvID || errs[0]["stamped_path"] != "/errors" {
		t.Errorf("error record = caller %v, path %v; want the caller and /errors",
			errs[0]["source_application_environment_id"], errs[0]["stamped_path"])
	}
	if !strings.Contains(a.logs.text(), "This is a test error for error tracking.") {
		t.Errorf("the panic was not logged locally: %q", a.logs.text())
	}
}

// The recovery answers {"error": <the panic's message>} whatever was panicked
// with: an error, a string, or anything else printable, as js does with
// err.message. It is a 500 as JSON in each case, and the message is logged.
func TestTheRecoveryAnswersThePanicsMessage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  string
	}{
		{"an error", errors.New("an error value"), "an error value"},
		{"a string", "a string value", "a string value"},
		{"another type", 42, "42"},
		{"a runtime error", recoverValue(func() { var m map[string]int; m["x"] = 1 }), "assignment to entry in nil map"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &logSink{}
			rec := httptest.NewRecorder()
			handler := recoverJSON(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(tc.value) }), logs.logf)

			handler.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))

			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500", rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q, want JSON", ct)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %q is not a JSON object of strings: %v", rec.Body.String(), err)
			}
			if !strings.Contains(body["error"], tc.want) {
				t.Errorf("error = %q, want it to carry %q", body["error"], tc.want)
			}
			if len(body) != 1 {
				t.Errorf("body = %v, want only the error field", body)
			}
			if !strings.Contains(logs.text(), tc.want) {
				t.Errorf("the panic was not logged: %q", logs.text())
			}
		})
	}
}

// recoverValue runs f and returns what it panicked with.
func recoverValue(f func()) (v any) {
	defer func() { v = recover() }()
	f()
	return nil
}

// A handler that has already started its response cannot be turned into a
// clean 500, and appending one would corrupt what the client already has. A
// response starts with an explicit status, with a first write (an implicit
// 200), or with a flush.
func TestAPanicAfterTheResponseStartedAbortsTheConnection(t *testing.T) {
	for name, start := range map[string]func(http.ResponseWriter){
		"WriteHeader": func(w http.ResponseWriter) { w.WriteHeader(200) },
		"Write":       func(w http.ResponseWriter) { _, _ = io.WriteString(w, "partial") },
		"Flush":       func(w http.ResponseWriter) { w.(http.Flusher).Flush() },
	} {
		t.Run(name, func(t *testing.T) {
			logs := &logSink{}
			handler := recoverJSON(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start(w)
				panic("late")
			}), logs.logf)
			srv := httptest.NewServer(handler)
			defer srv.Close()

			res, err := http.Get(srv.URL)
			if err == nil {
				body, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if strings.Contains(string(body), `"error"`) {
					t.Errorf("a 500 body was appended to a response already started: %q", body)
				}
			}
			if !strings.Contains(logs.text(), "late") {
				t.Errorf("the panic was not logged: %q", logs.text())
			}
		})
	}
}

// Wrapping the mesh in the SDK's guards is half of what the mesh is for; the
// other half is that the hop's outbound call authorizes through the SDK too.
// The token comes from intake's /api/access_token, and the downstream sees it.
func TestTheMeshAuthorizesItsOutboundCallThroughTheSDK(t *testing.T) {
	var mu sync.Mutex
	var seen []*http.Request
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Clone(context.Background()))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"app":"epb_test_next","hops_received":0,"terminated":true}`)
	}))
	defer downstream.Close()

	for _, path := range []string{"/mesh/relay", "/mesh/reports"} {
		t.Run(path, func(t *testing.T) {
			mu.Lock()
			seen = nil
			mu.Unlock()
			in := newIntake(t)
			in.setDownstreamBaseURL(downstream.URL)
			a := startApp(t, in, func(c *Config) { c.MeshDownstreamURL = downstream.URL })

			got := a.do(t, request{
				Method: "POST", Path: path, Body: `{"payload":"p"}`,
				Headers: map[string]string{"X-EPB-Test-Hops": "1", "X-EPB-Test-Run": "run-1"},
			})

			if got.Status != 200 {
				t.Fatalf("status = %d: %s", got.Status, got.Raw)
			}
			body := got.json(t)
			if body["app"] != "epb_test_go" || body["hops_received"] != float64(1) || body["terminated"] != false {
				t.Errorf("body = %s", got.Raw)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 1 {
				t.Fatalf("the downstream saw %d requests, want 1", len(seen))
			}
			r := seen[0]
			if r.URL.Path != path {
				t.Errorf("forwarded to %s, want the same path %s", r.URL.Path, path)
			}
			if auth := r.Header.Get("Authorization"); !strings.HasPrefix(auth, "Bearer minted-token-") {
				t.Errorf("Authorization = %q, want a bearer token minted by intake through the SDK", auth)
			}
			if r.Header.Get("X-EPB-Test-Hops") != "0" || r.Header.Get("X-EPB-Test-Run") != "run-1" {
				t.Errorf("hops/run = %q/%q, want 0/run-1", r.Header.Get("X-EPB-Test-Hops"), r.Header.Get("X-EPB-Test-Run"))
			}
			if n := len(in.callsTo("/api/access_token")); n != 1 {
				t.Errorf("the SDK asked intake for %d tokens, want 1", n)
			}
		})
	}
}

// With no downstream configured a budget cannot be spent, and the answer must
// say so rather than pretend the budget ended.
func TestTheMeshWithNoDownstreamIsLoud(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)

	got := a.do(t, request{Method: "POST", Path: "/mesh/relay", Headers: map[string]string{"X-EPB-Test-Hops": "2"}})

	if got.Status != 500 || got.json(t)["error"] != "downstream_not_configured" {
		t.Errorf("got %d %s, want 500 downstream_not_configured", got.Status, got.Raw)
	}
	if !strings.Contains(a.logs.text(), "EPB_MESH_DOWNSTREAM_URL") {
		t.Errorf("not logged: %q", a.logs.text())
	}
}

func TestTheMeshTerminatesWithoutADownstream(t *testing.T) {
	a := startApp(t, newIntake(t))

	got := a.do(t, request{Method: "POST", Path: "/mesh/relay", Body: `{"payload":"p"}`})

	if got.Status != 200 {
		t.Fatalf("status = %d: %s", got.Status, got.Raw)
	}
	b := got.json(t)
	if b["terminated"] != true || b["payload"] != "p" || b["app"] != "epb_test_go" {
		t.Errorf("body = %s", got.Raw)
	}
}

// A response that cannot be encoded is a logged 500, never an empty 200.
func TestAResponseThatCannotBeEncodedIsALogged500(t *testing.T) {
	logs := &logSink{}
	rec := httptest.NewRecorder()

	writeJSON(rec, http.StatusOK, map[string]any{"unencodable": make(chan int)}, logs.logf)

	if rec.Code != http.StatusInternalServerError || strings.TrimSpace(rec.Body.String()) != `{"error":"Internal Server Error"}` {
		t.Errorf("response = %d %q, want the generic 500", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Errorf("Content-Type = %q, want JSON", got)
	}
	if !strings.Contains(logs.text(), "could not encode a 200 response") {
		t.Errorf("the failure was not logged: %q", logs.text())
	}
}

// The recovery handler wraps the response writer, and a handler behind it that
// asks http.ResponseController for something the wrapper does not implement
// (a deadline, hijacking) must reach the real connection. The mesh route can
// hold a request open for 10 seconds, which is where a deadline matters.
func TestTheRecoveryWriterLetsAResponseControllerReachTheConnection(t *testing.T) {
	setErr := make(chan error, 1)
	srv := httptest.NewServer(recoverJSON(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		setErr <- http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
	}), func(string, ...any) {}))
	t.Cleanup(srv.Close)

	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if err := <-setErr; err != nil {
		t.Errorf("SetWriteDeadline through the wrapper = %v, want nil", err)
	}
}
