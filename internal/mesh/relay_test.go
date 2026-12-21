package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Termination: a budget of N makes exactly N downstream calls
// ---------------------------------------------------------------------------

func TestAnAbsentOrZeroBudgetAnswersAndCallsNobody(t *testing.T) {
	for _, tc := range []struct{ name, header string }{
		{"absent", ""}, {"zero", "0"}, {"junk", "abc"}, {"negative", "-3"}, {"decimal", "1.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, nextRec := startStub(t, 200, `{}`)
			n := startNode(t, "epb_test_go", next.URL)
			headers := map[string]string{}
			if tc.header != "" {
				headers[HopsHeader] = tc.header
			}

			got := call(t, n.URL, RelayPath, headers, "")

			if got.Status != 200 {
				t.Fatalf("status = %d, want 200: %s", got.Status, got.Raw)
			}
			want := `{"app":"epb_test_go","hops_received":0,"hops_forwarded":null,"terminated":true,"run":null,"payload":null,"downstream":null}`
			if !jsonEqual(t, got.Raw, want) {
				t.Errorf("body\n got %s\nwant %s", got.Raw, want)
			}
			if c := nextRec.count(); c != 0 {
				t.Errorf("a budget of 0 called downstream %d time(s)", c)
			}
		})
	}
}

func TestAnExhaustedBudgetStillEchoesTheRunAndThePayload(t *testing.T) {
	next, nextRec := startStub(t, 200, `{}`)
	n := startNode(t, "epb_test_go", next.URL)

	got := call(t, n.URL, RelayPath, map[string]string{HopsHeader: "0", RunHeader: "run-7"}, `{"payload":{"k":[1,2]}}`)

	want := `{"app":"epb_test_go","hops_received":0,"hops_forwarded":null,"terminated":true,"run":"run-7","payload":{"k":[1,2]},"downstream":null}`
	if got.Status != 200 || !jsonEqual(t, got.Raw, want) {
		t.Errorf("got %d %s\nwant 200 %s", got.Status, got.Raw, want)
	}
	if c := nextRec.count(); c != 0 {
		t.Errorf("a budget of 0 called downstream %d time(s)", c)
	}
}

func TestABudgetOfNMakesExactlyNDownstreamCalls(t *testing.T) {
	for n := 1; n <= 5; n++ {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			// n+1 applications, each calling the next; the last has nothing
			// configured, which only matters if it is (wrongly) asked to call.
			nodes := make([]*node, n+1)
			downstream := ""
			for i := n; i >= 0; i-- {
				nodes[i] = startNode(t, fmt.Sprintf("node-%d", i), downstream)
				downstream = nodes[i].URL
			}

			got := call(t, nodes[0].URL, RelayPath, hops(fmt.Sprint(n)), "")

			if got.Status != 200 {
				t.Fatalf("status = %d: %s", got.Status, got.Raw)
			}
			for i, nd := range nodes {
				if c := nd.rec.count(); c != 1 {
					t.Errorf("node-%d was called %d times, want exactly 1", i, c)
				}
			}
			// Walk the nesting: it is the proof of the hop count, and each
			// level's budget is one less than the one above it.
			level := got.Body
			for i := 0; i <= n; i++ {
				if int(field(t, level, "hops_received").(float64)) != n-i {
					t.Fatalf("level %d hops_received = %v, want %d", i, level["hops_received"], n-i)
				}
				if i == n {
					if level["terminated"] != true || level["downstream"] != nil {
						t.Errorf("the last node should have terminated: %v", level)
					}
					break
				}
				if level["terminated"] != false {
					t.Errorf("level %d should not be terminated", i)
				}
				if int(field(t, level, "hops_forwarded").(float64)) != n-i-1 {
					t.Errorf("level %d hops_forwarded = %v, want %d", i, level["hops_forwarded"], n-i-1)
				}
				level = field(t, level, "downstream").(map[string]any)
			}
		})
	}
}

