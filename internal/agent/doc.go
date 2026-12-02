// Package agent is the mirrord daemon ("mirrord agent", ARCHITECTURE.md §1
// and §4). It wires the other packages together:
//
//   - a config holder: the validated *config.Config is swapped atomically on
//     Reload; an invalid file is rejected and the previous config stays;
//   - the scheduler loop (every Options.Tick, default 30 s) feeding
//     internal/scheduler decisions into the runs queue of internal/store
//     (shadow mode records "shadow" rows and never executes anything);
//   - the worker loop: ClaimNext → in-process limiter + OS file locks (mirror
//     lock under run_dir/locks and the mirror's legacy_lock) → volume
//     preflight (every profile, script included) → runner.Run with the log in
//     state_dir/logs/runs/YYYY/MM/DD/run-<id>.log → Finish → mirror_state
//     counters → trace file → retry with upstream failover;
//   - stop requests (API) honoured immediately, with a 1 s DB poll as backup;
//   - recovery of runs interrupted by an agent restart or a reboot;
//   - daily maintenance: retention, run-log cleanup, DB backup rotation;
//   - monitoring (monitor.go): the health loop (internal/health; a full pass
//     every health.interval plus a check right after each successful sync,
//     one mirror at a time, verdicts in health_checks and mirror_state),
//     volume sampling every 5 min (volumes + volume_samples) and
//     notifications (internal/notify): run_failed after the final attempt
//     only, mirror_stale / mirror_recovered, volume_low / volume_unmounted /
//     volume_recovered; the fetcher liveness probe (fetcherprobe.go: HEAD on
//     nginx.fetcher_addr every minute, fetcher_down after 3 failures,
//     fetcher_recovered, a status warning while down);
//   - publishing (publish.go): at start and on every reload the rsyncd
//     module file (internal/site) and the instant-mirror nginx vhosts
//     (internal/ondemand: nginx -t, reload, rollback) are regenerated and a
//     public site build is requested; after each successful sync the site is
//     rebuilt, debounced to at most one build per 5 min; instant-mirror
//     access/event logs are ingested every 60 s and one cache is scanned
//     every 5 min; Purge goes to the fetcher's admin endpoint and is
//     audited. Nothing is generated in shadow mode;
//   - the agentapi.Backend implementation served on run_dir/agent.sock.
//
// The agent is the only process that writes the database.
package agent
