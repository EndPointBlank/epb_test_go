package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// serving starts Serve on a loopback listener with a handler that answers 200,
// and returns the address, a cancel for the stop signal, Serve's result, and
// what Serve logged.
func serving(t *testing.T, register func(context.Context) error) (addr string, stop context.CancelFunc, result <-chan error, logs *logSink) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	logs = &logSink{}
	go func() { done <- Serve(ctx, srv, l, register, logs.logf) }()
	return l.Addr().String(), cancel, done, logs
}

func wait(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return within 10s")
		return nil
	}
}

func get200(t *testing.T, addr string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status = %d", res.StatusCode)
	}
}

func refused(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		c.Close()
		return false
	}
	return true
}

// A registration that fails is loud and not fatal, as in the other test
// applications' libraries (the SDKs log it and carry on, and the Go SDK's own
// documentation says a failed registration should not stop the application
// starting). Staging runs these applications with `restart: "no"`, so exiting
// would keep this one down for a whole run whenever intake is merely still
// starting. The failure is an error-level line naming the reason; the
// application keeps serving.
func TestAFailedRegistrationIsLoggedLoudlyAndTheApplicationKeepsServing(t *testing.T) {
	cause := errors.New("intake said no")
	addr, stop, result, logs := serving(t, func(context.Context) error { return cause })

	logs.waitFor(t, "intake said no")

	line := logs.text()
	if !strings.HasPrefix(line, "ERROR") || !strings.Contains(line, "endpoint registration with intake failed") {
		t.Errorf("logged %q, want an ERROR line saying endpoint registration with intake failed", line)
	}
	if strings.Contains(line, "\n") {
		t.Errorf("logged more than one line for one failure: %q", line)
	}
	get200(t, addr)
	select {
	case err := <-result:
		t.Fatalf("Serve returned %v after a failed registration, want it to keep serving", err)
	case <-time.After(200 * time.Millisecond):
	}

	stop()
	if err := wait(t, result); err != nil {
		t.Errorf("a stop signal returned %v, want nil", err)
	}
	if !refused(addr) {
		t.Error("the server is still accepting connections after the stop signal")
	}
}

// A registration that succeeds does not end the process: it is the start, not
// the end, of serving.
func TestASuccessfulRegistrationKeepsServingUntilStopped(t *testing.T) {
	registered := make(chan struct{})
	addr, stop, result, logs := serving(t, func(context.Context) error { close(registered); return nil })
	<-registered

	get200(t, addr)
	select {
	case err := <-result:
		t.Fatalf("Serve returned %v while it should still be serving", err)
	case <-time.After(200 * time.Millisecond):
	}
	if got := logs.text(); got != "" {
		t.Errorf("a successful registration logged %q, want nothing", got)
	}

	stop()
	if err := wait(t, result); err != nil {
		t.Errorf("a stop signal returned %v, want nil", err)
	}
	if !refused(addr) {
		t.Error("the server is still accepting connections after the stop signal")
	}
}

// A signal that arrives while registration is in flight cancels the
// registration, which then fails with the cancellation. That is the stop, not a
// failed registration: Serve returns nil and logs no ERROR for it. The wait
// after the registration returns is a negative check (nothing must appear), so
// it is a time window, not a synchronisation: without the `ctx.Err() == nil`
// guard the line is written within microseconds of the registration returning.
func TestAStopSignalDuringRegistrationIsNotAFailure(t *testing.T) {
	inFlight := make(chan struct{})
	returned := make(chan struct{})
	_, stop, result, logs := serving(t, func(ctx context.Context) error {
		close(inFlight)
		<-ctx.Done()
		defer close(returned)
		return ctx.Err()
	})
	<-inFlight

	stop()

	if err := wait(t, result); err != nil {
		t.Errorf("Serve = %v, want nil: the registration was cancelled by the stop, it did not fail", err)
	}
	<-returned
	time.Sleep(200 * time.Millisecond)
	if got := logs.text(); got != "" {
		t.Errorf("a registration cancelled by the stop was logged as a failure: %q", got)
	}
}

// When the stop is already there, Serve can reach Shutdown before the
// goroutine running srv.Serve has started. net/http then never tracks the
// listener, so Shutdown cannot close it; srv.Serve closes it on its way out,
// when it finds the server shut down. Serve waits for that, so nothing is
// accepting connections by the time it returns. Whether the goroutine has
// started by then depends on scheduling, which cannot be forced from outside,
// so this repeats; a regression is caught on some iteration, not on a fixed one.
func TestAStopThatBeatsTheServerGoroutineStillLeavesNothingListening(t *testing.T) {
	for i := 0; i < 300; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err = Serve(ctx, &http.Server{}, l, func(context.Context) error { return nil }, (&logSink{}).logf)

		accepting := !refused(l.Addr().String())
		l.Close()
		if err != nil {
			t.Fatalf("iteration %d: Serve = %v, want nil for a stop", i, err)
		}
		if accepting {
			t.Fatalf("iteration %d: the listener was still accepting connections after Serve returned", i)
		}
	}
}

// A listener that cannot serve is a failure, reported, not a clean exit.
func TestAListenerThatFailsIsAnError(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l.Close() // Serve on a closed listener fails at once.
	srv := &http.Server{}

	err = Serve(context.Background(), srv, l, func(context.Context) error { return nil }, (&logSink{}).logf)

	if err == nil || !strings.Contains(err.Error(), "serving") {
		t.Errorf("Serve = %v, want a serving error", err)
	}
}
