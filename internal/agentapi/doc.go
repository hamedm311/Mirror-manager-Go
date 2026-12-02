// Package agentapi is the JSON-over-HTTP/1.1 API the agent serves on its unix
// socket (/run/mirrord/agent.sock) and the typed client used by the panel and
// `mirrord ctl` (docs/ARCHITECTURE.md §4 "Agent API").
//
// Security model:
//   - The socket is created 0660; group ownership is set by deployment.
//   - Every accepted connection is checked with SO_PEERCRED before a single
//     byte is read; connections from uids outside the allow-list are closed.
//   - Every mutating request (POST/DELETE) must carry an actor in the
//     X-Mirrord-Actor header; it is validated and handed to the Backend, which
//     audits the action. An optional X-Mirrord-Client-IP header carries the
//     end-user IP the panel saw.
//   - Request bodies are limited to 64 KiB and decoded strictly (unknown
//     fields, trailing data and wrong content types are rejected).
//   - Errors use one envelope: {"error": "<message>", "code": "<code>"}.
//     Internal errors are logged and reported without detail.
//
// Endpoints:
//
//	GET    /v1/status
//	POST   /v1/mirrors/{id}/run | stop | pause | resume
//	POST   /v1/reload
//	POST   /v1/ondemand/{id}/purge      {"path": ""}  ("" = whole mirror)
//	POST   /v1/users                    CreateUserRequest
//	POST   /v1/users/{name}/password    SetPasswordRequest
//	POST   /v1/sessions                 CreateSessionRequest
//	POST   /v1/sessions/{hash}/touch
//	DELETE /v1/sessions/{hash}
//	POST   /v1/login                    LoginRequest (credential check + rate limit)
//	POST   /v1/login/attempts           LoginAttemptRequest (record a failed attempt)
//	POST   /v1/audit                    AuditRequest
//	POST   /v1/users/{name}/role        SetRoleRequest (revokes the user's sessions)
//	POST   /v1/users/{name}/sessions/revoke
//	POST   /v1/users/{name}/totp        EnrollTOTPRequest (secret + current code + login nonce)
//	POST   /v1/users/{name}/totp/reset
//	POST   /v1/notifications/read       MarkReadRequest
//
// The agent implements Backend; Serve (or Server.Serve) exposes it, and
// Client calls it.
package agentapi
