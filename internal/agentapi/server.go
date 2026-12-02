package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// PeerCred is the identity of the process at the other end of a unix socket.
type PeerCred struct {
	PID int32
	UID uint32
	GID uint32
}

// PeerCredFunc reads the peer credentials of an accepted connection.
type PeerCredFunc func(*net.UnixConn) (PeerCred, error)

// UnixPeerCred reads SO_PEERCRED of c.
func UnixPeerCred(c *net.UnixConn) (PeerCred, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return PeerCred{}, fmt.Errorf("peer cred: %w", err)
	}
	var (
		uc   *unix.Ucred
		uerr error
	)
	if err := raw.Control(func(fd uintptr) {
		uc, uerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return PeerCred{}, fmt.Errorf("peer cred: %w", err)
	}
	if uerr != nil {
		return PeerCred{}, fmt.Errorf("peer cred: getsockopt SO_PEERCRED: %w", uerr)
	}
	return PeerCred{PID: uc.Pid, UID: uc.Uid, GID: uc.Gid}, nil
}

// Server serves a Backend on a unix socket.
type Server struct {
	Backend Backend
	// AllowedUIDs lists the peer uids that may connect. Root is NOT implied:
	// the agent passes {0, panel uid}. An empty list rejects everyone.
	AllowedUIDs []uint32
	// AllowUID, when non-nil, replaces AllowedUIDs and is asked for every
	// accepted connection, so the allowed set can change while serving
	// (config reload, panel user created after start).
	AllowUID func(uid uint32) bool
	// PeerCred overrides how peer credentials are read (tests). nil means
	// UnixPeerCred.
	PeerCred PeerCredFunc
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// ShutdownGrace bounds how long in-flight requests may finish after the
	// context is cancelled (default 10 s).
	ShutdownGrace time.Duration
}

// Serve listens on socketPath and serves b until ctx is cancelled. Only peers
// whose uid is in allowedUIDs are accepted.
func Serve(ctx context.Context, socketPath string, b Backend, allowedUIDs []uint32) error {
	s := &Server{Backend: b, AllowedUIDs: allowedUIDs}
	return s.Serve(ctx, socketPath)
}

// Listen prepares socketPath and returns a listener on it with mode 0660.
// A stale socket file is removed; a non-socket file or a socket that still
// accepts connections is an error. The listener unlinks the file on Close.
// The socket keeps the creating process's group; see ListenGroup.
func Listen(socketPath string) (*net.UnixListener, error) {
	return ListenGroup(socketPath, -1)
}

// ListenGroup is Listen, then changes the socket's group to gid (owner
// unchanged) so members of that group (the panel) pass the filesystem
// permission check (ARCHITECTURE §1: 0660 root:mirrord). gid < 0 keeps the
// group. A failing chown closes the listener and is an error.
func ListenGroup(socketPath string, gid int) (*net.UnixListener, error) {
	if !filepath.IsAbs(socketPath) {
		return nil, fmt.Errorf("agentapi: socket path %q is not absolute", socketPath)
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o750); err != nil {
		return nil, fmt.Errorf("agentapi: socket dir: %w", err)
	}
	if err := removeStaleSocket(socketPath); err != nil {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("agentapi: listen %s: %w", socketPath, err)
	}
	// Between bind and chmod the socket has umask permissions; the peer
	// credential check guards that window.
	if err := os.Chmod(socketPath, 0o660); err != nil {
		ln.Close()
		return nil, fmt.Errorf("agentapi: chmod %s: %w", socketPath, err)
	}
	ln.SetUnlinkOnClose(true)
	if gid >= 0 {
		if err := SetSocketGroup(socketPath, gid); err != nil {
			ln.Close()
			return nil, err
		}
	}
	return ln, nil
}

// SetSocketGroup sets the group of the socket file at path to gid and its
// mode to 0660 (the owner is not changed).
func SetSocketGroup(path string, gid int) error {
	if err := os.Lchown(path, -1, gid); err != nil {
		return fmt.Errorf("agentapi: chown %s to gid %d: %w", path, gid, err)
	}
	if err := os.Chmod(path, 0o660); err != nil {
		return fmt.Errorf("agentapi: chmod %s: %w", path, err)
	}
	return nil
}

func removeStaleSocket(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("agentapi: stat %s: %w", path, err)
	}
	if fi.Mode().Type() != os.ModeSocket {
		return fmt.Errorf("agentapi: %s exists and is not a socket; refusing to remove it", path)
	}
	if c, err := net.DialTimeout("unix", path, 500*time.Millisecond); err == nil {
		c.Close()
		return fmt.Errorf("agentapi: %s is in use by another process", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("agentapi: remove stale socket %s: %w", path, err)
	}
	return nil
}

