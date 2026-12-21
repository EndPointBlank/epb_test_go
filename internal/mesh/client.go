package mesh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

const (
	// DefaultConnectTimeout and DefaultRequestTimeout are the contract's: 3
	// seconds to connect, 10 for the whole exchange.
	DefaultConnectTimeout = 3 * time.Second
	DefaultRequestTimeout = 10 * time.Second

	// maxResponseBytes bounds what one hop will read. A chain's response is a
	// few hundred bytes per level; anything near this is not a hop, and
	// truncating it would hand the caller a body that looks valid and is not.
	maxResponseBytes = 4 << 20
)

// Response is what the downstream answered, whatever its status. A non-2xx is
// a result here, not an error.
type Response struct {
	Status int
	Body   []byte
}

// TransportError means no response was obtained at all: refused, reset,
// unresolvable, or timed out.
type TransportError struct{ Message string }

func (e *TransportError) Error() string { return e.Message }

// connectTimeoutError is what the dial wrapper reports when its own deadline,
// and not the caller's, ended the dial.
type connectTimeoutError struct{ after time.Duration }

func (e *connectTimeoutError) Error() string {
	return fmt.Sprintf("downstream connect timed out after %s", e.after)
}

// Client makes the mesh's outbound call. It is written over net/http with two
// deadlines on purpose: the contract requires a connect timeout and a total
// one, and a single context deadline cannot tell "the next application is
// unreachable" from "the next application is slow". Under load that
// distinction is the measurement.
type Client struct {
	connectTimeout time.Duration
	requestTimeout time.Duration
	// dial is the base dialer; nil means net.Dialer. Tests replace it to hold
	// a dial open without needing an address that blackholes packets.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
	http *http.Client
}

// NewClient returns a Client with the given connect and total deadlines.
func NewClient(connectTimeout, requestTimeout time.Duration) *Client {
	c := &Client{connectTimeout: connectTimeout, requestTimeout: requestTimeout}
	c.rebuild()
	return c
}

// rebuild (re)creates the http.Client from the Client's current settings.
func (c *Client) rebuild() {
	c.http = &http.Client{
		Transport: &http.Transport{
			// No Proxy: the mesh talks to its neighbours directly, and an
			// ambient HTTP_PROXY must not sit between a hop and its token.
			Proxy:       nil,
			DialContext: c.dialWithDeadline,
		},
		// A redirect is a result to report, not a hop to follow: following it
		// would carry this application's bearer token to wherever it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (c *Client) dialWithDeadline(ctx context.Context, network, addr string) (net.Conn, error) {
	base := c.dial
	if base == nil {
		base = (&net.Dialer{}).DialContext
	}
	dialCtx, cancel := context.WithTimeout(ctx, c.connectTimeout)
	defer cancel()
	conn, err := base(dialCtx, network, addr)
	if err != nil && errors.Is(dialCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, &connectTimeoutError{after: c.connectTimeout}
	}
	return conn, err
}

// PostJSON POSTs body to rawURL with the given headers and reports what came
// back. It returns a *TransportError when no response was obtained.
func (c *Client) PostJSON(ctx context.Context, rawURL string, header http.Header, body []byte) (Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return Response{}, &TransportError{Message: "downstream URL is not a valid URL"}
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return Response{}, &TransportError{Message: fmt.Sprintf("downstream URL has an unsupported scheme: %q", u.Scheme)}
	}
	if u.Host == "" {
		return Response{}, &TransportError{Message: "downstream URL has no host"}
	}

	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return Response{}, &TransportError{Message: err.Error()}
	}
	for k, v := range header {
		req.Header[k] = append([]string(nil), v...)
	}
	req.Header.Set("Content-Type", "application/json")

	res, err := c.http.Do(req)
	if err != nil {
		return Response{}, c.transportError(ctx, err)
	}
	defer res.Body.Close()

	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return Response{}, c.transportError(ctx, err)
	}
	if len(data) > maxResponseBytes {
		return Response{}, &TransportError{Message: fmt.Sprintf("downstream response exceeded %d bytes", maxResponseBytes)}
	}
	return Response{Status: res.StatusCode, Body: data}, nil
}

func (c *Client) transportError(ctx context.Context, err error) error {
	var connect *connectTimeoutError
	switch {
	case errors.As(err, &connect):
		return &TransportError{Message: connect.Error()}
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return &TransportError{Message: fmt.Sprintf("downstream request timed out after %s", c.requestTimeout)}
	}
	return &TransportError{Message: err.Error()}
}
