package panel

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// ---- notifications ----

const notesPageSize = 50

type notesData struct {
	Notes      []store.Notification
	UnreadOnly bool
	Before     int64
	NextBefore int64
}

func (s *Server) handleNotifications(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d := notesData{UnreadOnly: q.Get("unread") == "1"}
	d.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
	d.Before = max(d.Before, 0)
	var err error
	d.Notes, err = s.st.ListNotifications(r.Context(), store.NotificationFilter{UnreadOnly: d.UnreadOnly, BeforeID: d.Before, Limit: notesPageSize})
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	if len(d.Notes) == notesPageSize {
		d.NextBefore = d.Notes[len(d.Notes)-1].ID
	}
	s.render(w, r, http.StatusOK, notificationsPage(s.newCtx(w, r, "notifications"), d))
}

func (s *Server) handleNotificationsRead(w http.ResponseWriter, r *http.Request) {
	req := agentapi.MarkReadRequest{All: r.PostFormValue("all") == "1"}
	if !req.All {
		for _, v := range r.PostForm["id"] {
			id, ok := parseID(v)
			if !ok || len(req.IDs) >= agentapi.MaxMarkReadIDs {
				s.renderError(w, r, http.StatusBadRequest, "err.bad_request")
				return
			}
			req.IDs = append(req.IDs, id)
		}
		if len(req.IDs) == 0 {
			s.renderError(w, r, http.StatusBadRequest, "err.bad_request")
			return
		}
	}
	ctx, cancel := agentCtx(r)
	defer cancel()
	res, err := s.agent.MarkNotificationsRead(ctx, s.caller(r), req)
	s.done(w, r, "/notifications", err, "flash.marked_read", itoa(res.Marked))
}

// ---- users (admin) ----

type userRow struct {
	User     store.User
	Sessions int
	Self     bool
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.st.ListUsers(r.Context())
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	me := identityFrom(r.Context())
	rows := make([]userRow, 0, len(users))
	for _, u := range users {
		ss, err := s.st.ListUserSessions(r.Context(), u.ID)
		if err != nil {
			s.dbError(w, r, err)
			return
		}
		live := 0
		now := s.now().Unix()
		for _, x := range ss {
			if now < x.ExpiresAt && now-x.LastSeenAt < int64(SessionIdle.Seconds()) {
				live++
			}
		}
		rows = append(rows, userRow{User: u, Sessions: live, Self: me != nil && me.user.ID == u.ID})
	}
	s.render(w, r, http.StatusOK, usersPage(s.newCtx(w, r, "users"), rows))
}

func (s *Server) handleUserCreate(w http.ResponseWriter, r *http.Request) {
	req := agentapi.CreateUserRequest{
		Name: strings.TrimSpace(r.PostFormValue("name")), Role: r.PostFormValue("role"), Password: r.PostFormValue("password"),
	}
	if !agentapi.ValidUserName(req.Name) || !agentapi.ValidRole(req.Role) || req.Password == "" {
		setFlash(w, flash{Key: "users.invalid"})
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), slowAgentTimeout)
	defer cancel()
	_, err := s.agent.CreateUser(ctx, s.caller(r), req)
	s.done(w, r, "/users", err, "flash.user_created", req.Name)
}

func (s *Server) handleUserAction(w http.ResponseWriter, r *http.Request) {
	name, action := chi.URLParam(r, "name"), chi.URLParam(r, "action")
	if !agentapi.ValidUserName(name) {
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), slowAgentTimeout)
	defer cancel()
	c := s.caller(r)
	var (
		err    error
		okKey  string
		detail string
	)
	switch action {
	case "role":
		role := r.PostFormValue("role")
		if !agentapi.ValidRole(role) {
			s.renderError(w, r, http.StatusBadRequest, "err.bad_request")
			return
		}
		var res agentapi.RevokeSessionsResponse
		res, err = s.agent.SetRole(ctx, c, name, agentapi.SetRoleRequest{Role: role})
		okKey, detail = "flash.role_changed", itoa(res.SessionsRevoked)
	case "password":
		pw := r.PostFormValue("password")
		if pw == "" {
			setFlash(w, flash{Key: "users.invalid"})
			http.Redirect(w, r, "/users", http.StatusSeeOther)
			return
		}
		var res agentapi.SetPasswordResponse
		res, err = s.agent.SetPassword(ctx, c, name, agentapi.SetPasswordRequest{Password: pw})
		okKey, detail = "flash.password_set", itoa(res.SessionsRevoked)
	case "revoke":
		var res agentapi.RevokeSessionsResponse
		res, err = s.agent.RevokeSessions(ctx, c, name)
		okKey, detail = "flash.sessions_revoked", itoa(res.SessionsRevoked)
	case "totp-reset":
		err = s.agent.ResetTOTP(ctx, c, name)
		okKey = "flash.totp_reset"
	default:
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
		return
	}
	s.done(w, r, "/users", err, okKey, detail)
}

