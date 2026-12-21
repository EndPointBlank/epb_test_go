// Package app is the epb_test_go application: the SDK wiring, the routes, and
// the data they serve. main.go only reads the environment and starts it.
//
// The wiring is the point of the application. Every route is registered
// through endpointblank.Router (so it is published to intake with the versions
// it serves) and wrapped in endpointblank.Authorized or Authenticated (so
// intake decides who may call it), the whole tree sits inside
// endpointblank.Middleware (so every request, response, log and error is
// reported), and a recovery handler outside that turns a panic into a JSON 500.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"runtime/debug"

	endpointblank "github.com/EndPointBlank/end_point_blank_go"

	"github.com/EndPointBlank/epb_test_go/internal/mesh"
)

// apiVersion is the one version every route serves. It is "1", not "v1": the
// SDK reads application/vnd.api.v1+json as "1", and that is what every other
// epb_test_* application registers and what intake is asked about.
const apiVersion = "1"

// ConfigureSDK configures the process-wide EndPointBlank SDK from cfg. It
// returns the SDK's own error unchanged, so a base URL it refuses stops the
// application from starting rather than from authorizing against nothing.
func ConfigureSDK(cfg Config) error {
	opts := []endpointblank.Option{
		endpointblank.WithClientID(cfg.ClientID),
		endpointblank.WithClientSecret(cfg.ClientSecret),
		endpointblank.WithBaseURL(cfg.IntakeURL),
		endpointblank.WithLogBaseURL(cfg.IntakeURL),
		endpointblank.WithAppName(cfg.AppName),
		endpointblank.WithEnvironment(cfg.Environment),
		endpointblank.WithApplicationVersion(cfg.Version),
		// A server must not pay the log plane's latency on every request.
		// main flushes on shutdown.
		endpointblank.WithLogMode(endpointblank.LogDelayed),
		// Nothing sits in front of this application, so a forwarding header is
		// whatever the caller sent. Trusting it (the SDK's default) would let a
		// caller choose the scheme, host and port written to its own request
		// record.
		endpointblank.WithTrustProxyHeaders(false),
	}
	if cfg.CacheTTL != nil {
		opts = append(opts, endpointblank.WithCacheTTL(*cfg.CacheTTL))
	}
	return endpointblank.Configure(opts...)
}

// App is the HTTP application.
type App struct {
	// Handler serves every route. It is the outermost handler.
	Handler http.Handler
	// Router holds the routes that are published to intake.
	Router *endpointblank.Router
}

// New builds the application. logf receives everything the application logs
// locally (nil means the standard logger, which writes to stderr).
func New(cfg Config, store Store, logf func(string, ...any)) *App {
	if logf == nil {
		logf = log.Printf
	}
	h := &handlers{store: store, logf: logf, appName: cfg.AppName}

	router := endpointblank.NewRouter(nil)
	authorized := func(pattern string, handler http.Handler) {
		router.Handle(pattern, endpointblank.Authorized(handler), apiVersion)
	}

	// Authentication judges the credential, not a version of an endpoint, so
	// whoami is published with no versions.
	router.Handle("GET /whoami", endpointblank.Authenticated(http.HandlerFunc(h.whoami)))

	authorized("GET /books", http.HandlerFunc(h.listBooks))
	authorized("POST /books", http.HandlerFunc(h.addBook))
	authorized("DELETE /books/{id}", http.HandlerFunc(h.removeBook))
	authorized("GET /computers", http.HandlerFunc(h.listComputers))
	authorized("GET /projectors", http.HandlerFunc(h.listProjectors))
	authorized("GET /errors", http.HandlerFunc(h.raise))

	// The mesh's inbound routes, and their outbound call, go through the SDK:
	// that is what the mesh exists to exercise.
	for _, path := range mesh.Paths {
		authorized("POST "+path, mesh.NewHandler(path, mesh.Options{
			AppName:       cfg.MeshAppName,
			DownstreamURL: cfg.MeshDownstreamURL,
			Auth:          endpointblank.AuthorizationHeader,
			Logf:          logf,
		}))
	}

	// /status is outside the middleware on purpose: a health check is not
	// authorized, reported or recorded.
	root := http.NewServeMux()
	root.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	root.Handle("/", endpointblank.Middleware(router))

	return &App{Handler: recoverJSON(root, logf), Router: router}
}

// Register publishes the routes to intake. A failure is returned, never
// swallowed (Serve logs it at error level and keeps serving): routes intake has
// not been told about cannot hold grants.
func (a *App) Register(ctx context.Context) error {
	return a.Router.Register(ctx)
}

// recoverJSON turns a panic into a JSON 500 that carries the panic's message,
// {"error": <message>}, as the other test applications do (js answers
// err.message, dotnet the same text) and as the /errors probe relies on. It has
// to sit outside the SDK's Middleware: the middleware reports a panic to intake
// and then re-panics, so that something further out can answer the caller.
//
// A data-layer failure does not come through here: the handlers answer those
// themselves with a fixed body (storeFailed), so a driver's message, which can
// name a host or a user, is never echoed.
//
// Once a handler has started its response there is no honest 500 left to send,
// and appending one would corrupt what the caller already has, so the
// connection is aborted instead.
func recoverJSON(next http.Handler, logf func(string, ...any)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tw := &trackingWriter{ResponseWriter: w}
		defer func() {
			p := recover()
			if p == nil {
				return
			}
			if p == http.ErrAbortHandler {
				panic(p)
			}
			logf("[app] panic serving %s %s: %v\n%s", r.Method, r.URL.Path, p, debug.Stack())
			if tw.started {
				panic(http.ErrAbortHandler)
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprint(p)}, logf)
		}()
		next.ServeHTTP(tw, r)
	})
}

// trackingWriter remembers whether the response has started.
type trackingWriter struct {
	http.ResponseWriter
	started bool
}

func (t *trackingWriter) WriteHeader(status int) {
	t.started = true
	t.ResponseWriter.WriteHeader(status)
}

func (t *trackingWriter) Write(b []byte) (int, error) {
	t.started = true
	return t.ResponseWriter.Write(b)
}

func (t *trackingWriter) Flush() {
	t.started = true
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (t *trackingWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// writeJSON answers status with v as JSON. An encoding failure is logged and
// answered as a 500 rather than an empty 200.
func writeJSON(w http.ResponseWriter, status int, v any, logf func(string, ...any)) {
	body, err := json.Marshal(v)
	if err != nil {
		logf("[app] could not encode a %d response: %v", status, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"Internal Server Error"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
