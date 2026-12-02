// Package panel is the mirrord admin web UI (docs/ARCHITECTURE.md §5).
//
// The panel reads the database read-only (store.Open(path, true)) and sends
// every mutation to the agent over its unix socket (agentapi): run, stop,
// pause, resume, reload, purge, user management, sessions, login validation,
// notifications and audit entries. It never writes the DB itself.
//
// Rendering uses a-h/templ components (*.templ, generated *_templ.go files
// are committed) and the static files embedded from web/static (plain CSS
// with design tokens, a small vanilla JS file, OFL fonts). Persian (RTL) is
// the default language with an English toggle; every visible string comes
// from i18n/{fa,en}.json.
//
// Security:
//   - Sessions: the cookie holds a random token, the agent stores only its
//     sha256. Each request re-reads the session from the DB and enforces the
//     30 min idle and 12 h absolute limits; the agent's TouchSession extends
//     it (at most once a minute, never for background polling).
//   - CSRF: every POST carries the session's CSRF token in a hidden field
//     (the login form uses a double-submit cookie); cross-site requests are
//     refused using Sec-Fetch-Site too.
//   - Admins must have TOTP: an admin without a secret is sent through an
//     enrolment step (secret shown as text and as an otpauth URI, optional
//     QR image) before any session exists. Login rate limiting, lockout and
//     TOTP replay protection live in the agent.
//   - Roles viewer < operator < admin are checked in every handler, and
//     controls a role may not use are not rendered.
//   - Headers: a strict CSP (no inline script or style), X-Frame-Options
//     DENY, Referrer-Policy same-origin, nosniff; request bodies are bounded;
//     redirects after login only go to same-origin paths.
package panel
