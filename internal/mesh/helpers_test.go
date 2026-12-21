package mesh

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// hit is one request a test server received.
type hit struct {
	Method string
	Path   string
	Header http.Header
	Body   string
}

// recorder remembers what reached a test server.
type recorder struct {
	mu   sync.Mutex
	hits []hit
}

func (r *recorder) add(h hit) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hits = append(r.hits, h)
}

func (r *recorder) all() []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hit(nil), r.hits...)
}

func (r *recorder) count() int { return len(r.all()) }

// record wraps next so every request is remembered before it is served.
func record(r *recorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.add(hit{Method: req.Method, Path: req.URL.Path, Header: req.Header.Clone(), Body: string(body)})
		req.Body = io.NopCloser(strings.NewReader(string(body)))
		next.ServeHTTP(w, req)
	})
}

// bearerFor is the authorization seam every test node uses: a distinct
// credential per call target, so a test can see which URL a hop asked for.
func bearerFor(target string) string { return "Bearer for:" + target }

func testAuth(_ context.Context, target string) (string, error) { return bearerFor(target), nil }

// node is one application of a test mesh: the real handler, on a real socket,
// behind a recorder.
type node struct {
	*httptest.Server
	rec *recorder
}

// startNode serves both mesh routes the way the application mounts them. A
// request reaches the handler over a real socket and a real JSON round trip,
// which is the only way a key-shape bug between hops can show.
func startNode(t *testing.T, name, downstream string, tweak ...func(*Options)) *node {
	t.Helper()
	rec := &recorder{}
	mux := http.NewServeMux()
	for _, p := range Paths {
		o := Options{AppName: name, DownstreamURL: downstream, Auth: testAuth, Logf: t.Logf}
		for _, f := range tweak {
			f(&o)
		}
		mux.Handle("POST "+p, record(rec, NewHandler(p, o)))
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &node{Server: srv, rec: rec}
}

// startStub serves a fixed answer on every path, for a downstream that is not
// one of ours: a refusing application, a broken one, a slow one.
func startStub(t *testing.T, status int, body string) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(record(rec, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})))
	t.Cleanup(srv.Close)
	return srv, rec
}

// reply is a response, decoded.
type reply struct {
	Status int
	Raw    string
	Body   map[string]any
}

// call POSTs to base+path.
func call(t *testing.T, base, path string, headers map[string]string, body string) reply {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// A bounded client: a node that never answers must fail the test with a
	// message, not hold the suite until go test's own ten-minute deadline.
	res, err := (&http.Client{Timeout: 6 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := reply{Status: res.StatusCode, Raw: string(raw)}
	if err := json.Unmarshal(raw, &out.Body); err != nil {
		t.Fatalf("response is not a JSON object: %v\n%s", err, raw)
	}
	return out
}

func hops(n string) map[string]string { return map[string]string{HopsHeader: n} }

// field reads a nested key, failing the test when the path is not there.
func field(t *testing.T, m map[string]any, path ...string) any {
	t.Helper()
	var cur any = m
	for _, k := range path {
		obj, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("%v: %q is not inside an object (%T)", path, k, cur)
		}
		v, present := obj[k]
		if !present {
			t.Fatalf("%v: no key %q in %v", path, k, obj)
		}
		cur = v
	}
	return cur
}

func has(m map[string]any, key string) bool { _, ok := m[key]; return ok }