// Serve listens on socketPath (see Listen) and serves until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, socketPath string) error {
	ln, err := Listen(socketPath)
	if err != nil {
		return err
	}
	return s.ServeListener(ctx, ln)
}

// ServeListener serves on an existing unix listener until ctx is cancelled,
// then shuts down gracefully and closes ln.
func (s *Server) ServeListener(ctx context.Context, ln *net.UnixListener) error {
	if s.Backend == nil {
		ln.Close()
		return errors.New("agentapi: nil Backend")
	}
	log := s.logger()
	grace := s.ShutdownGrace
	if grace <= 0 {
		grace = 10 * time.Second
	}
	cl := &credListener{UnixListener: ln, s: s, log: log}
	hs := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // whole-mirror purge or reload can be slow
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext: func(net.Listener) context.Context {
			// In-flight requests survive cancellation until ShutdownGrace.
			return context.WithoutCancel(ctx)
		},
		ConnContext: func(cctx context.Context, c net.Conn) context.Context {
			if cc, ok := c.(*credConn); ok {
				return context.WithValue(cctx, credKey{}, cc.cred)
			}
			return cctx
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		if err := hs.Shutdown(sctx); err != nil {
			log.Warn("agent api shutdown", "err", err)
			hs.Close()
		}
	}()
	if s.AllowUID != nil {
		log.Info("agent api listening", "socket", ln.Addr().String())
	} else {
		log.Info("agent api listening", "socket", ln.Addr().String(), "allowed_uids", s.AllowedUIDs)
	}
	err := hs.Serve(cl)
	if errors.Is(err, http.ErrServerClosed) {
		<-done
		return nil
	}
	// Serve failed on its own; make sure the shutdown goroutine ends.
	hs.Close()
	return fmt.Errorf("agentapi: serve: %w", err)
}

func (s *Server) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// credListener rejects connections from disallowed uids before the HTTP
// server reads anything from them.
type credListener struct {
	*net.UnixListener
	s   *Server
	log *slog.Logger
}

func (s *Server) allowed(uid uint32) bool {
	if s.AllowUID != nil {
		return s.AllowUID(uid)
	}
	return slices.Contains(s.AllowedUIDs, uid)
}

type credConn struct {
	*net.UnixConn
	cred PeerCred
}

type credKey struct{}

func (l *credListener) Accept() (net.Conn, error) {
	get := l.s.PeerCred
	if get == nil {
		get = UnixPeerCred
	}
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		cred, err := get(c)
		if err != nil {
			l.log.Warn("agent api: rejecting connection: cannot read peer credentials", "err", err)
			c.Close()
			continue
		}
		if !l.s.allowed(cred.UID) {
			l.log.Warn("agent api: rejecting connection from unauthorised uid", "uid", cred.UID, "pid", cred.PID)
			c.Close()
			continue
		}
		return &credConn{UnixConn: c, cred: cred}, nil
	}
}

// ---- HTTP handling ----

type handlerFunc func(w http.ResponseWriter, r *http.Request, c Caller) (any, error)

type ok struct{}

// Handler returns the API's http.Handler. Requests whose connection did not
// pass the peer-credential check (no credentials in the context) are refused,
// so the handler is safe even if mounted on another listener by mistake.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	b := s.Backend
	route := func(pattern, method string, h handlerFunc) {
		mux.Handle(pattern, s.wrap(method, h))
	}

	route("/v1/status", http.MethodGet, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		return b.Status(r.Context(), c)
	})
	route("/v1/mirrors/{id}/{action}", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		id := r.PathValue("id")
		if !ValidID(id) {
			return nil, badf("invalid mirror id")
		}
		if err := decodeOptionalEmpty(w, r); err != nil {
			return nil, err
		}
		ctx := r.Context()
		switch r.PathValue("action") {
		case "run":
			return b.Run(ctx, c, id)
		case "stop":
			return b.Stop(ctx, c, id)
		case "pause":
			return b.Pause(ctx, c, id)
		case "resume":
			return b.Resume(ctx, c, id)
		}
		return nil, Errorf(CodeNotFound, "unknown action %q", r.PathValue("action"))
	})
	route("/v1/reload", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		if err := decodeOptionalEmpty(w, r); err != nil {
			return nil, err
		}
		return b.Reload(r.Context(), c)
	})
	route("/v1/ondemand/{id}/purge", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		id := r.PathValue("id")
		if !ValidID(id) {
			return nil, badf("invalid instant mirror id")
		}
		var req PurgeRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return b.Purge(r.Context(), c, id, req.Path)
	})
	route("/v1/users", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		var req CreateUserRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return b.CreateUser(r.Context(), c, req)
	})
	route("/v1/users/{name}/password", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		name := r.PathValue("name")
		if !ValidUserName(name) {
			return nil, badf("invalid user name")
		}
		var req SetPasswordRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return b.SetPassword(r.Context(), c, name, req)
	})
	route("/v1/sessions", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		var req CreateSessionRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return b.CreateSession(r.Context(), c, req)
	})
	route("/v1/sessions/{hash}", http.MethodDelete, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		h := r.PathValue("hash")
		if !ValidTokenHash(h) {
			return nil, badf("invalid session hash")
		}
		if err := decodeOptionalEmpty(w, r); err != nil {
			return nil, err
		}
		return ok{}, b.DeleteSession(r.Context(), c, h)
	})
	route("/v1/sessions/{hash}/touch", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		h := r.PathValue("hash")
		if !ValidTokenHash(h) {
			return nil, badf("invalid session hash")
		}
		if err := decodeOptionalEmpty(w, r); err != nil {
			return nil, err
		}
		return ok{}, b.TouchSession(r.Context(), c, h)
	})
	route("/v1/login", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		var req LoginRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return b.ValidateLogin(r.Context(), c, req)
	})
	route("/v1/login/attempts", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		var req LoginAttemptRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return ok{}, b.RecordLoginAttempt(r.Context(), c, req)
	})
	route("/v1/audit", http.MethodPost, func(w http.ResponseWriter, r *http.Request, c Caller) (any, error) {
		var req AuditRequest
		if err := decodeBody(w, r, &req); err != nil {
			return nil, err
		}
		if err := req.validate(); err != nil {
			return nil, err
		}
		return ok{}, b.Audit(r.Context(), c, req)
	})
	panelRoutes(b, route)
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, Errorf(CodeNotFound, "no such endpoint"))
	}))
	return mux
}

