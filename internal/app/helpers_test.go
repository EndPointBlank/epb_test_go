package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	endpointblank "github.com/EndPointBlank/end_point_blank_go"
)

const (
	testClientID     = "test-client-id"
	testClientSecret = "test-client-secret"
	testHost         = "test-app.endpointblank.in"
	callerEnvID      = "0b6f7c1e-3a52-4d8e-9f10-5c2a7e4b9d31"
	callerOrgID      = "7d2e9a40-1c6b-4f3e-8a95-3b0c6e2f1d84"
)

// ---------------------------------------------------------------------------
// A loopback stand-in for intake and its log plane
// ---------------------------------------------------------------------------

// grantedBody is what intake answers a granted POST /api/authorize with:
// IntakeWeb.AuthorizationJSON.show/1 puts the access list under "data". It is
// a transcription of intake's shape, written out here rather than built from
// the SDK's, so the app cannot pass against a shape of the SDK's own.
const grantedBody = `{"authorized":true,"data":[{
  "id":"gen-1",
  "source_application_environment_id":"` + callerEnvID + `",
  "target_application_environment_id":"tgt-env",
  "inserted_at":"2026-01-01T00:00:00Z",
  "source_organization_id":"` + callerOrgID + `"}]}`

type received struct {
	Method string
	Path   string
	Header http.Header
	Raw    []byte
	Body   map[string]any
}

// intake is a real HTTP server the SDK talks to over a socket, nothing in the
// SDK stubbed. By default it grants every authorization and accepts every
// log-plane write.
type intake struct {
	*httptest.Server
	mu    sync.Mutex
	calls []received

	// authorize answers POST /api/authorize.
	authorize func(received) (int, string)
	// downstreamBaseURL is the base_url the access-token endpoint reports,
	// which the SDK requires to be a prefix of the URL the token is used for.
	downstreamBaseURL string
	tokens            atomic.Int64
	// updateStatus, when set, is what POST /api/application_updates answers.
	updateStatus int
}

func newIntake(t *testing.T) *intake {
	t.Helper()
	in := &intake{}
	in.authorize = func(received) (int, string) { return 201, grantedBody }
	in.Server = httptest.NewServer(http.HandlerFunc(in.serve))
	t.Cleanup(in.Close)
	return in
}

