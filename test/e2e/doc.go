// Package e2e holds end-to-end tests that wire the real processes together:
// the mirrord binary (built once into a temp dir), a private nginx started
// from a temp prefix on 127.0.0.1 high ports, httptest origins, and the agent
// running in-process against temp config/state dirs.
//
// The tests never touch the system nginx, /etc, /run, /var or the internet.
// They are skipped when /usr/sbin/nginx or the go tool is missing, or when
// MIRRORD_NO_NGINX=1.
package e2e
