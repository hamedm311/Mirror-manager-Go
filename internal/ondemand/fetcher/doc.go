// Package fetcher is the instant-mirror ("میرور لحظه‌ای") miss handler run by
// "mirrord fetcher" as an unprivileged user on unix:/run/mirrord-fetcher/fetch.sock
// (nginx.fetcher_addr; ARCHITECTURE §6).
//
// nginx sends every miss (ttl 0: try_files … @miss) or every request
// (ttl > 0) to the fetcher with the header X-OD-Mirror: <id>. The fetcher
// never serves file bytes itself: once the file is on disk it answers 200 with
// X-Accel-Redirect: /__od-static/<id>/<percent-escaped path> and nginx serves
// it (Range, If-Modified-Since and HEAD handled natively).
//
// Behaviour follows the old Python fetcher (app/mirrormgr/ondemand/fetcher.py,
// paths.py, ops.py) with its known bugs fixed:
//
//   - path validation as the old paths.safe_target (SafeTarget), shared by
//     GET, HEAD and purge;
//   - in-memory single flight per target path (no lock files), re-checked
//     after acquiring; purge takes the same lock;
//   - ttl 0: existing file → accel, miss → download then accel;
//     ttl > 0: fresh → accel, stale → conditional GET with the origin's own
//     Last-Modified / ETag (kept in user.mirrord.* xattrs of the file; the
//     mtime, i.e. the download time, only when none are stored):
//     304 → mtime touched, 200 → atomic replace, network or DNS error or
//     origin 5xx (and local I/O errors) while age < ttl+stale_grace → stale
//     copy served; 4xx, blocked redirects and forbidden addresses are never
//     hidden by a stale copy; an unreachable origin on a miss answers 504;
//   - downloads: TLS verified, a dialer Control hook that refuses private,
//     loopback, link-local, CGNAT, multicast and unspecified addresses
//     (unless allow_private_origin) so DNS rebinding cannot reach internal
//     hosts, redirects only to https on the origin host or redirect_hosts
//     (≤5 hops), max_file_mb (413), max_cache_mb budget (507, also enforced
//     while streaming chunked bodies), byte count verified against
//     Content-Length (a close-delimited HTTP/1.x body cannot be verified and
//     is never stored), parallel ranged download with If-Range and exact
//     Content-Range checks per segment, temp file ".od-tmp-*.part" in the
//     target directory + fsync + rename + directory fsync; temp files left
//     by a crash and older than 1 h are removed at start in the background
//     (cleanup.go, bounded walk that never follows symlinks);
//   - origin 404/403 are negative-cached for 60 s (bounded LRU); no origin
//     error ever leaves a file behind;
//   - HEAD on a miss is forwarded to the origin and nothing is stored.
//
// Every fetch outcome is appended as one JSON line to
// <state_dir>/ondemand/events.log (size-rotated) for the agent to ingest.
// Event kinds:
//
//	fetch_ok      a miss was downloaded and stored
//	revalidated   a stale copy was replaced by new content (origin 200)
//	not_modified  a stale copy was confirmed by the origin (304, mtime touched)
//	stale_served  the origin failed and the stale copy was served
//	fetch_fail    the fetch failed (status = what the client got)
//	parallel_fail a parallel ranged download failed (status 502)
//	neg_cache     answered from the negative cache without contacting the origin
//
// The budget counter is rescanned every RescanInterval (files removed by
// hand free their bytes); Options.RootCheck refuses (503) requests while the
// root's volume is not mounted; unwritable directories under a root (trees of
// the old root-run fetcher) are logged at reload.
//
// The admin handler (POST /admin/purge and POST /admin/reload, bearer
// secret re-read when the file changes) runs on a separate 127.0.0.1
// listener so it is never reachable through the nginx proxy. Purge-all skips
// files being downloaded instead of waiting for them.
package fetcher
