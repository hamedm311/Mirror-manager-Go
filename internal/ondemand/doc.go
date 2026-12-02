// Package ondemand is the agent side of the instant mirrors ("میرور
// لحظه‌ای", ARCHITECTURE.md §6). The miss handler itself is the fetcher
// subpackage ("mirrord fetcher"); this package holds what the agent does:
//
//   - nginx configuration (RenderVhost, Apply): one vhost per enabled
//     instant mirror in <nginx.conf_dir>/ondemand-<id>.conf with the
//     semantics of the old ondemand/config_gen.py — ttl 0: try_files $uri
//     @miss (a cached file never reaches Go); ttl > 0: every request goes to
//     the fetcher; /__od-static/<id>/ internal alias of the storage root;
//     \.od-tmp- → 404; ACME challenge location; listen 80 (+443 ssl when a
//     certificate is configured or issued); access_log with the od_hitmiss
//     format (00-od-logformat.conf, http level) in nginx.log_dir;
//     proxy_read_timeout from mirrord.yaml. Every value is validated.
//     A disabled mirror keeps its vhost (cached files served, misses 404).
//     Apply writes the changed files atomically, removes vhosts of deleted
//     mirrors (only files carrying ManagedMarker), runs
//     `nginx -t` and `nginx -s reload`, and rolls every file back on failure;
//   - statistics (Ingester): incremental parsing of the od_hitmiss access
//     logs (hit = empty $upstream_addr) and of the fetcher's events.log with
//     an (inode, offset, partial line) cursor in store.log_cursors, rotation
//     and truncation aware, into hourly UTC buckets of ondemand_stats_hourly
//     — deltas and cursor are written in one transaction;
//   - cache scans (ScanStalest, ScanCache): one mirror per cycle, bounded
//     by entries and time, into ondemand_cache;
//   - purge (PurgeClient): POST /admin/purge on the fetcher's loopback admin
//     listener with the shared bearer secret, so a path purge takes the same
//     single-flight lock as a download of that path.
package ondemand
