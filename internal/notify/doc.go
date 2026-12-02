// Package notify sends operator notifications (ARCHITECTURE.md §4
// "Notifications").
//
// Events are run_failed, mirror_stale, mirror_recovered, volume_low,
// volume_unmounted, volume_recovered, fetcher_down and fetcher_recovered. Every event that is not suppressed is
// stored in the notifications table (the panel's inbox) and then delivered
// to each configured channel:
//
//   - Telegram Bot API sendMessage (net/http, base URL injectable for tests),
//     one delivery per chat id;
//   - e-mail over SMTP with mandatory STARTTLS (net/smtp, dialer and TLS
//     config injectable). A server without STARTTLS is refused: credentials
//     and messages never travel in clear text.
//
// Secrets come from files (telegram.token_file, smtp.password_file) that
// must be regular files with no group/other permission bits (mode ≤ 0600);
// a looser file is refused and that channel stays disabled.
//
// Dedup: an event is suppressed when a notification with the same
// (event, subject) key was stored within dedup_window, unless the new event
// is more severe, or the condition was cleared since (the matching recovery
// event: mirror_recovered after mirror_stale, volume_recovered after
// volume_unmounted/volume_low, fetcher_recovered after fetcher_down;
// Event.ClearedAt for run_failed). Recovery events are always delivered. The per-channel result ("ok" or "error: …") is stored as
// a JSON object in notifications.delivered.
//
// Message texts are Persian, short, and name the mirror or volume.
package notify