func (s *Server) wrap(method string, h handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log := s.logger()
		cred, hasCred := r.Context().Value(credKey{}).(PeerCred)
		if !hasCred {
			writeError(w, Errorf(CodeForbidden, "peer credentials unavailable"))
			return
		}
		if r.Method != method {
			w.Header().Set("Allow", method)
			writeError(w, Errorf(CodeMethodNotAllowed, "method %s not allowed", r.Method))
			return
		}
		c := Caller{
			Actor: r.Header.Get(HeaderActor),
			IP:    r.Header.Get(HeaderClientIP),
			UID:   cred.UID,
			GID:   cred.GID,
			PID:   cred.PID,
		}
		if err := validateCaller(c, method != http.MethodGet); err != nil {
			writeError(w, err)
			return
		}
		res, err := h(w, r, c)
		if err != nil {
			ae, internal := toAPIError(err)
			if internal {
				log.Error("agent api: request failed", "method", r.Method, "path", r.URL.Path,
					"actor", c.Actor, "uid", c.UID, "err", err)
			} else {
				log.Info("agent api: request rejected", "method", r.Method, "path", r.URL.Path,
					"actor", c.Actor, "uid", c.UID, "code", ae.Code, "err", ae.Message)
			}
			writeError(w, ae)
			return
		}
		log.Debug("agent api: request", "method", r.Method, "path", r.URL.Path, "actor", c.Actor, "uid", c.UID)
		writeJSON(w, http.StatusOK, res)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	_ = enc.Encode(v) // client gone; nothing useful to do
}

func writeError(w http.ResponseWriter, err error) {
	ae, _ := toAPIError(err)
	writeJSON(w, ae.Code.HTTPStatus(), ae)
}

// decodeBody strictly decodes exactly one JSON object into dst.
func decodeBody(w http.ResponseWriter, r *http.Request, dst any) error {
	if err := checkContentType(r); err != nil {
		return err
	}
	return decodeStrict(http.MaxBytesReader(w, r.Body, MaxBodyBytes), dst, false)
}

// decodeOptionalEmpty accepts an empty body or exactly "{}".
func decodeOptionalEmpty(w http.ResponseWriter, r *http.Request) error {
	if r.ContentLength == 0 && len(r.TransferEncoding) == 0 {
		return nil
	}
	if r.Header.Get("Content-Type") != "" {
		if err := checkContentType(r); err != nil {
			return err
		}
	}
	var v struct{}
	return decodeStrict(http.MaxBytesReader(w, r.Body, MaxBodyBytes), &v, true)
}

func checkContentType(r *http.Request) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return Errorf(CodeUnsupportedMedia, "Content-Type must be application/json")
	}
	return nil
}

func decodeStrict(body io.Reader, dst any, allowEmpty bool) error {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			return Errorf(CodeTooLarge, "request body exceeds %d bytes", MaxBodyBytes)
		case errors.Is(err, io.EOF):
			if allowEmpty {
				return nil
			}
			return badf("empty request body")
		}
		return badf("invalid JSON body: %v", err)
	}
	// Exactly one value: anything else after it is an error.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return Errorf(CodeTooLarge, "request body exceeds %d bytes", MaxBodyBytes)
		}
		return badf("invalid JSON body: trailing data")
	}
	return nil
}
