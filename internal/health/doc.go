// Package health judges the freshness of a synced mirror (ARCHITECTURE.md §4
// "Health").
//
// A check has three steps:
//
//  1. Volume: the mirror's volume preflight (mountpoint, filesystem identity,
//     destination below the mount). A failure makes the mirror "broken"; low
//     free space alone does not (the content is still served, and the volume
//     monitor reports it separately).
//  2. Local sentinel: the newest metadata file of the repository, found by a
//     bounded walk (per-kind depth limit, wall-clock budget, entry cap, huge
//     package directories pruned, symlinked directories never followed):
//     apt dists/<suite>/InRelease|Release, yum repodata/repomd.xml, pacman
//     *.db, bsd TIMESTAMP/CHECKSUM.SHA256*, gentoo timestamp.chk|.x|.mirmon,
//     iso SHA256SUMS/CHECKSUM*, generic the old system's fallback set
//     (Release, repomd.xml, SHA256SUMS, ls-lR.gz, MANIFEST, *.db, ...). A configured
//     health.sentinel always wins over the kind's search.
//  3. Upstream: the same relative path on the mirror's first upstream, listed
//     with `rsync --list-only` run with TZ=UTC; the printed date and time are
//     parsed as UTC. Symlinks are followed on both sides.
//
// Evaluate turns the observation into a state: healthy (local sentinel is at
// least as new as upstream's), lagging (upstream newer, but recently and the
// last successful sync is younger than max_age), stale (behind upstream for
// longer than max_age, last success older than max_age, or ≥3 consecutive
// sync failures), broken (volume failure) or unknown (no evidence either
// way). A mirror is never reported fresh merely because its last sync
// "changed nothing": freshness is judged against upstream only.
package health
