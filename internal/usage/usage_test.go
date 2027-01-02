package usage

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/auth"
	"github.com/nikships/droidproxy-omarchy/internal/grok"
	"github.com/nikships/droidproxy-omarchy/internal/meta"
)

func TestParseClaudeWindowsTreatsUtilizationAsPercentForSonnetBucket(t *testing.T) {
	payload := `{
	  "five_hour": {"utilization": 7.0, "resets_at": "2026-06-05T13:00:00.885429+00:00"},
	  "seven_day": {"utilization": 11.0, "resets_at": "2026-06-10T15:59:59.885452+00:00"},
	  "seven_day_sonnet": {"utilization": 1.0, "resets_at": "2026-06-10T16:00:00.885459+00:00"}
	}`

	windows := ParseClaudeWindows([]byte(payload))

	used := func(title string) *float64 {
		for _, w := range windows {
			if w.Title == title {
				return w.UsedPercent
			}
		}
		return nil
	}
	if got := used("5-hour"); got == nil || *got != 7 {
		t.Fatalf("5-hour used = %v", got)
	}
	if got := used("Weekly"); got == nil || *got != 11 {
		t.Fatalf("Weekly used = %v", got)
	}

	var sonnet *Window
	for i := range windows {
		if windows[i].Title == "Weekly (Sonnet)" {
			sonnet = &windows[i]
		}
	}
	if sonnet == nil {
		t.Fatal("missing Weekly (Sonnet)")
	}
	if sonnet.UsedPercent == nil || *sonnet.UsedPercent != 1 {
		t.Fatalf("sonnet used = %v", sonnet.UsedPercent)
	}
	if sonnet.RemainingPercent == nil || *sonnet.RemainingPercent != 99 {
		t.Fatalf("sonnet remaining = %v", sonnet.RemainingPercent)
	}
}

func TestParseClaudeWindowsHandlesEdgeCases(t *testing.T) {
	payload := `{
	  "five_hour": {"utilization": 0.0, "resets_at": "2026-06-05T13:00:00.885429+00:00"},
	  "seven_day": {"utilization": 100.0, "resets_at": "2026-06-10T15:59:59.885452+00:00"},
	  "seven_day_sonnet": {"utilization": -5.0, "resets_at": "2026-06-10T16:00:00.885459+00:00"},
	  "seven_day_opus": {"utilization": 120.0, "resets_at": "2026-06-10T16:00:00.885459+00:00"}
	}`

	windows := ParseClaudeWindows([]byte(payload))

	find := func(title string) *Window {
		for i := range windows {
			if windows[i].Title == title {
				return &windows[i]
			}
		}
		return nil
	}

	fiveHour := find("5-hour")
	if fiveHour == nil || fiveHour.UsedPercent == nil || *fiveHour.UsedPercent != 0 {
		t.Fatalf("5-hour = %+v", fiveHour)
	}
	if *fiveHour.RemainingPercent != 100 || !fiveHour.HasRemaining {
		t.Fatalf("5-hour remaining = %+v", fiveHour)
	}

	weekly := find("Weekly")
	if weekly == nil || weekly.UsedPercent == nil || *weekly.UsedPercent != 100 {
		t.Fatalf("Weekly = %+v", weekly)
	}
	if *weekly.RemainingPercent != 0 || weekly.HasRemaining {
		t.Fatalf("Weekly remaining = %+v", weekly)
	}

	// Clamping edge cases.
	sonnet := find("Weekly (Sonnet)")
	if sonnet == nil || *sonnet.UsedPercent != 0 || *sonnet.RemainingPercent != 100 {
		t.Fatalf("Sonnet = %+v", sonnet)
	}
	opus := find("Weekly (Opus)")
	if opus == nil || *opus.UsedPercent != 100 || *opus.RemainingPercent != 0 {
		t.Fatalf("Opus = %+v", opus)
	}

	// Reset text uses the relative + absolute formatting.
	if fiveHour.ResetText == "" || !strings.Contains(fiveHour.ResetText, " (") {
		t.Fatalf("5-hour resetText = %q", fiveHour.ResetText)
	}
}