// A ring wraps deliberately and is still bounded: two applications calling
// each other, with a budget of 5, make exactly 5 calls between them.
func TestARingWrapsAndStillStops(t *testing.T) {
	a, b := startRing(t)

	got := call(t, a.URL, RelayPath, hops("5"), "")

	if got.Status != 200 {
		t.Fatalf("status = %d: %s", got.Status, got.Raw)
	}
	if ac, bc := a.rec.count(), b.rec.count(); ac != 3 || bc != 3 {
		t.Errorf("node-a handled %d, node-b handled %d; want 3 each (5 downstream calls plus the entry)", ac, bc)
	}
}

// startRing builds two applications that call each other. Each address is
// known as soon as its listener exists, before the server starts serving, so
// both can be told about the other.
func startRing(t *testing.T) (*node, *node) {
	t.Helper()
	srvA := httptest.NewUnstartedServer(nil)
	srvB := httptest.NewUnstartedServer(nil)
	urlA := "http://" + srvA.Listener.Addr().String()
	urlB := "http://" + srvB.Listener.Addr().String()
	mk := func(srv *httptest.Server, name, peer string) *node {
		rec := &recorder{}
		mux := http.NewServeMux()
		for _, p := range Paths {
			mux.Handle("POST "+p, record(rec, NewHandler(p, Options{AppName: name, DownstreamURL: peer, Auth: testAuth, Logf: t.Logf})))
		}
		srv.Config.Handler = mux
		srv.Start()
		t.Cleanup(srv.Close)
		return &node{Server: srv, rec: rec}
	}
	return mk(srvA, "node-a", urlB), mk(srvB, "node-b", urlA)
}

// ---------------------------------------------------------------------------
// The outbound call
// ---------------------------------------------------------------------------

// The path is PRESERVED across hops: /mesh/reports forwards to /mesh/reports.
// Forwarding it to /mesh/relay would turn a wrongly granted negative control
// into ordinary successful traffic.
func TestThePathIsPreservedAcrossHops(t *testing.T) {
	for _, path := range Paths {
		t.Run(path, func(t *testing.T) {
			next, nextRec := startStub(t, 200, `{}`)
			n := startNode(t, "epb_test_go", next.URL)

			got := call(t, n.URL, path, hops("1"), "")

			if got.Status != 200 {
				t.Fatalf("status = %d: %s", got.Status, got.Raw)
			}
			hits := nextRec.all()
			if len(hits) != 1 || hits[0].Path != path || hits[0].Method != http.MethodPost {
				t.Errorf("downstream saw %+v, want one POST %s", hits, path)
			}
		})
	}
}

func TestTheOutboundRequestCarriesTheDecrementedBudgetTheRunAndTheSDKAuthorization(t *testing.T) {
	next, nextRec := startStub(t, 200, `{}`)
	n := startNode(t, "epb_test_go", next.URL+"//") // trailing slashes must not double up

	call(t, n.URL, RelayPath, map[string]string{HopsHeader: "3", RunHeader: "Run/42,a"}, "")

	hits := nextRec.all()
	if len(hits) != 1 {
		t.Fatalf("downstream called %d times", len(hits))
	}
	h := hits[0]
	if h.Path != RelayPath {
		t.Errorf("path = %q, want %q", h.Path, RelayPath)
	}
	if got := h.Header.Get(HopsHeader); got != "2" {
		t.Errorf("%s = %q, want 2", HopsHeader, got)
	}
	if got := h.Header.Get(RunHeader); got != "Run/42,a" {
		t.Errorf("%s = %q, want it forwarded verbatim", RunHeader, got)
	}
	if got, want := h.Header.Get("Authorization"), bearerFor(next.URL+RelayPath); got != want {
		t.Errorf("Authorization = %q, want %q: the header must come from the authorization seam, for the URL actually called", got, want)
	}
	if got := h.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
}

