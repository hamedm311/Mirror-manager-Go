package ondemand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
)

// Purge errors (wrapped with the fetcher's message).
var (
	ErrFetcherUnavailable = errors.New("fetcher admin endpoint unreachable")
	ErrPurgeUnknown       = errors.New("unknown instant mirror")
	ErrPurgeInvalid       = errors.New("invalid purge path")
	ErrPurgeUnauthorized  = errors.New("fetcher rejected the admin secret")
)

// PurgeClient calls the fetcher's admin endpoint (POST /admin/purge and
// /admin/reload with "Authorization: Bearer <secret>") on a unix socket
// ("unix:/path", the default) or a loopback ip:port. The secret file is
// re-read on every call (rotation needs no agent restart) and must be a
// regular file of mode 0600 or stricter.
//
// On a unix socket the secret is sent only after SO_PEERCRED shows that the
// listener belongs to PeerUID (the fetch user), so a process that took the
// socket's place never receives it. A TCP address cannot be checked that
// way (any local user can bind a free loopback port): use it only on a host
// without untrusted local users.
type PurgeClient struct {
	Addr       string // default fetcher.DefaultAdminAddr
	SecretFile string // e.g. /etc/mirrord/fetcher-admin.secret
	// PeerUID, when >= 0, is the uid the unix-socket listener must run as.
	// Use NoPeerCheck (-1) to skip the check (tests); the zero value
	// means uid 0.
	PeerUID int
	HTTP    *http.Client // default: no proxy, 5 min timeout (dials Addr)
}

// NoPeerCheck disables the SO_PEERCRED check of PurgeClient.PeerUID.
const NoPeerCheck = -1

// ErrFetcherImpostor is returned when the admin socket is not served by
// the fetch user: the secret is not sent.
var ErrFetcherImpostor = errors.New("fetcher admin socket is served by an unexpected user")

// Purge removes path ("" = the whole cache) of mirror through the fetcher,
// which takes the same per-path lock as its downloads.
func (c *PurgeClient) Purge(ctx context.Context, mirror, path string) (fetcher.PurgeResult, error) {
	body, err := json.Marshal(fetcher.PurgeRequest{Mirror: mirror, Path: path})
	if err != nil {
		return fetcher.PurgeResult{}, err
	}
	var out fetcher.PurgeResult
	if err := c.post(ctx, fetcher.PurgePath, body, &out); err != nil {
		return fetcher.PurgeResult{}, fmt.Errorf("purge: %w", err)
	}
	return out, nil
}

// Reload asks the fetcher to re-read ondemand.yaml (POST /admin/reload), so
// a reloaded config (new or changed instant mirrors) takes effect at once.
// It returns the number of instant mirrors the fetcher now serves.
func (c *PurgeClient) Reload(ctx context.Context) (int, error) {
	var out fetcher.ReloadResult
	if err := c.post(ctx, fetcher.ReloadPath, nil, &out); err != nil {
		return 0, fmt.Errorf("fetcher reload: %w", err)
	}
	return out.InstantMirrors, nil
}

// post sends an authenticated admin request and decodes the JSON answer.
func (c *PurgeClient) post(ctx context.Context, path string, body []byte, out any) error {
	addr := c.Addr
	if addr == "" {
		addr = fetcher.DefaultAdminAddr
	}
	network, dialAddr, err := config.SplitAddr(addr)
	if err != nil {
		return fmt.Errorf("admin address: %w", err)
	}
	host := dialAddr
	if network == "tcp" {
		h, _, _ := net.SplitHostPort(dialAddr)
		if ip := net.ParseIP(h); ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("admin address %q must be a unix socket or a loopback ip:port", addr)
		}
	} else {
		host = "fetcher-admin"
	}
	secret, err := fetcher.ReadSecretFile(c.SecretFile)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+host+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(secret))
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialChecked(ctx, network, dialAddr, c.PeerUID)
			}}}
	}
	resp, err := hc.Do(req)
	if errors.Is(err, ErrFetcherImpostor) {
		return err
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrFetcherUnavailable, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		var kind error
		switch resp.StatusCode {
		case http.StatusNotFound:
			kind = ErrPurgeUnknown
		case http.StatusBadRequest:
			kind = ErrPurgeInvalid
		case http.StatusUnauthorized:
			kind = ErrPurgeUnauthorized
		default:
			kind = fmt.Errorf("fetcher answered %d", resp.StatusCode)
		}
		return fmt.Errorf("%w: %s", kind, e.Error)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("decode answer: %w", err)
	}
	return nil
}

// dialChecked dials the admin address; on a unix socket it verifies with
// SO_PEERCRED that the listener runs as wantUID (unless NoPeerCheck) before
// any byte (the secret) is written.
func dialChecked(ctx context.Context, network, addr string, wantUID int) (net.Conn, error) {
	c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, addr)
	if err != nil || network != "unix" || wantUID == NoPeerCheck {
		return c, err
	}
	uid, err := peerUID(c)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("%w: %v", ErrFetcherImpostor, err)
	}
	if uid != wantUID {
		c.Close()
		return nil, fmt.Errorf("%w: %s is served by uid %d, want %d", ErrFetcherImpostor, addr, uid, wantUID)
	}
	return c, nil
}

// peerUID reads SO_PEERCRED of a unix-socket connection.
func peerUID(c net.Conn) (int, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		cred *unix.Ucred
		cerr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if cerr != nil {
		return 0, fmt.Errorf("SO_PEERCRED: %w", cerr)
	}
	return int(cred.Uid), nil
}