func TestParseAntigravityQuotaSummaryWindowsReadsPoolsShortestFirst(t *testing.T) {
	payload := `{"groups":[
	  {"displayName":"Gemini Models","buckets":[
	    {"displayName":"Weekly Limit Remaining","remainingFraction":0.92,"resetTime":"2026-11-14T18:37:17Z"},
	    {"displayName":"Five Hour Limit Remaining","remainingFraction":0.975,"resetTime":"2026-11-09T17:37:15Z"}
	  ]},
	  {"displayName":"Claude and GPT models","buckets":[
	    {"displayName":"Weekly Limit Remaining","remainingFraction":1,"resetTime":"2026-11-16T12:53:47Z"},
	    {"displayName":"Five Hour Limit Remaining","remainingFraction":0.8,"resetTime":"2026-11-09T17:53:47Z"}
	  ]}
	]}`

	windows := ParseAntigravityQuotaSummaryWindows([]byte(payload))

	var titles []string
	for _, w := range windows {
		titles = append(titles, w.Title)
	}
	want := []string{"Gemini 5-hour", "Gemini Weekly", "Claude/GPT 5-hour", "Claude/GPT Weekly"}
	if strings.Join(titles, ",") != strings.Join(want, ",") {
		t.Fatalf("titles = %v, want %v", titles, want)
	}
	first := windows[0]
	near := func(got *float64, want float64) bool {
		if got == nil {
			return false
		}
		diff := *got - want
		return diff > -1e-9 && diff < 1e-9
	}
	if !near(first.UsedPercent, 2.5) {
		t.Fatalf("first used = %v", first.UsedPercent)
	}
	if !near(first.RemainingPercent, 97.5) {
		t.Fatalf("first remaining = %v", first.RemainingPercent)
	}
	if first.ResetDate == nil {
		t.Fatal("first resetDate = nil")
	}
	if first.LengthSeconds != 5*3600 {
		t.Fatalf("first lengthSeconds = %d", first.LengthSeconds)
	}
	if last := windows[len(windows)-1]; last.RemainingPercent == nil || *last.RemainingPercent != 100 {
		t.Fatalf("last remaining = %v", last.RemainingPercent)
	}
}

func TestParseAntigravityQuotaSummaryWindowsHandlesMalformedJSON(t *testing.T) {
	if windows := ParseAntigravityQuotaSummaryWindows([]byte("{ invalid json")); len(windows) != 0 {
		t.Fatalf("windows = %v", windows)
	}
}

func TestParseClaudeWindowsHandlesMalformedJSON(t *testing.T) {
	if windows := ParseClaudeWindows([]byte("{ invalid json")); len(windows) != 0 {
		t.Fatalf("windows = %v", windows)
	}
}

func TestParseCodexWindowsFromRateLimitShape(t *testing.T) {
	payload := `{"rate_limit": {
	  "primary_window": {"used_percent": 27.5, "reset_after_seconds": 3600},
	  "secondary_window": {"used_percent": 10.0, "resets_at": "2030-01-01T00:00:00Z"}
	}}`

	var body any
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		t.Fatal(err)
	}
	windows := parseCodexWindows(body)

	if len(windows) != 2 {
		t.Fatalf("windows = %v", windows)
	}
	if windows[0].Title != "5-hour" || windows[0].UsedPercent == nil || *windows[0].UsedPercent != 27.5 {
		t.Fatalf("primary = %+v", windows[0])
	}
	if windows[1].Title != "Weekly" || windows[1].ResetDate == nil || windows[1].ResetText == "" {
		t.Fatalf("secondary = %+v", windows[1])
	}
}

func TestParseCodexWindowsLabelsWeeklyLengthPrimaryWindow(t *testing.T) {
	// Prolite (GPT Pro 100) has no 5-hour limit: its only window sits in the
	// primary slot with a weekly length.
	payload := `{"plan_type":"prolite","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":38,"limit_window_seconds":604800,"reset_after_seconds":305334,"reset_at":1794382780},"secondary_window":null}}`

	var body any
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		t.Fatal(err)
	}
	windows := parseCodexWindows(body)
	if len(windows) != 1 || windows[0].Title != "Weekly" {
		t.Fatalf("windows = %+v, want a single Weekly window", windows)
	}
}

func TestParseGenericWindowsPatternMatchesAndSorts(t *testing.T) {
	payload := `{"a": {"label": "weekly usage", "percentage": 0.2}, "b": {"label": "full plan", "paid_percent": 5}}`
	var body any
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		t.Fatal(err)
	}
	windows := parseGenericWindows(body)

	if len(windows) != 2 {
		t.Fatalf("windows = %v", windows)
	}
	if windows[0].Title != "Weekly" || windows[1].Title != "Full" {
		t.Fatalf("order = %s, %s", windows[0].Title, windows[1].Title)
	}
	if windows[0].UsedPercent == nil || *windows[0].UsedPercent != 20 {
		t.Fatalf("weekly percent = %v", windows[0].UsedPercent)
	}
}

func TestResetTextForMatchesSwiftFormat(t *testing.T) {
	date := time.Date(2026, 6, 5, 13, 0, 0, 0, time.UTC)
	now := time.Date(2026, 6, 5, 11, 0, 0, 0, time.UTC)
	got := relativeTimeString(date, now)
	if want := "in 2 hours"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	past := relativeTimeString(now.Add(-2*time.Hour), now)
	if want := "2 hours ago"; past != want {
		t.Fatalf("got %q, want %q", past, want)
	}
	full := ResetTextFor(date)
	if !strings.HasPrefix(full, relativeTimeString(date, time.Now())+" (") ||
		!strings.HasSuffix(full, "Jun 5, 2026 at 1:00 PM)") {
		t.Fatalf("full = %q", full)
	}
}