func TestAnAbsentRunIsForwardedAsNoHeaderAtAll(t *testing.T) {
	next, nextRec := startStub(t, 200, `{}`)
	n := startNode(t, "epb_test_go", next.URL)

	got := call(t, n.URL, RelayPath, hops("1"), "")

	if v := nextRec.all()[0].Header.Values(RunHeader); len(v) != 0 {
		t.Errorf("an absent run forwarded %q; absent means forward nothing", v)
	}
	if got.Body["run"] != nil {
		t.Errorf("run = %v, want null", got.Body["run"])
	}
}

func TestThePayloadIsEchoedAndForwarded(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantForwarded, wantEcho string
	}{
		{"string", `{"payload":"hello"}`, `{"payload":"hello"}`, `"hello"`},
		{"opaque object", `{"payload":{"a":[1,2]}}`, `{"payload":{"a":[1,2]}}`, `{"a":[1,2]}`},
		{"absent", `{}`, `{}`, `null`},
		{"no body at all", ``, `{}`, `null`},
		{"explicit null is absent", `{"payload":null}`, `{}`, `null`},
		{"not an object", `[1,2]`, `{}`, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, nextRec := startStub(t, 200, `{}`)
			n := startNode(t, "epb_test_go", next.URL)

			got := call(t, n.URL, RelayPath, map[string]string{HopsHeader: "1", RunHeader: "r"}, tc.body)

			if got.Status != 200 {
				t.Fatalf("status = %d: %s", got.Status, got.Raw)
			}
			if forwarded := nextRec.all()[0].Body; !jsonEqual(t, forwarded, tc.wantForwarded) {
				t.Errorf("forwarded body %s, want %s (an absent payload forwards as absent, not null)", forwarded, tc.wantForwarded)
			}
			echoed, _ := json.Marshal(got.Body["payload"])
			if !jsonEqual(t, string(echoed), tc.wantEcho) {
				t.Errorf("echoed payload %s, want %s", echoed, tc.wantEcho)
			}
		})
	}
}

func TestAMalformedBodyIsRefusedNotGuessedAt(t *testing.T) {
	next, nextRec := startStub(t, 200, `{}`)
	n := startNode(t, "epb_test_go", next.URL)

	got := call(t, n.URL, RelayPath, hops("1"), `{"payload":`)

	if got.Status != 400 {
		t.Errorf("status = %d, want 400: %s", got.Status, got.Raw)
	}
	if nextRec.count() != 0 {
		t.Error("a request that could not be read still made a downstream call")
	}
}

func TestTheDownstreamBodyIsNestedVerbatim(t *testing.T) {
	next, _ := startStub(t, 200, `{"app":"them","extra":{"k":[1,"two",null]}}`)
	n := startNode(t, "epb_test_go", next.URL)

	got := call(t, n.URL, RelayPath, hops("1"), "")

	want := `{"app":"them","extra":{"k":[1,"two",null]}}`
	nested, _ := json.Marshal(got.Body["downstream"])
	if !jsonEqual(t, string(nested), want) {
		t.Errorf("downstream = %s, want %s", nested, want)
	}
	if got.Body["terminated"] != false || int(got.Body["hops_forwarded"].(float64)) != 0 {
		t.Errorf("unexpected envelope: %s", got.Raw)
	}
}

// ---------------------------------------------------------------------------
// Misconfiguration is loud
// ---------------------------------------------------------------------------

