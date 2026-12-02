package notify

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// Event kinds.
const (
	RunFailed       = "run_failed"
	MirrorStale     = "mirror_stale"
	MirrorRecovered = "mirror_recovered"
	VolumeLow       = "volume_low"
	VolumeUnmounted = "volume_unmounted"
	// VolumeRecovered: the volume is mounted with the right filesystem and
	// below its warn level again (clears volume_unmounted and volume_low).
	VolumeRecovered = "volume_recovered"
	FetcherDown     = "fetcher_down"
	// FetcherRecovered: the fetcher answers again (clears fetcher_down).
	FetcherRecovered = "fetcher_recovered"
)

// Severities.
const (
	Info = "info"
	Warn = "warn"
	Crit = "crit"
)

// Kinds lists every event kind.
var Kinds = []string{RunFailed, MirrorStale, MirrorRecovered, VolumeLow, VolumeUnmounted, VolumeRecovered, FetcherDown, FetcherRecovered}

var defaultSeverity = map[string]string{
	RunFailed: Warn, MirrorStale: Warn, MirrorRecovered: Info,
	VolumeLow: Warn, VolumeUnmounted: Crit, VolumeRecovered: Info, FetcherDown: Crit, FetcherRecovered: Info,
}

// recovers maps a recovery event to the events it clears. Recovery events
// are never suppressed, and a problem event notified before the latest
// recovery of the same subject no longer suppresses a new one.
var recovers = map[string][]string{
	MirrorRecovered:  {MirrorStale},
	VolumeRecovered:  {VolumeUnmounted, VolumeLow},
	FetcherRecovered: {FetcherDown},
}

// RecoveryOf returns the recovery event kind that clears kind ("" if none).
func RecoveryOf(kind string) string {
	for rec, cleared := range recovers {
		if slices.Contains(cleared, kind) {
			return rec
		}
	}
	return ""
}

// DefaultTimeout bounds one channel delivery.
const DefaultTimeout = 20 * time.Second

// Event is something worth telling the operators.
type Event struct {
	Kind     string // one of Kinds
	Subject  string // mirror or volume id (dedup key part)
	Name     string // display name used in the text (default Subject)
	Severity string // info|warn|crit; default per kind
	// State refines mirror_stale texts: "broken" or "stale" (default).
	State  string
	Detail string // short technical detail (English is fine)
	// ClearedAt, when set, is the moment the condition was last seen
	// cleared (e.g. the mirror's last successful sync): an earlier
	// notification of the same key does not suppress this one.
	ClearedAt time.Time
}

// Key is the dedup key of an (event, subject) pair.
func Key(kind, subject string) string { return kind + ":" + subject }

// Message is what a channel sends.
type Message struct {
	Title string // one line (e-mail subject)
	Body  string // full text
}

// Channel delivers messages. Name identifies it in notifications.delivered.
type Channel interface {
	Name() string
	Send(ctx context.Context, m Message) error
}

// Options are the injectable parts of a Notifier.
type Options struct {
	Store  *store.Store // required
	Now    func() time.Time
	Logger *slog.Logger

	HTTPClient      *http.Client // Telegram; default 20 s timeout, proxy from environment
	TelegramBaseURL string       // default https://api.telegram.org

	// SMTPDial opens the TCP connection (default net.Dialer).
	SMTPDial func(ctx context.Context, network, addr string) (net.Conn, error)
	// SMTPTLS is cloned for STARTTLS (ServerName is set to the host);
	// default verifies against the system roots.
	SMTPTLS *tls.Config

	Timeout time.Duration // per channel delivery, default 20 s
}

// Notifier stores, dedups and delivers events. It is safe for concurrent use.
type Notifier struct {
	store    *store.Store
	channels []Channel
	window   time.Duration
	now      func() time.Time
	log      *slog.Logger
	timeout  time.Duration
	mu       sync.Mutex // serialises dedup check + insert
}

// New builds a Notifier from the notify section of mirrord.yaml, reading
// the secret files now. The returned Notifier is never nil: channels whose
// secret cannot be used (missing, too open, malformed) are left out and
// reported in the joined error, the others work.
func New(cfg config.Notify, o Options) (*Notifier, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	n := &Notifier{store: o.Store, window: cfg.DedupWindow.Duration, now: o.Now, log: o.Logger, timeout: o.Timeout}
	var errs []error
	if t := cfg.Telegram; t != nil {
		ch, err := newTelegram(*t, o)
		if err != nil {
			errs = append(errs, fmt.Errorf("notify: telegram disabled: %w", err))
		} else {
			n.channels = append(n.channels, ch...)
		}
	}
	if s := cfg.SMTP; s != nil {
		ch, err := newSMTP(*s, o)
		if err != nil {
			errs = append(errs, fmt.Errorf("notify: smtp disabled: %w", err))
		} else {
			n.channels = append(n.channels, ch)
		}
	}
	return n, errors.Join(errs...)
}

// NewWithChannels is New with explicit channels (tests, custom channels).
func NewWithChannels(window time.Duration, o Options, channels ...Channel) *Notifier {
	n, _ := New(config.Notify{DedupWindow: config.Duration{Duration: window}}, o)
	n.channels = channels
	return n
}

