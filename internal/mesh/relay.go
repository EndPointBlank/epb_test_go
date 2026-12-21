package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// RelayPath is the `core` API package: the mesh call itself.
	RelayPath = "/mesh/relay"
	// ReportsPath is the `reports` package: the negative control. Same shape,
	// same behaviour; it exists so an authorization refusal can be observed.
	ReportsPath = "/mesh/reports"

	// DownstreamURLVariable names the configuration a hop needs to call the
	// next application. It appears in the not-configured 500 so the failure
	// says what to set.
	DownstreamURLVariable = "EPB_MESH_DOWNSTREAM_URL"

	// maxErrorChars is the contract's ceiling on downstream_error.
	maxErrorChars = 500
	// maxOriginErrorChars is the ceiling on origin.error, deliberately far
	// below maxErrorChars: origin exists because a nested error truncates away
	// with depth, so a reason long enough to be truncated inside it would
	// reintroduce the problem.
	maxOriginErrorChars = 200

	maxRequestBytes = 1 << 20
)

// Paths are the inbound routes. Each forwards to the same path on the next
// application, so this one list is where the pairing lives: the route
// registered and the path forwarded to cannot drift apart.
var Paths = []string{RelayPath, ReportsPath}

// AuthFunc is the authorization seam for the outbound call: the
// Authorization header value for a call to target. In the application it is
// the SDK's own client path (endpointblank.AuthorizationHeader), because the
// contract requires cross-organization authorization to be genuinely
// exercised rather than bypassed by a raw HTTP client. That is the entire
// reason the mesh exists. An error means no token could be had for target and
// no request is made.
type AuthFunc func(ctx context.Context, target string) (string, error)

// Options configures a mesh handler. Every dependency but the first three has
// a default, so the whole contract is testable against local doubles: no
// staging, no AWS, no intake, no database.
type Options struct {
	// AppName is reported as `app`. Required.
	AppName string
	// DownstreamURL is the base URL of the next application. Blank means
	// nothing is configured, which is a loud 500 when a budget needs it.
	DownstreamURL string
	// Auth is required.
	Auth AuthFunc
	// Client defaults to NewClient(DefaultConnectTimeout, DefaultRequestTimeout).
	Client *Client
	// Logf defaults to log.Printf (stderr). Failures are logged here, never
	// through the EndPointBlank SDK: a mesh failure must not depend on the
	// thing being measured.
	Logf func(format string, args ...any)
}

// NewHandler builds the handler for one mesh route. forwardPath is the
// absolute path a request that arrived here is forwarded to; callers pass the
// path the handler is mounted on.
//
// It panics when Options is unusable: a handler with no authorization seam
// would answer its first hop with a nil-function crash, and a misconfigured
// mesh must fail at start-up, not at the first request.
func NewHandler(forwardPath string, o Options) http.Handler {
	if o.AppName == "" {
		panic("mesh: Options.AppName is required")
	}
	if o.Auth == nil {
		panic("mesh: Options.Auth is required")
	}
	if !strings.HasPrefix(forwardPath, "/") {
		panic("mesh: forwardPath must be an absolute path, got " + strconv.Quote(forwardPath))
	}
	if o.Client == nil {
		o.Client = NewClient(DefaultConnectTimeout, DefaultRequestTimeout)
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}
	return &relay{forwardPath: forwardPath, o: o}
}

type relay struct {
	forwardPath string
	o           Options
}

// envelope is the 200 body.
type envelope struct {
	App           string          `json:"app"`
	HopsReceived  int             `json:"hops_received"`
	HopsForwarded *int            `json:"hops_forwarded"`
	Terminated    bool            `json:"terminated"`
	Run           *string         `json:"run"`
	Payload       json.RawMessage `json:"payload"`
	Downstream    json.RawMessage `json:"downstream"`
}

