package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// shutdownTimeout is how long in-flight requests get to finish once the
// application is told to stop, or has to.
const shutdownTimeout = 15 * time.Second

// Serve runs srv on l until ctx is cancelled or the server fails; in every case
// the server is shut down before Serve returns.
//
// register publishes the application's routes to intake. It starts once the
// listener is bound, so intake never learns of an application that cannot be
// reached. A failure of it is logged and is not fatal. The Go SDK documents
// that a failed registration should not stop the application starting, the
// Python SDK's registrar only logs one, and epb_test_dotnet's registers in the
// background and carries on. Staging also runs these applications with
// `restart: "no"`, so exiting would keep the application down for a whole run
// whenever intake is merely still starting. The cost is that nothing retries
// the registration: the SDK makes three attempts 200 ms apart for a connection
// that never completes and none for an HTTP answer of any status, and after that,
// until the next start with intake reachable, intake may not know routes it was
// never told about, and refuses authorizations for them. That is why the
// failure is logged at error level with its reason, and why nothing here is
// allowed to make it quieter.
//
// The reason is the error register returned. For an HTTP refusal that carries
// only the status; the SDK writes intake's status and body on its own logger
// before it returns, which is pinned by
// TestARefusedRegistrationIsLoggedWithIntakesAnswerAndTheApplicationKeepsServing.
//
// A cancelled ctx is a stop, not a failure: it returns nil, and a registration
// it interrupts is not logged as one. logf must not be nil.
func Serve(ctx context.Context, srv *http.Server, l net.Listener, register func(context.Context) error, logf func(string, ...any)) error {
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()

	go func() {
		// A stop cancels ctx, and a registration it interrupts fails with the
		// cancellation: the stop, not a failed registration. The check is what
		// keeps every SIGTERM during start-up from logging an error.
		if err := register(ctx); err != nil && ctx.Err() == nil {
			logf("ERROR [epb_test_go] endpoint registration with intake failed; serving anyway: %v", err)
		}
	}()

	var cause error
	select {
	case err := <-served:
		// Serve only returns before Shutdown when something is wrong with the
		// listener.
		return fmt.Errorf("serving: %w", err)
	case <-ctx.Done():
	}

	// ctx is already cancelled when a signal stopped us, so the grace period
	// needs a context of its own.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		cause = errors.Join(cause, fmt.Errorf("shutting down the server: %w", err))
	}
	// srv.Serve returns once Shutdown has begun, and closes the listener on its
	// way out: waiting for it means nothing is accepting connections by the
	// time this returns, rather than shortly after.
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		cause = errors.Join(cause, fmt.Errorf("serving: %w", err))
	}
	return cause
}