func TestABudgetWithNowhereToGoIsA500NotATermination(t *testing.T) {
	for _, downstream := range []string{"", "   "} {
		t.Run(fmt.Sprintf("downstream=%q", downstream), func(t *testing.T) {
			var logged []string
			n := startNode(t, "epb_test_go", downstream, func(o *Options) {
				o.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
			})

			got := call(t, n.URL, RelayPath, hops("3"), "")

			if got.Status != 500 {
				t.Fatalf("status = %d, want 500: %s", got.Status, got.Raw)
			}
			for key, want := range map[string]any{
				"app":                   "epb_test_go",
				"hops_received":         float64(3),
				"error":                 "downstream_not_configured",
				"missing_configuration": "EPB_MESH_DOWNSTREAM_URL",
			} {
				if got.Body[key] != want {
					t.Errorf("%s = %v, want %v", key, got.Body[key], want)
				}
			}
			if msg, _ := got.Body["message"].(string); !strings.Contains(msg, "EPB_MESH_DOWNSTREAM_URL") {
				t.Errorf("message = %q should name the missing configuration", msg)
			}
			// This hop made no call, so it observed nothing: no origin, and it
			// did not terminate, so no terminated either.
			for _, absent := range []string{"origin", "terminated", "downstream"} {
				if has(got.Body, absent) {
					t.Errorf("the not-configured 500 must carry no %q: %s", absent, got.Raw)
				}
			}
			if len(logged) == 0 || !strings.Contains(logged[0], "EPB_MESH_DOWNSTREAM_URL") {
				t.Errorf("the refusal was not logged loudly: %q", logged)
			}
		})
	}
}

// Stopping because the budget ran out and stopping because nothing is wired
// are different events; an unconfigured last node must still answer 0.
func TestAnExhaustedBudgetNeedsNoDownstream(t *testing.T) {
	n := startNode(t, "epb_test_go", "")

	got := call(t, n.URL, RelayPath, hops("0"), "")

	if got.Status != 200 || got.Body["terminated"] != true {
		t.Errorf("got %d %s", got.Status, got.Raw)
	}
}

// ---------------------------------------------------------------------------
// Downstream failure
// ---------------------------------------------------------------------------

func TestADownstreamRefusalIsA502NeverASwallowed200(t *testing.T) {
	next, _ := startStub(t, 403, `{"error":"Authorization failed: access_denied"}`)
	n := startNode(t, "epb_test_go", next.URL)

	got := call(t, n.URL, ReportsPath, hops("2"), "")

	if got.Status != 502 {
		t.Fatalf("status = %d, want 502: %s", got.Status, got.Raw)
	}
	if got.Body["error"] != "downstream_failed" || got.Body["downstream_status"] != float64(403) {
		t.Errorf("unexpected failure body: %s", got.Raw)
	}
	if got.Body["downstream_error"] != `{"error":"Authorization failed: access_denied"}` {
		t.Errorf("downstream_error = %v, want the downstream body", got.Body["downstream_error"])
	}
	want := map[string]any{"app": "epb_test_go", "status": float64(403), "hops_received": float64(2), "error": "Authorization failed: access_denied"}
	if !mapsEqual(field(t, got.Body, "origin").(map[string]any), want) {
		t.Errorf("origin = %v, want %v", got.Body["origin"], want)
	}
}

func TestEveryNon200IsAFailureIncludingA201AndARedirect(t *testing.T) {
	for _, status := range []int{201, 204, 302, 404, 429, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			// A 302 must be reported, not followed: following it would carry
			// this application's bearer token to wherever it points.
			elsewhere, elsewhereRec := startStub(t, 200, `{}`)
			// Every body here is valid JSON, so that only the status can
			// condemn the response: with an empty body the "not JSON" rule
			// would fail it anyway and the status check would go unexercised.
			// (204 cannot carry a body, so that row is condemned by either.)
			next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if status == 302 {
					w.Header().Set("Location", elsewhere.URL)
				}
				w.WriteHeader(status)
				if status != 204 {
					_, _ = io.WriteString(w, `{"ok":true}`)
				}
			}))
			t.Cleanup(next.Close)
			n := startNode(t, "epb_test_go", next.URL)

			got := call(t, n.URL, RelayPath, hops("1"), "")

			if got.Status != 502 || got.Body["downstream_status"] != float64(status) {
				t.Errorf("got %d %s, want a 502 naming downstream status %d", got.Status, got.Raw, status)
			}
			if elsewhereRec.count() != 0 {
				t.Error("a redirect was followed")
			}
		})
	}
}

