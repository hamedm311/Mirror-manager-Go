// Package deploy holds the production deployment files of mirrord (no Go
// code): systemd units (systemd/), sysusers.d and tmpfiles.d entries,
// logrotate.d, nginx samples (nginx/), example configs (examples/) and
// install.sh for RHEL-family hosts.
//
// Its tests check the files statically against the code: every flag a unit
// passes exists on that subcommand (parsed from cmd/mirrord), users, groups
// and directories match the defaults of internal/config, and install.sh
// passes `bash -n`, a --dry-run into an empty DESTDIR (which must stay
// empty) and an idempotent real DESTDIR install.
package deploy