// Harness for network tests.

type testEnv struct {
	codex   *httptest.Server
	claude  *httptest.Server
	tokens  *httptest.Server
	tracker *Tracker
	home    string
	clock   *testClock
	timer   *manualTimer
}

func writeAccountFile(t *testing.T, dir, name string, content map[string]any) string {
	t.Helper()
	path := filepath.Join(dir, name)
	data, err := json.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newTestEnv(t *testing.T, codexHandler, claudeHandler, tokenHandler http.HandlerFunc) *testEnv {
	t.Helper()
	env := &testEnv{home: t.TempDir(), clock: &testClock{date: time.Now()}, timer: &manualTimer{}}
	t.Setenv("HOME", env.home)

	if codexHandler != nil {
		env.codex = httptest.NewServer(codexHandler)
		t.Cleanup(env.codex.Close)
	}
	if claudeHandler != nil {
		env.claude = httptest.NewServer(claudeHandler)
		t.Cleanup(env.claude.Close)
	}
	if tokenHandler != nil {
		env.tokens = httptest.NewServer(tokenHandler)
		t.Cleanup(env.tokens.Close)
	}

	env.tracker = NewTracker(t.TempDir(), env.clock.now)
	env.tracker.after = env.timer.after
	env.tracker.SetMetaProbe(func(string) meta.ProbeOutcome { return meta.ProbeOutcome{} })
	env.tracker.SetBaseURLs(
		serverURL(env.codex),
		serverURL(env.claude),
		serverURL(env.tokens),
	)
	return env
}

func serverURL(s *httptest.Server) string {
	if s == nil {
		// Point at a closed port: requests fail fast without network access.
		return "http://127.0.0.1:1/"
	}
	return s.URL
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met within 2s")
}

func TestRefreshFetchesCodexUsageAndSortsResults(t *testing.T) {
	requestHeaders := make(chan *http.Request, 1)
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/rate-limit-reset-credits") {
			_, _ = w.Write([]byte(`{"credits":[]}`))
			return
		}
		requestHeaders <- r
		if r.Header.Get("Authorization") != "Bearer codex-token" ||
			r.Header.Get("User-Agent") != "codex-cli" ||
			r.Header.Get("ChatGPT-Account-Id") != "acc-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":10},"secondary_window":{"used_percent":30}}}`))
	}, nil, nil)

	codexPath := writeAccountFile(t, env.home, "codex-a@b.com.json", map[string]any{
		"type": "codex", "email": "a@b.com", "access_token": "codex-token", "account_id": "acc-1",
	})

	changes := atomic.Int32{}
	env.tracker.SetOnChange(func() { changes.Add(1) })

	codex := auth.Account{ID: filepath.Base(codexPath), Email: "a@b.com", Type: auth.Codex, FilePath: codexPath}
	env.tracker.SetAccounts([]auth.Account{codex})

	if !env.tracker.IsRefreshing() {
		t.Fatal("expected refreshing state")
	}
	if accounts := env.tracker.Accounts(); len(accounts) != 1 || !accounts[0].Loading {
		t.Fatalf("placeholders = %+v", accounts)
	}

	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })
	accounts := env.tracker.Accounts()
	if len(accounts) != 1 || accounts[0].Loading || accounts[0].Error != "" {
		t.Fatalf("accounts = %+v", accounts)
	}
	if accounts[0].Provider != "codex" || accounts[0].ProviderName != "Codex" || accounts[0].Email != "a@b.com" {
		t.Fatalf("account = %+v", accounts[0])
	}
	if len(accounts[0].Windows) != 2 || accounts[0].Windows[0].Title != "5-hour" {
		t.Fatalf("windows = %+v", accounts[0].Windows)
	}
	if changes.Load() < 2 {
		t.Fatalf("onChange called %d times, want >= 2", changes.Load())
	}
	select {
	case r := <-requestHeaders:
		_ = r
	default:
		t.Fatal("codex endpoint was not called")
	}
}

func TestSetAccountsRefreshesOnlyWhenUsageAccountsChange(t *testing.T) {
	var calls atomic.Int32
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/rate-limit-reset-credits") {
			_, _ = w.Write([]byte(`{"credits":[]}`))
			return
		}
		calls.Add(1)
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":10}}}`))
	}, nil, nil)
	path := writeAccountFile(t, env.home, "codex-a@b.com.json", map[string]any{
		"type": "codex", "email": "a@b.com", "access_token": "tok", "refresh_token": "rt",
	})
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	account := auth.Account{ID: filepath.Base(path), Email: "a@b.com", Type: auth.Codex, FilePath: path, CanRefresh: true, CredentialModTime: past}
	kimi := auth.Account{ID: "kimi.json", Email: "k@x.com", Type: auth.Kimi}
	var changes atomic.Int32
	env.tracker.SetOnChange(func() { changes.Add(1) })
	settle := func() { waitFor(t, func() bool { return !env.tracker.IsRefreshing() }) }

	stale := account
	stale.Expired = &past
	env.tracker.SetAccounts([]auth.Account{stale})
	settle()
	if calls.Load() != 0 {
		t.Fatalf("usage API calls with an expired access token = %d, want 0", calls.Load())
	}

	before := changes.Load()
	env.tracker.SetAccounts([]auth.Account{stale, kimi})
	if changes.Load() != before || env.tracker.IsRefreshing() {
		t.Fatal("an account without usage refreshed the usage cards")
	}

	// CLIProxyAPI renewed the token: same file write time, unexpired token.
	renewed := account
	renewed.Expired = &future
	env.tracker.SetAccounts([]auth.Account{renewed, kimi})
	settle()
	if got := env.tracker.Accounts(); calls.Load() != 1 || len(got) != 1 || got[0].Error != "" {
		t.Fatalf("after renewal: calls = %d, accounts = %+v", calls.Load(), got)
	}

	disabled := renewed
	disabled.Disabled = true
	dead := auth.Account{ID: "codex-dead.json", Type: auth.Codex, Expired: &past}
	env.tracker.SetAccounts([]auth.Account{disabled, dead})
	if env.tracker.IsRefreshing() || len(env.tracker.Accounts()) != 0 {
		t.Fatalf("disabled and unrefreshable accounts must clear the cards: %+v", env.tracker.Accounts())
	}
}