func TestA200ThatIsNotJSONIsAFailureWithItsStatus(t *testing.T) {
	next, _ := startStub(t, 200, `<html>welcome</html>`)
	n := startNode(t, "epb_test_go", next.URL)

	got := call(t, n.URL, RelayPath, hops("1"), "")

	if got.Status != 502 || got.Body["downstream_status"] != float64(200) || got.Body["error"] != "downstream_failed" {
		t.Fatalf("got %d %s", got.Status, got.Raw)
	}
	if msg, _ := got.Body["downstream_error"].(string); !strings.Contains(msg, "not JSON") || !strings.Contains(msg, "<html>welcome</html>") {
		t.Errorf("downstream_error = %q", msg)
	}
}

func TestAConnectionRefusedHasNoStatus(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	n := startNode(t, "epb_test_go", dead.URL)

	got := call(t, n.URL, RelayPath, hops("1"), "")

	if got.Status != 502 {
		t.Fatalf("status = %d: %s", got.Status, got.Raw)
	}
	if got.Body["downstream_status"] != nil {
		t.Errorf("downstream_status = %v, want null: no response arrived", got.Body["downstream_status"])
	}
	origin := field(t, got.Body, "origin").(map[string]any)
	if origin["status"] != nil || origin["app"] != "epb_test_go" || origin["hops_received"] != float64(1) {
		t.Errorf("origin = %v", origin)
	}
}

// A refusal raised before any request left: no token for the target.
func TestAnAuthorizationRefusalMakesNoRequestAndHasNoStatus(t *testing.T) {
	next, nextRec := startStub(t, 200, `{}`)
	n := startNode(t, "epb_test_go", next.URL, func(o *Options) {
		o.Auth = func(context.Context, string) (string, error) { return "", errors.New("no token for the target") }
	})

	got := call(t, n.URL, RelayPath, hops("1"), "")

	if got.Status != 502 || got.Body["error"] != "downstream_failed" || got.Body["downstream_status"] != nil {
		t.Fatalf("got %d %s", got.Status, got.Raw)
	}
	if got.Body["downstream_error"] != "no token for the target" {
		t.Errorf("downstream_error = %v", got.Body["downstream_error"])
	}
	if nextRec.count() != 0 {
		t.Error("a request left even though no authorization could be obtained")
	}
}

func TestDownstreamErrorIsCappedAt500CharactersAndOriginErrorAt200(t *testing.T) {
	body := strings.Repeat("x", 3000)
	next, _ := startStub(t, 502, body)
	n := startNode(t, "epb_test_go", next.URL)

	got := call(t, n.URL, RelayPath, hops("1"), "")

	if de, _ := got.Body["downstream_error"].(string); len([]rune(de)) != 500 {
		t.Errorf("downstream_error is %d characters, want exactly 500", len([]rune(de)))
	}
	if oe, _ := field(t, got.Body, "origin", "error").(string); len([]rune(oe)) != 200 {
		t.Errorf("origin.error is %d characters, want exactly 200", len([]rune(oe)))
	}
}

func TestTheCapCountsCharactersNotBytes(t *testing.T) {
	next, _ := startStub(t, 502, strings.Repeat("\u00e9", 3000)) // 2 bytes each
	n := startNode(t, "epb_test_go", next.URL)

	got := call(t, n.URL, RelayPath, hops("1"), "")

	de, _ := got.Body["downstream_error"].(string)
	if len([]rune(de)) != 500 || strings.ContainsRune(de, '\ufffd') {
		t.Errorf("downstream_error: %d characters, replacement character present: %v", len([]rune(de)), strings.ContainsRune(de, '\ufffd'))
	}
}

