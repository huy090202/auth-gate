// Package testapi is the HTTP client that cmd/smoke and the load generator
// use to call a deployed auth-gate.
package testapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls auth-gate at Base. Against a localhost base (make dev), it adds
// the role prefix CloudFront would otherwise route by, like the Bruno
// collection's pre-request script.
type Client struct {
	Base  string
	Local bool
	HTTP  *http.Client
}

// New returns a Client for base with its own connection pool.
func New(base string, timeout time.Duration) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("bad -base-url %q", base)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 256
	h := u.Hostname()
	return &Client{
		Base:  base,
		Local: h == "localhost" || h == "127.0.0.1",
		HTTP:  &http.Client{Timeout: timeout, Transport: tr},
	}, nil
}

func (c *Client) url(path string) string {
	if !c.Local {
		return c.Base + path
	}
	switch {
	case strings.HasPrefix(path, "/api/clients"), strings.HasPrefix(path, "/api/portal"), strings.HasPrefix(path, "/api/owners"):
		return c.Base + "/admin" + path
	case strings.HasPrefix(path, "/.well-known/"):
		return c.Base + "/jwks" + path
	default:
		return c.Base + "/verify" + path
	}
}

// Do sends one request and returns the status and up to 1 MiB of the body.
// The error is a transport or encoding error only, never a status.
func (c *Client) Do(ctx context.Context, method, path, key string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url(path), rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("x-internal-access-key", key)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, raw, nil
}

// Call sends one request, requires status want, and decodes the body into
// out when out is not nil.
func (c *Client) Call(ctx context.Context, method, path, key string, body any, want int, out any) error {
	status, raw, err := c.Do(ctx, method, path, key, body)
	if err != nil {
		return err
	}
	if status != want {
		// The error body never carries key material; print it for diagnosis.
		return fmt.Errorf("%s %s: status %d, want %d: %s", method, path, status, want, bytes.TrimSpace(raw))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// RandHex returns n random bytes as 2n hex characters.
func RandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