func TestRefreshSkipsCodexRequestWhileAccessTokenIsExpired(t *testing.T) {
	var calls atomic.Int32
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}, nil, nil)
	path := writeAccountFile(t, env.home, "codex-a@b.com.json", map[string]any{
		"type": "codex", "email": "a@b.com", "access_token": "stale", "refresh_token": "rt",
	})
	expiredAt := time.Now().Add(-time.Hour)
	account := auth.Account{ID: filepath.Base(path), Email: "a@b.com", Type: auth.Codex, FilePath: path, Expired: &expiredAt, CanRefresh: true}

	env.tracker.SetAccounts([]auth.Account{account})
	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })

	accounts := env.tracker.Accounts()
	if len(accounts) != 1 || accounts[0].Error != "Access token expired; it renews on this account's next request" {
		t.Fatalf("accounts = %+v", accounts)
	}
	if calls.Load() != 0 {
		t.Fatalf("codex endpoint called %d times", calls.Load())
	}
}

func TestRefreshReportsMissingAccessToken(t *testing.T) {
	env := newTestEnv(t, nil, nil, nil)
	path := writeAccountFile(t, env.home, "codex-a@b.com.json", map[string]any{"type": "codex", "email": "a@b.com"})

	env.tracker.SetAccounts([]auth.Account{{ID: filepath.Base(path), Email: "a@b.com", Type: auth.Codex, FilePath: path}})
	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })

	accounts := env.tracker.Accounts()
	if len(accounts) != 1 || accounts[0].Error != "Missing access token" {
		t.Fatalf("accounts = %+v", accounts)
	}
}

func TestRefreshClaudeWithExpiredTokenRefreshesAndRetriesOn401(t *testing.T) {
	const originalRefresh = "rt+abc/123"
	var usageCalls atomic.Int32
	var tokenCalls atomic.Int32
	env := newTestEnv(t, nil,
		func(w http.ResponseWriter, r *http.Request) {
			usageCalls.Add(1)
			if r.Header.Get("anthropic-beta") != "oauth-2025-04-20" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if usageCalls.Load() == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"five_hour":{"utilization":25.0,"resets_at":"2030-01-01T00:00:00Z"}}`))
		},
		func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost ||
				r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			call := tokenCalls.Add(1)
			body := readAll(r)
			want := "client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e&grant_type=refresh_token&refresh_token=" + url.QueryEscape(originalRefresh)
			if call == 1 && body != want {
				t.Errorf("first token request body = %q, want %q", body, want)
			}
			_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`))
		})

	claudePath := writeAccountFile(t, env.home, "claude-a@b.com.json", map[string]any{
		"type": "claude", "email": "a@b.com",
		"access_token": "old-access", "refresh_token": originalRefresh,
		"expired": time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05Z"),
	})

	env.tracker.SetAccounts([]auth.Account{{
		ID: filepath.Base(claudePath), Email: "a@b.com", Type: auth.Claude, FilePath: claudePath,
	}})
	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })

	accounts := env.tracker.Accounts()
	if len(accounts) != 1 || accounts[0].Error != "" {
		t.Fatalf("accounts = %+v", accounts)
	}
	if len(accounts[0].Windows) != 1 || accounts[0].Windows[0].Title != "5-hour" {
		t.Fatalf("windows = %+v", accounts[0].Windows)
	}

	// The auth file must be rewritten with the new tokens, pretty-printed.
	data, err := os.ReadFile(claudePath)
	if err != nil {
		t.Fatal(err)
	}
	var refreshed map[string]any
	if err := json.Unmarshal(data, &refreshed); err != nil {
		t.Fatal(err)
	}
	if refreshed["access_token"] != "new-access" || refreshed["refresh_token"] != "new-refresh" {
		t.Fatalf("refreshed = %v", refreshed)
	}
	if refreshed["expired"] == "" || refreshed["last_refresh"] == "" {
		t.Fatalf("refreshed = %v", refreshed)
	}
	if !strings.HasPrefix(string(data), "{\n  \"") {
		t.Fatal("auth file not pretty-printed")
	}
	info, err := os.Stat(claudePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("permissions = %o", info.Mode().Perm())
	}
}

