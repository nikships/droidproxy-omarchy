package usage

import (
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/auth"
	"github.com/nikships/droidproxy-omarchy/internal/meta"
)

// manualTimer stands in for the tracker's retry timer: it holds the pending
// wake-up until the test fires it.
type manualTimer struct {
	mu   sync.Mutex
	next *pendingWake
}

type pendingWake struct {
	wait time.Duration
	fire func()
}

func (m *manualTimer) after(d time.Duration, f func()) func() {
	wake := &pendingWake{wait: d, fire: f}
	m.mu.Lock()
	m.next = wake
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		if m.next == wake {
			m.next = nil
		}
		m.mu.Unlock()
	}
}

func (m *manualTimer) pending() *pendingWake {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.next
}

// pendingWake waits for the tracker to schedule a wake-up.
func (env *testEnv) pendingWake(t *testing.T) *pendingWake {
	t.Helper()
	waitFor(t, func() bool { return env.timer.pending() != nil })
	return env.timer.pending()
}

// wake lets the pending wake-up's wait pass on the clock, then fires it the
// way its timer would.
func (env *testEnv) wake(t *testing.T) {
	t.Helper()
	wake := env.pendingWake(t)
	env.timer.mu.Lock()
	env.timer.next = nil
	env.timer.mu.Unlock()
	env.clock.advance(wake.wait)
	wake.fire()
}

func writeClaudeAccount(t *testing.T, env *testEnv, email string) auth.Account {
	t.Helper()
	path := writeAccountFile(t, env.home, "claude-"+email+".json", map[string]any{
		"type": "claude", "email": email, "access_token": "tok-" + email,
		"expired": time.Now().Add(24 * time.Hour).UTC().Format("2006-01-02T15:04:05Z"),
	})
	return auth.Account{ID: filepath.Base(path), Email: email, Type: auth.Claude, FilePath: path}
}

func writeCodexAccount(t *testing.T, env *testEnv, email string) auth.Account {
	t.Helper()
	path := writeAccountFile(t, env.home, "codex-"+email+".json", map[string]any{
		"type": "codex", "email": email, "access_token": "tok-" + email,
	})
	return auth.Account{ID: filepath.Base(path), Email: email, Type: auth.Codex, FilePath: path}
}

const goodClaudeUsage = `{"five_hour":{"utilization":25.0,"resets_at":"2030-01-01T00:00:00Z"}}`

// hits records the test clock time of each request a fake server answers.
type hits struct {
	mu    sync.Mutex
	clock *testClock
	at    []time.Time
}

func (h *hits) add() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.at = append(h.at, h.clock.now())
	return len(h.at)
}

func (h *hits) times() []time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]time.Time(nil), h.at...)
}

func cardError(accounts []AccountUsage, provider auth.ServiceType) string {
	for _, a := range accounts {
		if a.Provider == string(provider) && !a.Loading {
			return a.Error
		}
	}
	return "missing card"
}

// clearedWithin fires wake-ups until the card is good again, or fails after
// max wake-ups.
func clearedWithin(t *testing.T, env *testEnv, max int) {
	t.Helper()
	for range max {
		env.wake(t)
		if hasGoodClaudeWindows(env.tracker.Accounts()) {
			return
		}
	}
	t.Fatalf("card still %+v after %d wake-ups", env.tracker.Accounts(), max)
}

func TestServerErrorCardClearsAfterItsPollingAllowance(t *testing.T) {
	server := &hits{}
	env := newTestEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if server.add() == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(goodClaudeUsage))
	}, nil)
	server.clock = env.clock
	env.tracker.SetAccounts([]auth.Account{writeClaudeAccount(t, env, "a@b.com")})
	waitFor(t, func() bool { return cardError(env.tracker.Accounts(), auth.Claude) == "Claude usage API returned 503" })

	clearedWithin(t, env, 5)
	at := server.times()
	if len(at) != 2 {
		t.Fatalf("usage endpoint reached %d times, want 2", len(at))
	}
	if gap := at[1].Sub(at[0]); gap < claudeUsageInterval {
		t.Fatalf("retried %v after the 503, want no sooner than the %v polling allowance", gap, claudeUsageInterval)
	}
}