func (in *intake) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	rc := received{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Raw: raw}
	_ = json.Unmarshal(raw, &rc.Body)
	in.mu.Lock()
	in.calls = append(in.calls, rc)
	authorize, base, updateStatus := in.authorize, in.downstreamBaseURL, in.updateStatus
	in.mu.Unlock()

	status, body := 201, `{}`
	switch r.URL.Path {
	case "/api/authorize":
		status, body = authorize(rc)
	case "/api/access_token":
		n := in.tokens.Add(1)
		body = fmt.Sprintf(`{"token":"minted-token-%d","base_url":%q,"expired_at":%q}`,
			n, base, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	case "/api/application_updates":
		if updateStatus != 0 {
			status, body = updateStatus, `{"error":"invalid_credentials"}`
		}
	case "/api/application_requests", "/api/application_responses",
		"/api/application_logs", "/api/application_errors":
	default:
		// Anything else is a call the application should not be making.
		status, body = 404, `{"error":"unexpected path"}`
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (in *intake) callsTo(path string) []received {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []received
	for _, c := range in.calls {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func (in *intake) callCount() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return len(in.calls)
}

// records are the rows the SDK wrote to one log-plane stream, flattened across
// batches.
func (in *intake) records(t *testing.T, stream string) []map[string]any {
	t.Helper()
	flush(t)
	var out []map[string]any
	for _, c := range in.callsTo("/api/application_" + stream) {
		rows, _ := c.Body["payload"].([]any)
		for _, row := range rows {
			if m, ok := row.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

func (in *intake) setDownstreamBaseURL(u string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.downstreamBaseURL = u
}

func (in *intake) refuseUpdatesWith(status int) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.updateStatus = status
}

func (in *intake) refuseWith(status int, body string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.authorize = func(received) (int, string) { return status, body }
}

func flush(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := endpointblank.Flush(ctx); err != nil {
		t.Fatalf("flushing the SDK's log writers: %v", err)
	}
}

// ---------------------------------------------------------------------------
// The application under test
// ---------------------------------------------------------------------------

func testConfig(intakeURL string) Config {
	zero := time.Duration(0)
	return Config{
		Port: "0", IntakeURL: intakeURL, ClientID: testClientID, ClientSecret: testClientSecret,
		AppName: "epb-test-go", Environment: "test", CacheTTL: &zero, Version: "test-sha",
		MeshAppName: "epb_test_go",
	}
}

// resetSDK isolates a test from the process environment and from every other
// test: the SDK's configuration and caches are process-wide.
func resetSDK(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"ENDPOINTBLANK_CLIENT_ID", "ENDPOINTBLANK_CLIENT_SECRET", "ENDPOINTBLANK_BASE_URL",
		"ENDPOINTBLANK_LOG_BASE_URL", "ENDPOINTBLANK_APP_NAME", "ENDPOINTBLANK_ENV",
	} {
		t.Setenv(k, "")
	}
	endpointblank.Reset()
	t.Cleanup(endpointblank.Reset)
}

type testApp struct {
	*httptest.Server
	app    *App
	intake *intake
	store  *memoryStore
	logs   *logSink
}

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logSink) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// waitFor blocks until a line containing substr has been logged. For a log
// written from another goroutine, which a test cannot otherwise wait on.
func (l *logSink) waitFor(t *testing.T, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(l.text(), substr) {
		if time.Now().After(deadline) {
			t.Fatalf("nothing containing %q was logged within 5s: %q", substr, l.text())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// sinkWriter feeds an io.Writer consumer (an slog handler) into a logSink, one
// line per write.
type sinkWriter struct{ sink *logSink }

func (w sinkWriter) Write(p []byte) (int, error) {
	w.sink.logf("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// startApp configures the SDK against in and serves the real handler tree.
func startApp(t *testing.T, in *intake, tweak ...func(*Config)) *testApp {
	t.Helper()
	resetSDK(t)
	cfg := testConfig(in.URL)
	for _, f := range tweak {
		f(&cfg)
	}
	if err := ConfigureSDK(cfg); err != nil {
		t.Fatal(err)
	}
	// The SDK reports every refusal and every failed write on the standard
	// logger, which the tests that provoke them would bury the results in.
	// Assertions read intake's side, never this log.
	if err := endpointblank.Configure(endpointblank.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))); err != nil {
		t.Fatal(err)
	}
	store := newMemoryStore()
	logs := &logSink{}
	a := New(cfg, store, logs.logf)
	srv := httptest.NewServer(a.Handler)
	t.Cleanup(func() {
		srv.Close()
		// Drain the SDK's writers before the next test resets it.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = endpointblank.Flush(ctx)
	})
	return &testApp{Server: srv, app: a, intake: in, store: store, logs: logs}
}

var credentialCounter atomic.Int64

// reply is a response, with its body read.
type reply struct {
	Status int
	Header http.Header
	Raw    string
}

func (r reply) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.Raw), &m); err != nil {
		t.Fatalf("response is not a JSON object: %v\n%s", err, r.Raw)
	}
	return m
}

// request is one call into the application as a customer's client would make
// it: the Host intake authorizes on, a version in Accept, and a fresh
// credential, so nothing is served from a cache by accident.
type request struct {
	Method  string
	Path    string
	Body    string
	Headers map[string]string
}

func (a *testApp) do(t *testing.T, rq request) reply {
	t.Helper()
	var body io.Reader
	if rq.Body != "" {
		body = strings.NewReader(rq.Body)
	}
	req, err := http.NewRequest(rq.Method, a.URL+rq.Path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = testHost
	req.Header.Set("Accept", "application/vnd.api.v1+json")
	n := credentialCounter.Add(1)
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("caller-%d:secret-%d", n, n))))
	if rq.Body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range rq.Headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", rq.Method, rq.Path, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return reply{Status: res.StatusCode, Header: res.Header, Raw: string(raw)}
}

func (a *testApp) get(t *testing.T, path string) reply {
	t.Helper()
	return a.do(t, request{Method: http.MethodGet, Path: path})
}

// ---------------------------------------------------------------------------
// An in-memory Store, for tests only: production runs on Postgres
// ---------------------------------------------------------------------------

type memoryStore struct {
	mu         sync.Mutex
	books      []Book
	computers  []Computer
	projectors []Projector
	nextID     int
	failWith   error
}

func str(s string) *string { return &s }
func num(n int) *int       { return &n }

func newMemoryStore() *memoryStore {
	return &memoryStore{
		nextID: 4,
		books: []Book{
			{ID: 1, Title: "The Great Gatsby", Author: str("F. Scott Fitzgerald"), StudentID: num(1), TeacherID: num(1)},
			{ID: 2, Title: "To Kill a Mockingbird", Author: str("Harper Lee"), StudentID: num(2), TeacherID: num(1)},
			{ID: 3, Title: "1984", Author: str("George Orwell"), StudentID: num(1), TeacherID: num(2)},
		},
		computers: []Computer{
			{ID: 1, Description: "Dell Chromebook 3100", Brand: str("Dell"), StudentID: num(1), TeacherID: num(1)},
			{ID: 2, Description: "HP Desktop 400 G9", Brand: str("HP"), StudentID: num(2), TeacherID: num(1)},
		},
		projectors: []Projector{
			{ID: 1, Description: "Epson PowerLite 2250U", Brand: str("Epson"), Facility: str("Room 101")},
			{ID: 2, Description: "BenQ MH550", Brand: str("BenQ"), Facility: str("Room 102")},
			{ID: 3, Description: "Loose", Brand: nil, Facility: nil},
		},
	}
}

func (m *memoryStore) Close() error { return nil }

func (m *memoryStore) fail() error { return m.failWith }

func (m *memoryStore) ListBooks(context.Context) ([]Book, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Book{}, m.books...), m.fail()
}