func TestRefreshClaudeReportsUsageAPIStatus(t *testing.T) {
	env := newTestEnv(t, nil,
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}, nil)

	path := writeAccountFile(t, env.home, "claude-a@b.com.json", map[string]any{
		"type": "claude", "email": "a@b.com", "access_token": "tok",
		"expired": time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05Z"),
	})

	env.tracker.SetAccounts([]auth.Account{{
		ID: filepath.Base(path), Email: "a@b.com", Type: auth.Claude, FilePath: path,
	}})
	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })

	accounts := env.tracker.Accounts()
	if len(accounts) != 1 || accounts[0].Error != "Claude usage API returned 500" {
		t.Fatalf("accounts = %+v", accounts)
	}
}

func readAll(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return ""
	}
	return string(data)
}

func TestParseGrokWindowsFromCreditPercent(t *testing.T) {
	payload := `{"config":{"creditUsagePercent":62.5,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","end":"2030-01-08T00:00:00Z"}}}`
	windows := ParseGrokWindows([]byte(payload))
	if len(windows) != 1 {
		t.Fatalf("windows = %+v", windows)
	}
	w := windows[0]
	if w.Title != "Weekly" {
		t.Fatalf("title = %q", w.Title)
	}
	if w.UsedPercent == nil || *w.UsedPercent != 62.5 {
		t.Fatalf("used = %v", w.UsedPercent)
	}
	if w.RemainingPercent == nil || *w.RemainingPercent != 37.5 || !w.HasRemaining {
		t.Fatalf("remaining = %+v", w)
	}
	if w.ResetText == "" {
		t.Fatal("empty reset text")
	}
}

func TestParseGrokWindowsFromOnDemandCap(t *testing.T) {
	payload := `{"config":{"onDemandCap":{"val":200},"onDemandUsed":{"val":50},"currentPeriod":{"type":"USAGE_PERIOD_TYPE_MONTHLY","end":"2030-02-01T00:00:00Z"}}}`
	windows := ParseGrokWindows([]byte(payload))
	if len(windows) != 1 || windows[0].Title != "Monthly" {
		t.Fatalf("windows = %+v", windows)
	}
	if windows[0].UsedPercent == nil || *windows[0].UsedPercent != 25 {
		t.Fatalf("used = %v", windows[0].UsedPercent)
	}
}

func TestParseGrokWindowsRejectsMissingConfig(t *testing.T) {
	for _, payload := range []string{`{}`, `{"config":{}}`, `{invalid`, `{"config":{"onDemandCap":{"val":0},"onDemandUsed":{"val":1}}}`} {
		if windows := ParseGrokWindows([]byte(payload)); len(windows) != 0 {
			t.Fatalf("payload %q gave %v", payload, windows)
		}
	}
}

func TestMetaWindowTitle(t *testing.T) {
	if got := MetaWindowTitle(300); got != "5-hour" {
		t.Fatalf("300 -> %q", got)
	}
	if got := MetaWindowTitle(90); got != "90-min" {
		t.Fatalf("90 -> %q", got)
	}
	if got := MetaWindowTitle(0); got != "Window" {
		t.Fatalf("0 -> %q", got)
	}
}