func TestRateLimitedCardClearsAfterItsBackoff(t *testing.T) {
	server := &hits{}
	env := newTestEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if server.add() == 1 {
			w.Header().Set("Retry-After", "1200")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(goodClaudeUsage))
	}, nil)
	server.clock = env.clock
	env.tracker.SetAccounts([]auth.Account{writeClaudeAccount(t, env, "a@b.com")})
	waitFor(t, func() bool { return cardError(env.tracker.Accounts(), auth.Claude) == "Claude usage API returned 429" })

	clearedWithin(t, env, 5)
	at := server.times()
	if len(at) != 2 {
		t.Fatalf("usage endpoint reached %d times, want 2", len(at))
	}
	if gap := at[1].Sub(at[0]); gap < 1199*time.Second {
		t.Fatalf("retried %v after the 429, want no sooner than its 1200s Retry-After", gap)
	}
}

// claudeDown is a Claude usage endpoint that answers 503 forever, so the
// tracker keeps a retry scheduled.
func claudeDown(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

func TestRejectedCredentialCardIsNotRetriedByTime(t *testing.T) {
	var codexCalls, claudeCalls atomic.Int32
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		codexCalls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}, claudeDown(&claudeCalls), nil)
	env.tracker.SetAccounts([]auth.Account{writeCodexAccount(t, env, "c@d.com"), writeClaudeAccount(t, env, "a@b.com")})
	waitFor(t, func() bool { return cardError(env.tracker.Accounts(), auth.Codex) == "Usage API returned 401" })

	for range 3 {
		env.wake(t)
	}
	if got := claudeCalls.Load(); got != 4 {
		t.Fatalf("Claude endpoint reached %d times, want 4 (1 refresh + 3 retries)", got)
	}
	if got := codexCalls.Load(); got != 1 {
		t.Fatalf("Codex endpoint reached %d times after a 401, want 1", got)
	}
	if got := cardError(env.tracker.Accounts(), auth.Codex); got != "Usage API returned 401" {
		t.Fatalf("Codex card = %q, want the 401 kept", got)
	}
}

func TestMetaCardIsNotProbedByTime(t *testing.T) {
	var claudeCalls, probes atomic.Int32
	env := newTestEnv(t, nil, claudeDown(&claudeCalls), nil)
	env.tracker.SetMetaSnapshots(func(string) *meta.UsageSnapshot { return nil })
	env.tracker.SetMetaProbe(func(string) meta.ProbeOutcome {
		probes.Add(1)
		return meta.ProbeOutcome{RateLimited: true, RetryAfter: "60"}
	})
	env.tracker.SetAccounts([]auth.Account{{ID: "m1", Email: "m@x.com", Type: auth.Meta}, writeClaudeAccount(t, env, "a@b.com")})
	waitFor(t, func() bool { return cardError(env.tracker.Accounts(), auth.Meta) != "" && !env.tracker.IsRefreshing() })

	for range 3 {
		env.wake(t)
	}
	if got := claudeCalls.Load(); got != 4 {
		t.Fatalf("Claude endpoint reached %d times, want 4 (1 refresh + 3 retries)", got)
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("Meta probed %d times, want 1", got)
	}
}

func TestNewerRefreshCancelsPendingRetry(t *testing.T) {
	env, account, _ := newOfflineClaudeEnv(t, 100)
	transport := env.tracker.client.Transport.(*offlineTransport)
	attempts := func() int32 { return 100 - transport.failures.Load() }

	env.tracker.SetAccounts([]auth.Account{account})
	stale := env.pendingWake(t)
	env.tracker.Refresh()
	waitFor(t, func() bool { return attempts() == 2 && !env.tracker.IsRefreshing() })

	stale.fire()
	if got := attempts(); got != 2 {
		t.Fatalf("requests = %d, want 2: the wake-up from before the refresh still fetched", got)
	}
}

// The persisted reservation outlives the daemon: a restart's refresh serves
// the cached sample instead of spending the polling allowance again.
func TestStartupRefreshHonorsPersistedReservation(t *testing.T) {
	var calls atomic.Int32
	env := newTestEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(goodClaudeUsage))
	}, nil)
	dataDir := t.TempDir()
	account := writeClaudeAccount(t, env, "a@b.com")
	start := func() *Tracker {
		tracker := NewTracker(dataDir, env.clock.now)
		tracker.after = env.timer.after
		tracker.SetBaseURLs(serverURL(env.codex), serverURL(env.claude), serverURL(env.tokens))
		tracker.SetAccounts([]auth.Account{account})
		waitFor(t, func() bool { return hasGoodClaudeWindows(tracker.Accounts()) })
		return tracker
	}
	start()
	env.clock.advance(time.Minute)
	restarted := start()
	restarted.Refresh()
	waitFor(t, func() bool { return hasGoodClaudeWindows(restarted.Accounts()) })
	if got := calls.Load(); got != 1 {
		t.Fatalf("usage endpoint reached %d times, want 1", got)
	}
}
