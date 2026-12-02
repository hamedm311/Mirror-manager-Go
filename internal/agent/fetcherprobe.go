package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/notify"
)

// Defaults of the fetcher liveness probe.
const (
	DefaultFetcherProbeInterval = time.Minute
	DefaultFetcherDownAfter     = 3
	fetcherProbeTimeout         = 5 * time.Second
	// FetcherSubject is the notification subject of fetcher_down /
	// fetcher_recovered.
	FetcherSubject = "fetcher"
)

// fetcherState tracks consecutive probe failures.
type fetcherState struct {
	mu        sync.Mutex
	fails     int
	firstFail time.Time
	lastErr   string
	addr      string
}

// ProbeFetcherHTTP sends HEAD / to the fetcher's listener. Any HTTP answer
// (the fetcher replies 404 to a request without X-OD-Mirror) means it is
// alive; a refused or timed-out connection means it is not. Proxies from
// the environment are never used. addr is "unix:/path" or "ip:port".
func ProbeFetcherHTTP(ctx context.Context, addr string) error {
	network, dial, err := config.SplitAddr(addr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, fetcherProbeTimeout)
	defer cancel()
	host := dial
	if network == "unix" {
		host = "fetcher"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "http://"+host+"/", nil)
	if err != nil {
		return err
	}
	c := &http.Client{
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, dial)
			}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// fetcherLoop probes the fetcher every FetcherProbeInterval (first probe
// one interval after start, so a fetcher started together with the agent
// has time to listen).
func (a *Agent) fetcherLoop(ctx context.Context) {
	if a.opts.FetcherProbeInterval < 0 {
		return
	}
	t := time.NewTicker(a.opts.FetcherProbeInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.ProbeFetcher(ctx)
		}
	}
}

// ProbeFetcher probes the fetcher once. Nothing is probed when no instant
// mirror is configured or in shadow mode (the old system still serves the
// instant mirrors). After FetcherDownAfter consecutive failures the
// fetcher is down: fetcher_down is notified on every failed probe (dedup
// keeps it to one message per dedup_window) and /v1/status reports it.
// The first successful probe afterwards logs the recovery and sends
// fetcher_recovered if a fetcher_down is outstanding.
func (a *Agent) ProbeFetcher(ctx context.Context) {
	cfg := a.cfg.Load()
	st := &a.fetcher
	if len(cfg.OnDemand) == 0 || cfg.Global.Shadow {
		st.mu.Lock()
		st.fails, st.lastErr = 0, ""
		st.mu.Unlock()
		return
	}
	addr := cfg.Global.Nginx.FetcherAddr
	err := a.opts.FetcherProbe(ctx, addr)
	if ctx.Err() != nil {
		return // shutting down: the verdict is meaningless
	}
	now := a.now()
	st.mu.Lock()
	wasDown := st.fails >= a.opts.FetcherDownAfter
	since := st.firstFail
	if err == nil {
		st.fails, st.lastErr = 0, ""
		st.mu.Unlock()
		if wasDown {
			a.log.Info("fetcher recovered", "addr", addr, "down_for", now.Sub(since).Round(time.Second).String())
		}
		out, oerr := a.notifier.Load().OutstandingKind(ctx, notify.FetcherDown, FetcherSubject)
		if oerr != nil {
			a.log.Error("fetcher: recovery lookup", "err", oerr)
		} else if out {
			a.sendNotification(ctx, notify.Event{Kind: notify.FetcherRecovered, Subject: FetcherSubject,
				Name: "fetcher", Detail: "answering on " + addr + " again"})
		}
		return
	}
	if st.fails == 0 {
		st.firstFail = now
	}
	st.fails++
	st.lastErr, st.addr = err.Error(), addr
	down := st.fails >= a.opts.FetcherDownAfter
	since, fails := st.firstFail, st.fails
	st.mu.Unlock()
	if !down {
		a.log.Warn("fetcher probe failed", "addr", addr, "consecutive", fails, "err", err)
		return
	}
	if !wasDown {
		a.log.Error("fetcher down", "addr", addr, "consecutive", fails, "err", err)
	}
	a.sendNotification(ctx, notify.Event{Kind: notify.FetcherDown, Subject: FetcherSubject, Name: "fetcher",
		Detail: fmt.Sprintf("no answer on %s since %s (%d probes): %s", addr, since.UTC().Format(time.RFC3339), fails, truncate(err.Error(), 200))})
}

// fetcherProblem is the status warning while the fetcher is down ("" when up).
func (a *Agent) fetcherProblem() string {
	st := &a.fetcher
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.fails < a.opts.FetcherDownAfter {
		return ""
	}
	return fmt.Sprintf("fetcher_down: instant-mirror fetcher not answering on %s since %s: %s",
		st.addr, st.firstFail.UTC().Format(time.RFC3339), st.lastErr)
}