func TestRefreshMetaReadsLocalStore(t *testing.T) {
	env := newTestEnv(t, nil, nil, nil)
	observed := time.Now().Add(-time.Hour).Round(time.Second)
	resets := time.Now().Add(2 * time.Hour).Round(time.Second)
	weekly := time.Now().Add(24 * time.Hour).Round(time.Second)
	env.tracker.SetMetaSnapshots(func(accountID string) *meta.UsageSnapshot {
		if accountID != "meta-1" {
			return nil
		}
		return &meta.UsageSnapshot{
			WindowUsedPercent: 40, WindowResetsAt: resets, WindowDurationMins: 300,
			WeeklyUsedPercent: 12, WeeklyResetsAt: weekly, ObservedAt: observed,
		}
	})
	var probed sync.Map
	env.tracker.SetMetaProbe(func(accountID string) meta.ProbeOutcome { probed.Store(accountID, true); return meta.ProbeOutcome{} })
	env.tracker.SetAccounts([]auth.Account{
		{ID: "meta-1", Email: "m@x.com", Type: auth.Meta},
		{ID: "meta-2", Email: "n@x.com", Type: auth.Meta},
	})
	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })
	for _, id := range []string{"meta-1", "meta-2"} {
		if _, ok := probed.Load(id); !ok {
			t.Errorf("%s was read without a stale-snapshot probe", id)
		}
	}

	accounts := env.tracker.Accounts()
	if len(accounts) != 2 {
		t.Fatalf("accounts = %+v", accounts)
	}
	if accounts[0].Error != "" || len(accounts[0].Windows) != 2 {
		t.Fatalf("meta-1 = %+v", accounts[0])
	}
	if accounts[0].Windows[0].Title != "5-hour" || accounts[0].Windows[1].Title != "Weekly" {
		t.Fatalf("windows = %+v", accounts[0].Windows)
	}
	if !strings.Contains(accounts[0].Windows[0].ResetText, "as of") {
		t.Fatalf("reset = %q", accounts[0].Windows[0].ResetText)
	}
	if accounts[1].Error == "" {
		t.Fatalf("meta-2 should report no observations: %+v", accounts[1])
	}
}

func TestRefreshGrokUsesBearerAndParsesWindow(t *testing.T) {
	var gotAuth, gotTokenAuth, gotClientVersion, gotClientID string
	grokServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotTokenAuth = r.Header.Get("X-XAI-Token-Auth")
		gotClientVersion = r.Header.Get("x-grok-client-version")
		gotClientID = r.Header.Get("x-grok-client-identifier")
		_, _ = w.Write([]byte(`{"config":{"creditUsagePercent":20,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","end":"2030-01-08T00:00:00Z"}}}`))
	}))
	t.Cleanup(grokServer.Close)

	env := newTestEnv(t, nil, nil, nil)
	env.tracker.SetBaseURLsWithGrok(serverURL(env.codex), serverURL(env.claude), serverURL(env.tokens), grokServer.URL)
	env.tracker.SetGrokToken(func() (string, *grok.AuthError) { return "grok-bearer", nil })
	// activeGrokAccounts only keeps the file LoadActiveCredentials serves;
	// HOME already points at env.home, so drop a matching credential file
	// into the auth dir scan location.
	authDir := filepath.Join(env.home, ".cli-proxy-api")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	grokPath := writeAccountFile(t, authDir, "grok-cli.json", map[string]any{
		"type": "grok-cli", "access": "a", "refresh": "r", "expires": float64(time.Now().Add(time.Hour).UnixMilli()),
	})

	env.tracker.SetAccounts([]auth.Account{
		{ID: "grok-cli.json", Email: "g@x.com", Type: auth.Grok, FilePath: grokPath},
	})
	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })

	accounts := env.tracker.Accounts()
	if len(accounts) != 1 || accounts[0].Error != "" {
		t.Fatalf("accounts = %+v", accounts)
	}
	if len(accounts[0].Windows) != 1 || accounts[0].Windows[0].Title != "Weekly" {
		t.Fatalf("windows = %+v", accounts[0].Windows)
	}
	if gotAuth != "Bearer grok-bearer" || gotTokenAuth != "xai-grok-cli" {
		t.Fatalf("auth headers = %q %q", gotAuth, gotTokenAuth)
	}
	if gotClientVersion != grok.BuildProxyClientVersion || gotClientID != "grok-shell" {
		t.Fatalf("client headers = %q %q", gotClientVersion, gotClientID)
	}
}

func TestUpdateMetaAccountsOnlyTouchesMeta(t *testing.T) {
	env := newTestEnv(t, nil, nil, nil)
	env.tracker.SetMetaSnapshots(func(accountID string) *meta.UsageSnapshot { return nil })
	env.tracker.SetAccounts([]auth.Account{{ID: "m1", Email: "m@x.com", Type: auth.Meta}})
	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })

	observed := time.Now().Add(-time.Minute).Round(time.Second)
	env.tracker.SetMetaSnapshots(func(accountID string) *meta.UsageSnapshot {
		return &meta.UsageSnapshot{
			WindowUsedPercent: 1, WindowResetsAt: time.Now().Add(time.Hour), WindowDurationMins: 300,
			WeeklyUsedPercent: 2, WeeklyResetsAt: time.Now().Add(24 * time.Hour), ObservedAt: observed,
		}
	})
	env.tracker.SetMetaProbe(func(string) meta.ProbeOutcome {
		t.Error("a live Meta update must read the store without probing")
		return meta.ProbeOutcome{}
	})
	env.tracker.UpdateMetaAccounts()
	accounts := env.tracker.Accounts()
	if len(accounts) != 1 || accounts[0].Error != "" || len(accounts[0].Windows) != 2 {
		t.Fatalf("accounts = %+v", accounts)
	}
}

