// Package config defines the YAML configuration of mirrord (configuration as code).
//
// Three files live in the config dir (default /etc/mirrord):
//   - mirrord.yaml  — global settings (Global)
//   - mirrors.yaml  — the synced mirrors (MirrorsFile)
//   - ondemand.yaml — the instant mirrors (OnDemandFile)
//
// Load reads all three, applies defaults and validates. A config that fails
// validation must never replace a running valid one.
//
// Durations accept Go syntax ("30m", "2160h") plus whole-day "d" and
// 365-day-year "y" suffixes ("90d", "2y"); sizes accept plain byte counts or
// binary-unit strings ("50G", "400M", "0").
//
// Rsync flags are never free text: a mirror names a Profile (profiles.go) and
// Mirror.Argv builds the exact argv from it. See docs/ARCHITECTURE.md §2 and
// docs/adr/0001-rsync-profiles.md.
package config
