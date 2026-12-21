// epb_test_go is the Go member of the epb_test_* family: a small application
// that exercises the EndPointBlank Go SDK end to end. It is the harness a
// real customer's Go service would be, with books, computers and projectors
// for data and the SDK's guards in front of every route.
//
// This file only reads the environment and runs the server; everything that
// is worth testing lives in internal/app.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	endpointblank "github.com/EndPointBlank/end_point_blank_go"

	"github.com/EndPointBlank/epb_test_go/internal/app"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "epb_test_go: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := app.LoadConfig(os.Getenv, buildRevision)
	if err != nil {
		return err
	}
	if err := app.ConfigureSDK(cfg); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := app.OpenPostgres(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer store.Close()

	application := app.New(cfg, store, log.Printf)

	listener, err := net.Listen("tcp", ":"+cfg.Port)
	if err != nil {
		return err
	}
	// No WriteTimeout: the mesh holds a request open for as long as its
	// downstream call takes, and that call has its own deadline.
	srv := &http.Server{
		Handler:           application.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	log.Printf("epb_test_go %s listening on %s (intake %s, environment %s)",
		cfg.Version, listener.Addr(), cfg.IntakeURL, cfg.Environment)
	serveErr := app.Serve(ctx, srv, listener, application.Register, log.Printf)

	// The SDK sends its records from background workers; without this the
	// last requests served are lost.
	flushCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var flushErr error
	if err := endpointblank.Flush(flushCtx); err != nil {
		flushErr = fmt.Errorf("flushing the SDK's log writers: %w", err)
	}
	return errors.Join(serveErr, flushErr)
}

// buildRevision is the commit the binary was built from, which Go stamps in
// when built inside a repository. It is the version when GIT_COMMIT is unset.
func buildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}
	return ""
}