func TestUpdateMetaAccountsReconcilesCachedSample(t *testing.T) {
	snapshot := &meta.UsageSnapshot{
		WindowUsedPercent: 10, WindowResetsAt: time.Now().Add(time.Hour), WindowDurationMins: 300,
		WeeklyUsedPercent: 20, WeeklyResetsAt: time.Now().Add(24 * time.Hour), ObservedAt: time.Now(),
	}
	var mu sync.Mutex
	var probes atomic.Int32
	env := newTestEnv(t, nil, nil, nil)
	tracker := env.tracker
	tracker.SetMetaSnapshots(func(string) *meta.UsageSnapshot {
		mu.Lock()
		defer mu.Unlock()
		return snapshot
	})
	tracker.SetMetaProbe(func(string) meta.ProbeOutcome { probes.Add(1); return meta.ProbeOutcome{Recorded: true} })
	settle := func() { waitFor(t, func() bool { return !tracker.IsRefreshing() }) }

	tracker.SetAccounts([]auth.Account{{ID: "m1", Email: "m@x.com", Type: auth.Meta}})
	settle()
	if first := tracker.Accounts(); len(first) != 1 || first[0].Error != "" || probes.Load() != 1 {
		t.Fatalf("first refresh = %+v, probes = %d", first, probes.Load())
	}

	// Live traffic observes a much newer sample inside the cache interval.
	mu.Lock()
	snapshot = &meta.UsageSnapshot{
		WindowUsedPercent: 90, WindowResetsAt: time.Now().Add(time.Hour), WindowDurationMins: 300,
		WeeklyUsedPercent: 80, WeeklyResetsAt: time.Now().Add(24 * time.Hour), ObservedAt: time.Now(),
	}
	mu.Unlock()
	tracker.UpdateMetaAccounts()

	tracker.Refresh()
	settle()
	second := tracker.Accounts()
	if len(second) != 1 || len(second[0].Windows) == 0 || second[0].Windows[0].UsedPercent == nil || *second[0].Windows[0].UsedPercent != 90 {
		t.Fatalf("second refresh = %+v, want the live 90%% sample, not the cached 10%%", second)
	}
	if probes.Load() != 1 {
		t.Fatalf("probes = %d, want the probe budget untouched by reconciliation", probes.Load())
	}
}

func TestHasShortWindowFollowsTheAccountPayload(t *testing.T) {
	claude := func(payload string) AccountUsage {
		return AccountUsage{Windows: ParseClaudeWindows([]byte(payload))}
	}
	codex := func(payload string) AccountUsage {
		var body any
		if err := json.Unmarshal([]byte(payload), &body); err != nil {
			t.Fatal(err)
		}
		return AccountUsage{Windows: parseCodexWindows(body)}
	}

	// Weekly-only Claude plan (Max/Ultra class): the five_hour bucket is null.
	weeklyOnly := claude(`{"five_hour": null, "seven_day": {"utilization": 100.0, "resets_at": "2026-11-08T05:59:59Z"}}`)
	if has, known := weeklyOnly.HasShortWindow(); has || !known {
		t.Fatalf("weekly-only Claude: HasShortWindow = (%v, %v), want (false, true)", has, known)
	}
	// Idle 5-hour plan: bucket present, no window started yet.
	idle := claude(`{"five_hour": {"utilization": 0.0, "resets_at": null}, "seven_day": {"utilization": 3.0, "resets_at": "2026-11-08T05:59:59Z"}}`)
	if has, known := idle.HasShortWindow(); !has || !known {
		t.Fatalf("idle Claude: HasShortWindow = (%v, %v), want (true, true)", has, known)
	}
	// GPT Pro (prolite): only a weekly-length window.
	pro := codex(`{"plan_type":"prolite","rate_limit":{"primary_window":{"used_percent":38,"limit_window_seconds":604800},"secondary_window":null}}`)
	if has, known := pro.HasShortWindow(); has || !known {
		t.Fatalf("prolite Codex: HasShortWindow = (%v, %v), want (false, true)", has, known)
	}
	// Standard Codex: 5-hour plus weekly.
	standard := codex(`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000},"secondary_window":{"used_percent":20,"limit_window_seconds":604800}}}`)
	if has, known := standard.HasShortWindow(); !has || !known {
		t.Fatalf("standard Codex: HasShortWindow = (%v, %v), want (true, true)", has, known)
	}
	// No windows: the payload said nothing.
	if has, known := (AccountUsage{}).HasShortWindow(); has || known {
		t.Fatalf("empty: HasShortWindow = (%v, %v), want (false, false)", has, known)
	}
}

// offlineTransport fails the first n requests the way a machine without
// network does: name resolution fails, so no connection is ever made.
type offlineTransport struct {
	failures atomic.Int32
}