func (h *relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	app := h.o.AppName
	hopsReceived := ParseHops(r.Header.Values(HopsHeader))
	run, hasRun := RunID(r.Header.Values(RunHeader))
	var runPtr *string
	if hasRun {
		runPtr = &run
	}

	payload, err := readPayload(w, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"app":     app,
			"error":   "invalid_request_body",
			"message": err.Error(),
		}, h.o.Logf)
		return
	}

	if hopsReceived <= 0 {
		writeJSON(w, http.StatusOK, envelope{
			App: app, HopsReceived: hopsReceived, Terminated: true, Run: runPtr, Payload: payload,
		}, h.o.Logf)
		return
	}

	base := strings.TrimRight(strings.TrimSpace(h.o.DownstreamURL), "/")
	if base == "" {
		// Loud, and distinguishable from an exhausted budget both here and in
		// the log. This is the one branch that must never be quietly friendly.
		h.o.Logf("[mesh] %s received a hop budget of %d with no %s configured. "+
			"Refusing to answer as though the budget had been exhausted.", app, hopsReceived, DownstreamURLVariable)
		// No origin, and no terminated. origin names the hop whose own
		// downstream call failed, and this hop made no call; the hop above
		// finds no origin in this 500 and mints one naming itself with status
		// 500, which is the right attribution: an unconfigured node is a fact
		// about the edge into it.
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"app":                   app,
			"hops_received":         hopsReceived,
			"error":                 "downstream_not_configured",
			"missing_configuration": DownstreamURLVariable,
			"message": DownstreamURLVariable + " is not set, so this application has nowhere to forward a hop budget of " +
				strconv.Itoa(hopsReceived) + " to.",
		}, h.o.Logf)
		return
	}

	// The path is PRESERVED across hops. /mesh/reports is a negative control on
	// an API package that is deliberately not granted, and forwarding it to
	// /mesh/relay would turn a wrongly granted `reports` at hop one into
	// ordinary successful relay traffic: a provisioning error rendered
	// invisible on the very endpoint that exists to catch it.
	target := base + h.forwardPath
	hopsForwarded := hopsReceived - 1

	header := http.Header{}
	header.Set(HopsHeader, strconv.Itoa(hopsForwarded))
	if hasRun {
		header.Set(RunHeader, run)
	}
	authorization, err := h.o.Auth(r.Context(), target)
	if err != nil {
		// A refusal raised before any request left. No call was made, so there
		// is no downstream status, and this hop is necessarily the origin.
		h.fail(w, failure{app: app, hopsReceived: hopsReceived, message: err.Error()})
		return
	}
	header.Set("Authorization", authorization)

	out := []byte(`{}`)
	if payload != nil {
		// payload is a member of a body json.Valid accepted, so encoding it
		// again cannot fail; the error is ignored for that reason and no other.
		out, _ = json.Marshal(map[string]json.RawMessage{"payload": payload})
	}

	res, err := h.o.Client.PostJSON(r.Context(), target, header, out)
	if err != nil {
		// No status, and no body to inherit an origin from: the call never
		// landed, so this hop is the origin.
		h.fail(w, failure{app: app, hopsReceived: hopsReceived, message: err.Error()})
		return
	}
	status := res.Status
	if status != http.StatusOK {
		h.fail(w, failure{app: app, hopsReceived: hopsReceived, status: &status, message: string(res.Body), body: res.Body})
		return
	}
	if !json.Valid(res.Body) {
		// It cannot be nested verbatim, and pretending otherwise would break
		// the chain's self-describing property. It goes through the same path
		// as every other failure, so the origin rules live in one place.
		h.fail(w, failure{
			app: app, hopsReceived: hopsReceived, status: &status,
			message: "downstream answered 200 with a body that is not JSON: " + string(res.Body), body: res.Body,
		})
		return
	}

	writeJSON(w, http.StatusOK, envelope{
		App: app, HopsReceived: hopsReceived, HopsForwarded: &hopsForwarded, Run: runPtr,
		Payload: payload, Downstream: json.RawMessage(res.Body),
	}, h.o.Logf)
}

// failure describes a failed downstream call.
type failure struct {
	app          string
	hopsReceived int
	// status is the downstream HTTP status, nil when there was none: a connect
	// error, a timeout, or a refusal raised before any request left.
	status *int
	// message is the per-hop reason, truncated into downstream_error.
	message string
	// body is the raw downstream body, which is where an origin set further
	// down the chain arrives. Nil when there was no response.
	body []byte
}

type mintedOrigin struct {
	App          string `json:"app"`
	Status       *int   `json:"status"`
	HopsReceived int    `json:"hops_received"`
	Error        string `json:"error"`
}