// ---------------------------------------------------------------------------
// Timeouts: two of them, and distinguishable
// ---------------------------------------------------------------------------

func TestASlowDownstreamTimesOutOnTheTotalDeadline(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); slow.Close() })
	n := startNode(t, "epb_test_go", slow.URL, func(o *Options) {
		o.Client = NewClient(2*time.Second, 150*time.Millisecond)
	})

	start := time.Now()
	got := call(t, n.URL, RelayPath, hops("1"), "")

	if got.Status != 502 || got.Body["downstream_status"] != nil {
		t.Fatalf("got %d %s", got.Status, got.Raw)
	}
	if msg, _ := got.Body["downstream_error"].(string); !strings.Contains(msg, "request timed out") {
		t.Errorf("downstream_error = %q, want the total-deadline message", msg)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("took %v: the total deadline was not applied", elapsed)
	}
}

// "Unreachable" and "slow" are different measurements under load, so the
// connect deadline must fire on its own, well inside the total one.
func TestAnUnreachableDownstreamTimesOutOnTheConnectDeadline(t *testing.T) {
	hang := func(ctx context.Context, network, addr string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	n := startNode(t, "epb_test_go", "http://downstream.invalid:3005", func(o *Options) {
		c := NewClient(150*time.Millisecond, 30*time.Second)
		c.dial = hang
		c.rebuild()
		o.Client = c
	})

	start := time.Now()
	got := call(t, n.URL, RelayPath, hops("1"), "")

	if got.Status != 502 || got.Body["downstream_status"] != nil {
		t.Fatalf("got %d %s", got.Status, got.Raw)
	}
	if msg, _ := got.Body["downstream_error"].(string); !strings.Contains(msg, "connect timed out") {
		t.Errorf("downstream_error = %q, want the connect-deadline message", msg)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("took %v: the connect deadline did not fire before the 30s total", elapsed)
	}
}

func TestTheDefaultClientHasTheContractsDeadlines(t *testing.T) {
	c := NewClient(DefaultConnectTimeout, DefaultRequestTimeout)
	if DefaultConnectTimeout != 3*time.Second || DefaultRequestTimeout != 10*time.Second {
		t.Errorf("deadlines are %v connect, %v total; the contract says 3s and 10s", DefaultConnectTimeout, DefaultRequestTimeout)
	}
	if c.connectTimeout != 3*time.Second || c.requestTimeout != 10*time.Second {
		t.Errorf("client built with %v / %v", c.connectTimeout, c.requestTimeout)
	}
}

// ---------------------------------------------------------------------------
// origin: who refused, recoverable at the entry point
// ---------------------------------------------------------------------------

// The rule that fails silently and plausibly when wrong: an origin already in
// a downstream failure body is forwarded unchanged, never replaced.
func TestAnInheritedOriginIsForwardedVerbatim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin string
	}{
		{"conforming", `{"app":"epb_test_deep","status":403,"hops_received":1,"error":"access_denied"}`},
		{"empty object is inheritable", `{}`},
		{"error past the 200 cap is not re-capped", `{"app":"x","status":500,"hops_received":9,"error":"` + strings.Repeat("e", 900) + `"}`},
		{"unknown keys are not merged away", `{"app":"x","extra":{"nested":true}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, _ := startStub(t, 502, `{"app":"epb_test_deep","error":"downstream_failed","origin":`+tc.origin+`}`)
			n := startNode(t, "epb_test_go", next.URL)

			got := call(t, n.URL, RelayPath, hops("4"), "")

			if got.Status != 502 {
				t.Fatalf("status = %d: %s", got.Status, got.Raw)
			}
			inherited, _ := json.Marshal(got.Body["origin"])
			if !jsonEqual(t, string(inherited), tc.origin) {
				t.Errorf("origin = %s, want it forwarded verbatim as %s", inherited, tc.origin)
			}
		})
	}
}

func TestAnOriginThatIsNotAnObjectIsNotInherited(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"string origin", `{"error":"cors","origin":"https://example.com"}`},
		{"array origin", `{"error":"boom","origin":["a"]}`},
		{"number origin", `{"error":"boom","origin":7}`},
		{"boolean origin", `{"error":"boom","origin":true}`},
		{"null origin", `{"error":"boom","origin":null}`},
		{"body is JSON null", `null`},
		{"body is a JSON array", `[{"origin":{"app":"x"}}]`},
		{"body is a JSON string", `"origin"`},
		{"body is a JSON number", `42`},
		{"body is not JSON", `<html>Bad Gateway</html>`},
		{"empty body", ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, _ := startStub(t, 502, tc.body)
			n := startNode(t, "epb_test_go", next.URL)

			got := call(t, n.URL, RelayPath, hops("2"), "")

			origin, isObject := field(t, got.Body, "origin").(map[string]any)
			if !isObject {
				t.Fatalf("origin = %v, want an object minted by this hop: %s", field(t, got.Body, "origin"), got.Raw)
			}
			if origin["app"] != "epb_test_go" || origin["status"] != float64(502) || origin["hops_received"] != float64(2) {
				t.Errorf("this hop should have minted its own origin, got %v", origin)
			}
		})
	}
}

func TestMintedOriginErrorIsTheBodysErrorScalarNotAFragmentOfTheEnvelope(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"error string", `{"error":"access_denied","detail":"x"}`, "access_denied"},
		{"empty error falls back to the raw body", `{"error":""}`, `{"error":""}`},
		{"non-string error falls back to the raw body", `{"error":{"code":1}}`, `{"error":{"code":1}}`},
		{"no error key falls back to the raw body", `{"message":"m"}`, `{"message":"m"}`},
		{"not JSON falls back to the raw body", `upstream down`, `upstream down`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, _ := startStub(t, 502, tc.body)
			n := startNode(t, "epb_test_go", next.URL)

			got := call(t, n.URL, RelayPath, hops("1"), "")

			if oe := field(t, got.Body, "origin", "error"); oe != tc.want {
				t.Errorf("origin.error = %q, want %q", oe, tc.want)
			}
		})
	}
}

// Four hops deep, across real sockets and real JSON round trips: the entry
// names the observer that saw the refusal, not itself and not the hop that
// happened to be nearest.
func TestTheEntryPointNamesTheDeepestObserver(t *testing.T) {
	refuser, _ := startStub(t, 403, `{"error":"access_denied"}`)
	d := startNode(t, "node-d", refuser.URL)
	c := startNode(t, "node-c", d.URL)
	b := startNode(t, "node-b", c.URL)
	a := startNode(t, "node-a", b.URL)

	got := call(t, a.URL, RelayPath, hops("5"), "")

	if got.Status != 502 {
		t.Fatalf("status = %d: %s", got.Status, got.Raw)
	}
	// Per hop, downstream_status is the status of the hop's own call.
	if got.Body["downstream_status"] != float64(502) {
		t.Errorf("entry downstream_status = %v, want 502 (the status of b, not of the refuser)", got.Body["downstream_status"])
	}
	want := map[string]any{"app": "node-d", "status": float64(403), "hops_received": float64(2), "error": "access_denied"}
	if origin := field(t, got.Body, "origin").(map[string]any); !mapsEqual(origin, want) {
		t.Errorf("origin = %v, want %v", origin, want)
	}
	// And the nested walk is not what carries it: the entry hop's own reason is
	// the whole downstream body, capped, not a scalar.
	if de, _ := got.Body["downstream_error"].(string); !strings.HasPrefix(de, `{"app":"node-b"`) {
		t.Errorf("downstream_error = %q", de)
	}
}

// ---------------------------------------------------------------------------

func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatalf("not JSON: %s (%v)", a, err)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatalf("not JSON: %s (%v)", b, err)
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}

func mapsEqual(a, b map[string]any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}