func (o *offlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if o.failures.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "server misbehaving", Name: r.URL.Hostname(), Server: "127.0.0.53:53"}}
	}
	return http.DefaultTransport.RoundTrip(r)
}

func newOfflineClaudeEnv(t *testing.T, failures int32) (*testEnv, auth.Account, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	env := newTestEnv(t, nil, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":25.0,"resets_at":"2030-01-01T00:00:00Z"}}`))
	}, nil)
	path := writeAccountFile(t, env.home, "claude-a@b.com.json", map[string]any{
		"type": "claude", "email": "a@b.com", "access_token": "tok",
		"expired": time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05Z"),
	})
	transport := &offlineTransport{}
	transport.failures.Store(failures)
	env.tracker.SetClient(&http.Client{Transport: transport})
	return env, auth.Account{ID: filepath.Base(path), Email: "a@b.com", Type: auth.Claude, FilePath: path}, &calls
}

func hasGoodClaudeWindows(accounts []AccountUsage) bool {
	return len(accounts) == 1 && accounts[0].Error == "" && !accounts[0].Loading &&
		len(accounts[0].Windows) == 1 && accounts[0].Windows[0].Title == "5-hour"
}

// A daemon that starts before the network is up must not keep the startup
// error until someone presses Refresh.
func TestUnreachableUsageRecoversWithoutAnotherRefresh(t *testing.T) {
	env, account, calls := newOfflineClaudeEnv(t, 2)

	env.tracker.SetAccounts([]auth.Account{account})

	var waits []time.Duration
	for range 2 {
		waits = append(waits, env.pendingWake(t).wait)
		env.wake(t)
	}
	if !hasGoodClaudeWindows(env.tracker.Accounts()) {
		t.Fatalf("accounts after two retries = %+v", env.tracker.Accounts())
	}
	if waits[0] != 5*time.Second || waits[1] != 10*time.Second {
		t.Fatalf("retry waits = %v, want [5s 10s]", waits)
	}
	if calls.Load() != 1 {
		t.Fatalf("usage endpoint reached %d times, want 1", calls.Load())
	}
}

func TestRefreshAfterUnreachableFailureRefetches(t *testing.T) {
	env, account, calls := newOfflineClaudeEnv(t, 1)

	env.tracker.SetAccounts([]auth.Account{account})
	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })
	if got := env.tracker.Accounts(); len(got) != 1 || got[0].Error != "A server with the specified hostname could not be found." {
		t.Fatalf("accounts while offline = %+v", got)
	}

	env.tracker.Refresh()
	waitFor(t, func() bool { return hasGoodClaudeWindows(env.tracker.Accounts()) })
	if calls.Load() != 1 {
		t.Fatalf("usage endpoint reached %d times, want 1", calls.Load())
	}
}

func TestGrokBuildAccountHasNoUsage(t *testing.T) {
	grokServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"config":{"creditUsagePercent":20,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","end":"2030-01-08T00:00:00Z"}}}`))
	}))
	t.Cleanup(grokServer.Close)
	env := newTestEnv(t, nil, nil, nil)
	env.tracker.SetBaseURLsWithGrok(serverURL(env.codex), serverURL(env.claude), serverURL(env.tokens), grokServer.URL)
	env.tracker.SetGrokToken(func() (string, *grok.AuthError) { return "grok-bearer", nil })

	authDir := filepath.Join(env.home, ".cli-proxy-api")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A legacy file named auth.json must not lend its usage to Grok Build.
	legacyPath := writeAccountFile(t, authDir, "auth.json", map[string]any{
		"type": "grok-cli", "access": "a", "refresh": "r", "expires": float64(time.Now().Add(time.Hour).UnixMilli()),
	})
	build := auth.Account{ID: auth.GrokBuildAccountID, Email: "g@x.com", Type: auth.Grok, FilePath: filepath.Join(env.home, ".droidproxy", "grok-build", "auth.json")}

	env.tracker.SetAccounts([]auth.Account{build})
	if len(env.tracker.storedAccounts()) != 0 || len(env.tracker.Accounts()) != 0 {
		t.Fatalf("Grok Build account was tracked: %+v", env.tracker.Accounts())
	}
	status, body := env.tracker.ServeEndpoint(EndpointFilter{Provider: "grok"}, time.Now())
	if status != 404 || strings.Contains(string(body), auth.GrokBuildAccountID) {
		t.Fatalf("endpoint = %d %s", status, body)
	}

	env.tracker.SetAccounts([]auth.Account{build, {ID: "auth.json", Email: "g@x.com", Type: auth.Grok, FilePath: legacyPath}})
	waitFor(t, func() bool { return !env.tracker.IsRefreshing() })
	if accounts := env.tracker.Accounts(); len(accounts) != 1 || accounts[0].ID != "auth.json" {
		t.Fatalf("accounts = %+v", accounts)
	}
}