// ---- audit (admin) ----

const auditPageSize = 50

type auditData struct {
	Entries []store.AuditEntry
	Total   int
	Filter  store.AuditFilter
	Offset  int
	Prev    int
	Next    int
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clip := func(v string) string {
		v = strings.TrimSpace(v)
		if len(v) > 100 {
			v = v[:100]
		}
		return v
	}
	f := store.AuditFilter{Actor: clip(q.Get("actor")), Action: clip(q.Get("action")), Target: clip(q.Get("target")), Limit: auditPageSize}
	f.Offset, _ = strconv.Atoi(q.Get("offset"))
	f.Offset = min(max(f.Offset, 0), 1_000_000)
	entries, total, err := s.st.ListAudit(r.Context(), f)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	d := auditData{Entries: entries, Total: total, Filter: f, Offset: f.Offset, Prev: -1, Next: -1}
	if f.Offset > 0 {
		d.Prev = max(f.Offset-auditPageSize, 0)
	}
	if f.Offset+len(entries) < total {
		d.Next = f.Offset + auditPageSize
	}
	s.render(w, r, http.StatusOK, auditPage(s.newCtx(w, r, "audit"), d))
}

// ---- config (read-only) ----

const maxConfigFileBytes = 1 << 20

type configFile struct {
	Name    string
	Text    string
	Missing bool
	ErrText string
}

type configData struct {
	Dir      string
	Files    []configFile
	CheckErr []string
	Mirrors  int
	OnDemand int
}

// secretLineRe matches YAML keys that look like inline secrets (the config
// keeps secrets in files, but a mistake must not be shown). Group 2 is the key.
var secretLineRe = regexp.MustCompile(`(?i)^(\s*(?:#\s*)?(?:-\s*)?"?([a-z0-9_]*(?:token|password|passwd|secret|api_?key|private_?key)[a-z0-9_]*)"?\s*:\s*)(\S.*)$`)

// userinfoRe matches credentials embedded in URLs.
var userinfoRe = regexp.MustCompile(`(://)[^/@\s:]+:[^/@\s]+@`)

// redactYAML hides inline secret values; *_file keys (paths) are kept.
func redactYAML(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if m := secretLineRe.FindStringSubmatch(l); m != nil && !strings.HasSuffix(strings.ToLower(m[2]), "_file") {
			lines[i] = m[1] + "«redacted»"
			continue
		}
		lines[i] = userinfoRe.ReplaceAllString(l, "${1}«redacted»@")
	}
	return strings.Join(lines, "\n")
}

func readConfigFile(dir, name string) configFile {
	cf := configFile{Name: name}
	f, err := os.Open(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		cf.Missing = true
		return cf
	}
	if err != nil {
		cf.ErrText = err.Error()
		return cf
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxConfigFileBytes+1))
	if err != nil {
		cf.ErrText = err.Error()
		return cf
	}
	if len(b) > maxConfigFileBytes {
		b = b[:maxConfigFileBytes]
		cf.ErrText = "truncated"
	}
	cf.Text = redactYAML(strings.ToValidUTF8(string(b), "�"))
	return cf
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	dir := s.opts.ConfigDir
	d := configData{Dir: dir}
	for _, n := range configFiles {
		d.Files = append(d.Files, readConfigFile(dir, n))
	}
	cfg, err := config.Load(dir)
	if err != nil {
		for _, l := range strings.Split(err.Error(), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				d.CheckErr = append(d.CheckErr, l)
			}
		}
	} else {
		d.Mirrors, d.OnDemand = len(cfg.Mirrors), len(cfg.OnDemand)
	}
	s.render(w, r, http.StatusOK, configPage(s.newCtx(w, r, "config"), d))
}

func (s *Server) handleConfigReload(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), slowAgentTimeout)
	defer cancel()
	res, err := s.agent.Reload(ctx, s.caller(r))
	detail := ""
	if err == nil {
		detail = strings.Join(res.Warnings, "; ")
	}
	s.done(w, r, "/config", err, "flash.reloaded", detail)
}

func notesURL(unread bool, before int64) string {
	q := url.Values{}
	if unread {
		q.Set("unread", "1")
	}
	if before > 0 {
		q.Set("before", itoa(before))
	}
	if len(q) == 0 {
		return "/notifications"
	}
	return "/notifications?" + q.Encode()
}

func auditURL(f store.AuditFilter, offset int) string {
	q := url.Values{}
	for k, v := range map[string]string{"actor": f.Actor, "action": f.Action, "target": f.Target} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if offset > 0 {
		q.Set("offset", itoaI(offset))
	}
	if len(q) == 0 {
		return "/audit"
	}
	return "/audit?" + q.Encode()
}