func (m *memoryStore) AddBook(_ context.Context, n NewBook) (Book, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failWith != nil {
		return Book{}, m.failWith
	}
	b := Book{ID: m.nextID, Title: n.Title, Author: &n.Author, StudentID: n.StudentID, TeacherID: n.TeacherID}
	m.nextID++
	m.books = append(m.books, b)
	return b, nil
}

func (m *memoryStore) RemoveBook(_ context.Context, id int) (Book, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failWith != nil {
		return Book{}, false, m.failWith
	}
	for i, b := range m.books {
		if b.ID == id {
			m.books = append(m.books[:i], m.books[i+1:]...)
			return b, true, nil
		}
	}
	return Book{}, false, nil
}

func (m *memoryStore) ListComputers(context.Context) ([]Computer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Computer{}, m.computers...), m.fail()
}

func (m *memoryStore) ProjectorsByFacility(context.Context) (map[string][]Projector, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	groups := map[string][]Projector{}
	for _, p := range m.projectors {
		key := ""
		if p.Facility != nil {
			key = *p.Facility
		}
		groups[key] = append(groups[key], p)
	}
	return groups, m.fail()
}

func (m *memoryStore) bookTitles() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, b := range m.books {
		out = append(out, b.Title)
	}
	return out
}

// ---------------------------------------------------------------------------
// Small assertions
// ---------------------------------------------------------------------------

func mustField(t *testing.T, m map[string]any, key string) any {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("no %q in %v", key, m)
	}
	return v
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func compact(t *testing.T, raw string) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(raw)); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, raw)
	}
	return buf.String()
}
