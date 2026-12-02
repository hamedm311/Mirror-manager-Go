package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// DefaultClientTimeout bounds a whole request (connect, send, response).
const DefaultClientTimeout = 30 * time.Second

// maxResponseBytes bounds how much of a response the client will read.
const maxResponseBytes = 4 << 20

// Client calls the agent API over its unix socket. It is safe for concurrent
// use. Per-call deadlines can be tightened further with the ctx argument.
type Client struct {
	hc     *http.Client
	socket string
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithTimeout sets the overall per-request timeout (default 30 s; ≤0 keeps it).
func WithTimeout(d time.Duration) ClientOption {
	return func(c *Client) {
		if d > 0 {
			c.hc.Timeout = d
		}
	}
}

// NewClient returns a client for the agent socket at socketPath.
func NewClient(socketPath string, opts ...ClientOption) *Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "unix", socketPath)
		},
		DisableCompression:    true,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 0, // covered by Client.Timeout; purge may be slow
	}
	c := &Client{
		hc: &http.Client{
			Transport: tr,
			Timeout:   DefaultClientTimeout,
			// The API never redirects; following one could turn a POST into a GET.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		socket: socketPath,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Close releases idle connections.
func (c *Client) Close() { c.hc.CloseIdleConnections() }

// base host is ignored by the unix dialer; it only has to be valid.
const baseURL = "http://mirrord-agent"

func (c *Client) do(ctx context.Context, method, path string, caller Caller, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("agentapi: encode %s %s: %w", method, path, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
	if err != nil {
		return fmt.Errorf("agentapi: %s %s: %w", method, path, err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if caller.Actor != "" {
		req.Header.Set(HeaderActor, caller.Actor)
	}
	if caller.IP != "" {
		req.Header.Set(HeaderClientIP, caller.IP)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("agentapi: %s %s via %s: %w", method, path, c.socket, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("agentapi: %s %s: read response: %w", method, path, err)
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("agentapi: %s %s: response exceeds %d bytes", method, path, maxResponseBytes)
	}
	if resp.StatusCode/100 != 2 {
		var ae Error
		if json.Unmarshal(data, &ae) != nil || ae.Code == "" {
			return &Error{Code: CodeInternal, Message: fmt.Sprintf("unexpected HTTP %d from agent", resp.StatusCode)}
		}
		return &ae
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("agentapi: %s %s: decode response: %w", method, path, err)
	}
	return nil
}

func esc(s string) string { return url.PathEscape(s) }

// Path parameters are validated client-side too, so a value such as "../x"
// can never be re-routed by path cleaning on the server.
func checkParam(ok bool, what string) error {
	if !ok {
		return badf("invalid %s", what)
	}
	return nil
}

// Status returns the agent's live status. Caller is optional.
func (c *Client) Status(ctx context.Context, caller Caller) (StatusResponse, error) {
	var out StatusResponse
	err := c.do(ctx, http.MethodGet, "/v1/status", caller, nil, &out)
	return out, err
}

func (c *Client) mirrorAction(ctx context.Context, caller Caller, id, action string, out any) error {
	if err := checkParam(ValidID(id), "mirror id"); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/v1/mirrors/"+esc(id)+"/"+action, caller, nil, out)
}

// Run queues a manual run of a mirror.
func (c *Client) Run(ctx context.Context, caller Caller, mirrorID string) (RunResponse, error) {
	var out RunResponse
	err := c.mirrorAction(ctx, caller, mirrorID, "run", &out)
	return out, err
}

// Stop cancels a queued run or requests a running one to stop.
func (c *Client) Stop(ctx context.Context, caller Caller, mirrorID string) (RunResponse, error) {
	var out RunResponse
	err := c.mirrorAction(ctx, caller, mirrorID, "stop", &out)
	return out, err
}

// Pause pauses scheduling of a mirror.
func (c *Client) Pause(ctx context.Context, caller Caller, mirrorID string) (PauseResponse, error) {
	var out PauseResponse
	err := c.mirrorAction(ctx, caller, mirrorID, "pause", &out)
	return out, err
}

// Resume resumes scheduling of a mirror.
func (c *Client) Resume(ctx context.Context, caller Caller, mirrorID string) (PauseResponse, error) {
	var out PauseResponse
	err := c.mirrorAction(ctx, caller, mirrorID, "resume", &out)
	return out, err
}

// Reload asks the agent to reload its configuration.
func (c *Client) Reload(ctx context.Context, caller Caller) (ReloadResponse, error) {
	var out ReloadResponse
	err := c.do(ctx, http.MethodPost, "/v1/reload", caller, nil, &out)
	return out, err
}

// Purge removes path ("" = everything) from an instant mirror's cache.
func (c *Client) Purge(ctx context.Context, caller Caller, ondemandID, path string) (PurgeResponse, error) {
	var out PurgeResponse
	if err := checkParam(ValidID(ondemandID), "instant mirror id"); err != nil {
		return out, err
	}
	err := c.do(ctx, http.MethodPost, "/v1/ondemand/"+esc(ondemandID)+"/purge", caller, PurgeRequest{Path: path}, &out)
	return out, err
}

// CreateUser creates a panel user.
func (c *Client) CreateUser(ctx context.Context, caller Caller, req CreateUserRequest) (UserInfo, error) {
	var out UserInfo
	err := c.do(ctx, http.MethodPost, "/v1/users", caller, req, &out)
	return out, err
}

// SetPassword changes a user's password and revokes their sessions.
func (c *Client) SetPassword(ctx context.Context, caller Caller, name string, req SetPasswordRequest) (SetPasswordResponse, error) {
	var out SetPasswordResponse
	if err := checkParam(ValidUserName(name), "user name"); err != nil {
		return out, err
	}
	err := c.do(ctx, http.MethodPost, "/v1/users/"+esc(name)+"/password", caller, req, &out)
	return out, err
}

// CreateSession stores a new session (token hash only).
func (c *Client) CreateSession(ctx context.Context, caller Caller, req CreateSessionRequest) (CreateSessionResponse, error) {
	var out CreateSessionResponse
	err := c.do(ctx, http.MethodPost, "/v1/sessions", caller, req, &out)
	return out, err
}

// TouchSession updates a session's last-seen time (idle timeout).
func (c *Client) TouchSession(ctx context.Context, caller Caller, tokenHash string) error {
	if err := checkParam(ValidTokenHash(tokenHash), "session hash"); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/v1/sessions/"+esc(tokenHash)+"/touch", caller, nil, nil)
}

// DeleteSession revokes a session (logout).
func (c *Client) DeleteSession(ctx context.Context, caller Caller, tokenHash string) error {
	if err := checkParam(ValidTokenHash(tokenHash), "session hash"); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/v1/sessions/"+esc(tokenHash), caller, nil, nil)
}

// ValidateLogin checks credentials under the agent's shared rate limit.
func (c *Client) ValidateLogin(ctx context.Context, caller Caller, req LoginRequest) (LoginResponse, error) {
	var out LoginResponse
	err := c.do(ctx, http.MethodPost, "/v1/login", caller, req, &out)
	return out, err
}

// RecordLoginAttempt records a failed login attempt seen by the panel.
func (c *Client) RecordLoginAttempt(ctx context.Context, caller Caller, req LoginAttemptRequest) error {
	return c.do(ctx, http.MethodPost, "/v1/login/attempts", caller, req, nil)
}

// Audit appends a panel-originated audit entry.
func (c *Client) Audit(ctx context.Context, caller Caller, req AuditRequest) error {
	return c.do(ctx, http.MethodPost, "/v1/audit", caller, req, nil)
}

// IsUnavailable reports whether err means the agent could not be reached
// (socket missing, connection refused, timeout) rather than an API error.
func IsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Code == CodeUnavailable
	}
	var ne net.Error
	var oe *net.OpError
	return errors.As(err, &oe) || (errors.As(err, &ne) && ne.Timeout()) || errors.Is(err, context.DeadlineExceeded)
}