// fail writes the 502. A downstream refusal is a result to report, never one
// to swallow.
//
// downstream_status and downstream_error keep their per-hop meaning exactly:
// they describe the call *this* application made. origin is the end-to-end
// companion, and the two answer different questions: a 403 next door and a
// 403 four hops away must stay distinguishable.
func (h *relay) fail(w http.ResponseWriter, f failure) {
	downstreamError := truncate(f.message, maxErrorChars)
	origin := failureOrigin(f)

	statusText := "none"
	if f.status != nil {
		statusText = strconv.Itoa(*f.status)
	}
	h.o.Logf("[mesh] %s downstream call failed (status %s): %s [origin %s]", f.app, statusText, downstreamError, string(origin))

	writeJSON(w, http.StatusBadGateway, struct {
		App              string          `json:"app"`
		HopsReceived     int             `json:"hops_received"`
		Error            string          `json:"error"`
		DownstreamStatus *int            `json:"downstream_status"`
		DownstreamError  string          `json:"downstream_error"`
		Origin           json.RawMessage `json:"origin"`
	}{f.app, f.hopsReceived, "downstream_failed", f.status, downstreamError, origin}, h.o.Logf)
}

// failureOrigin is the origin object: who refused, recoverable at the entry
// point.
//
// downstream_status is per-hop, so the original status only rides up nested
// inside downstream_error, and that nesting does not survive depth: each hop
// truncates the nested error to 500 characters against roughly 110 characters
// of envelope per level, so the far side of a ring is truncated away by the
// time it reaches the entry point. Those are exactly the refusals that must be
// counted, so they are counted off this field and never off the nested walk.
//
// Set once, by the hop whose own downstream call failed (the observer, not the
// refuser), then forwarded verbatim by every hop above. An origin already
// present in a downstream failure body is returned unchanged: the first
// failure going up wins, and that one is the deepest. Overwriting it is the
// mistake this function exists to make impossible, because it would raise
// nothing, it would simply name the wrong application, and every hop above
// would repeat the lie with total confidence.
//
// Only a plain JSON object is inherited. A string origin (a CORS-flavoured
// error body has one), an array, a number, a boolean or null is not an origin,
// and neither is any origin inside a body that is not itself an object. An
// empty object IS inheritable: the decision is on presence, never truthiness.
// Keys are matched exactly, through a map, because encoding/json's struct
// matching is case-insensitive and would inherit an "Origin".
func failureOrigin(f failure) json.RawMessage {
	var obj map[string]json.RawMessage
	if f.body != nil && json.Unmarshal(f.body, &obj) == nil {
		if inherited, ok := obj["origin"]; ok && isJSONObject(inherited) {
			return inherited
		}
	}

	// A JSON error body's own `error` is already the short reason this field
	// wants ("access_denied", "downstream_not_configured"); the raw body or
	// the transport message is the fallback. Extract the scalar first and cap
	// it second: capping the envelope would hand back a fragment of JSON
	// rather than a reason.
	reason := f.message
	if raw, ok := obj["error"]; ok {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			reason = s
		}
	}

	minted, _ := json.Marshal(mintedOrigin{
		App: f.app, Status: f.status, HopsReceived: f.hopsReceived, Error: truncate(reason, maxOriginErrorChars),
	})
	return minted
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// readPayload is the echoed payload, or nil when there is none.
//
// The body may be {}, absent entirely, or JSON that is not an object, all of
// which the contract requires to be accepted. Only a body that is not JSON at
// all is refused: it is not an empty body and guessing what it meant would
// hide a broken caller.
func readPayload(w http.ResponseWriter, r *http.Request) (json.RawMessage, error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	if !json.Valid(data) {
		return nil, errBodyNotJSON
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil {
		return nil, nil // valid JSON, but not an object: no payload
	}
	payload, ok := obj["payload"]
	if !ok || string(bytes.TrimSpace(payload)) == "null" {
		return nil, nil
	}
	return payload, nil
}

type bodyError string

func (e bodyError) Error() string { return string(e) }

const errBodyNotJSON = bodyError("the request body is not valid JSON")

// writeJSON writes v as the response. A value that cannot be encoded is a bug
// in this package, so it is logged and answered as a 500 rather than sent as a
// truncated body with a 2xx.
func writeJSON(w http.ResponseWriter, status int, v any, logf func(string, ...any)) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		logf("[mesh] could not encode a %d response: %v", status, err)
		http.Error(w, `{"error":"internal_error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// truncate caps s at limit characters, not bytes, so a multi-byte character is
// never cut in half.
func truncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}