// Channels returns the names of the active channels.
func (n *Notifier) Channels() []string {
	out := make([]string, 0, len(n.channels))
	for _, c := range n.channels {
		out = append(out, c.Name())
	}
	return out
}

// Outcome is the result of Notify.
type Outcome struct {
	ID         int64             // notifications.id (0 when suppressed)
	Suppressed bool              // dedup suppressed the event
	Delivered  map[string]string // channel → "ok" | "error: …"
}

var sevRank = map[string]int{Info: 0, Warn: 1, Crit: 2}

// Notify dedups, stores and delivers ev. Delivery errors are recorded in
// the outcome (and notifications.delivered), not returned; the error is for
// invalid events and database failures.
func (n *Notifier) Notify(ctx context.Context, ev Event) (Outcome, error) {
	if !slices.Contains(Kinds, ev.Kind) {
		return Outcome{}, fmt.Errorf("notify: unknown event %q", ev.Kind)
	}
	if ev.Subject == "" {
		return Outcome{}, errors.New("notify: event without subject")
	}
	if ev.Severity == "" {
		ev.Severity = defaultSeverity[ev.Kind]
	}
	if _, ok := sevRank[ev.Severity]; !ok {
		return Outcome{}, fmt.Errorf("notify: unknown severity %q", ev.Severity)
	}
	if ev.Name == "" {
		ev.Name = ev.Subject
	}
	msg := Format(ev)
	key := Key(ev.Kind, ev.Subject)

	n.mu.Lock()
	now := n.now()
	suppress, err := n.suppressed(ctx, ev, key, now)
	if err != nil || suppress {
		n.mu.Unlock()
		if suppress {
			n.log.Debug("notification suppressed by dedup", "key", key)
		}
		return Outcome{Suppressed: suppress}, err
	}
	id, err := n.store.InsertNotification(ctx, store.Notification{
		TS: now.Unix(), Event: ev.Kind, Subject: ev.Subject, Severity: ev.Severity,
		Message: msg.Body, DedupKey: key,
	})
	n.mu.Unlock()
	if err != nil {
		return Outcome{}, fmt.Errorf("notify: %w", err)
	}

	out := Outcome{ID: id, Delivered: map[string]string{}}
	for _, c := range n.channels {
		cctx, cancel := context.WithTimeout(ctx, n.timeout)
		err := c.Send(cctx, msg)
		cancel()
		if err != nil {
			out.Delivered[c.Name()] = "error: " + err.Error()
			n.log.Warn("notification delivery failed", "channel", c.Name(), "key", key, "err", err)
		} else {
			out.Delivered[c.Name()] = "ok"
		}
	}
	b, _ := json.Marshal(out.Delivered)
	if err := n.store.SetDelivered(context.WithoutCancel(ctx), id, string(b)); err != nil {
		return out, fmt.Errorf("notify: %w", err)
	}
	n.log.Info("notification", "event", ev.Kind, "subject", ev.Subject, "severity", ev.Severity, "delivered", string(b))
	return out, nil
}

// suppressed applies the dedup rules (caller holds n.mu).
func (n *Notifier) suppressed(ctx context.Context, ev Event, key string, now time.Time) (bool, error) {
	if _, isRecovery := recovers[ev.Kind]; isRecovery || n.window <= 0 {
		return false, nil
	}
	last, found, err := n.last(ctx, key)
	if err != nil || !found {
		return false, err
	}
	if now.Unix()-last.TS >= int64(n.window/time.Second) {
		return false, nil
	}
	if sevRank[ev.Severity] > sevRank[last.Severity] {
		return false, nil // escalation
	}
	if !ev.ClearedAt.IsZero() && ev.ClearedAt.Unix() >= last.TS {
		return false, nil
	}
	if rec := RecoveryOf(ev.Kind); rec != "" {
		r, ok, err := n.last(ctx, Key(rec, ev.Subject))
		if err != nil {
			return false, err
		}
		if ok && (r.TS > last.TS || (r.TS == last.TS && r.ID > last.ID)) {
			return false, nil
		}
	}
	return true, nil
}

func (n *Notifier) last(ctx context.Context, key string) (store.Notification, bool, error) {
	l, err := n.store.LastNotificationByDedup(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return store.Notification{}, false, nil
	}
	if err != nil {
		return store.Notification{}, false, fmt.Errorf("notify: dedup lookup %s: %w", key, err)
	}
	return l, true, nil
}

// Outstanding reports whether a mirror_stale for mirrorID was notified and
// not yet followed by a mirror_recovered (so a recovery should be sent).
func (n *Notifier) Outstanding(ctx context.Context, mirrorID string) (bool, error) {
	return n.OutstandingKind(ctx, MirrorStale, mirrorID)
}

// OutstandingKind reports whether a kind event for subject was notified and
// not yet followed by the recovery event that clears it.
func (n *Notifier) OutstandingKind(ctx context.Context, kind, subject string) (bool, error) {
	rec := RecoveryOf(kind)
	if rec == "" {
		return false, fmt.Errorf("notify: %q has no recovery event", kind)
	}
	s, ok, err := n.last(ctx, Key(kind, subject))
	if err != nil || !ok {
		return false, err
	}
	r, ok, err := n.last(ctx, Key(rec, subject))
	if err != nil {
		return false, err
	}
	return !ok || s.TS > r.TS || (s.TS == r.TS && s.ID > r.ID), nil
}
