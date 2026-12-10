package daemon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/control"
	"github.com/nikships/droidproxy-omarchy/internal/events"
	"github.com/nikships/droidproxy-omarchy/internal/grok"
	"github.com/nikships/droidproxy-omarchy/internal/meta"
	"github.com/nikships/droidproxy-omarchy/internal/paths"
)

// fakeUsageAPI serves Codex usage and banked resets, Claude usage, and Grok
// billing, and counts the Codex and Claude usage reads per access token.
type fakeUsageAPI struct {
	server *httptest.Server

	mu      sync.Mutex
	reads   map[string]int
	used    map[string]int
	failing map[string]bool
	status  map[string]int
}

func newFakeUsageAPI(t *testing.T) *fakeUsageAPI {
	t.Helper()
	api := &fakeUsageAPI{reads: map[string]int{}, used: map[string]int{}, failing: map[string]bool{}, status: map[string]int{}}
	token := func(r *http.Request) string { return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") }
	mux := http.NewServeMux()
	mux.HandleFunc("/wham/usage", func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.reads[token(r)]++
		failing, used := api.failing[token(r)], api.used[token(r)]
		api.mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":18000},"secondary_window":{"used_percent":50,"limit_window_seconds":604800}}}`, used)
	})
	mux.HandleFunc("/wham/rate-limit-reset-credits", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"credits":[{"id":"c1","status":"available","reset_type":"codex_rate_limits","expires_at":"2999-01-01T00:00:00Z"}]}`))
	})
	mux.HandleFunc("/wham/rate-limit-reset-credits/consume", func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.used[token(r)] = 0
		api.mu.Unlock()
		_, _ = w.Write([]byte(`{"code":"reset"}`))
	})
	mux.HandleFunc("/claude", func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.reads[token(r)]++
		status := api.status[token(r)]
		api.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":25.0,"resets_at":"2030-01-01T00:00:00Z"}}`))
	})
	mux.HandleFunc("/grok/billing", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"config":{"creditUsagePercent":20,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","end":"2030-01-08T00:00:00Z"}}}`))
	})
	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

func (api *fakeUsageAPI) readsOf(token string) int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.reads[token]
}

func (api *fakeUsageAPI) set(token string, used int, failing bool) {
	api.mu.Lock()
	api.used[token], api.failing[token] = used, failing
	api.mu.Unlock()
}

// setStatus makes Claude usage reads with token answer status (0 = 200).
func (api *fakeUsageAPI) setStatus(token string, status int) {
	api.mu.Lock()
	api.status[token] = status
	api.mu.Unlock()
}

// startUsageDaemon boots the test daemon with its usage tracker pointed at
// a fakeUsageAPI and Meta usage read from a fixed snapshot.
func startUsageDaemon(t *testing.T) (*control.Client, *Daemon, *fakeUsageAPI) {
	t.Helper()
	client, _, d := startDaemon(t)
	api := newFakeUsageAPI(t)
	base := api.server.URL
	d.usage.SetBaseURLsWithGrok(base+"/wham/usage", base+"/claude", base+"/token", base+"/grok/billing")
	d.usage.SetGrokToken(func() (string, *grok.AuthError) { return "grok-bearer", nil })
	d.usage.SetMetaSnapshots(func(string) *meta.UsageSnapshot {
		return &meta.UsageSnapshot{
			WindowUsedPercent: 10, WindowResetsAt: time.Now().Add(time.Hour), WindowDurationMins: 300,
			WeeklyUsedPercent: 20, WeeklyResetsAt: time.Now().Add(24 * time.Hour), ObservedAt: time.Now(),
		}
	})
	d.usage.SetMetaProbe(func(string) meta.ProbeOutcome { return meta.ProbeOutcome{} })
	return client, d, api
}

func writeAuthFile(t *testing.T, name string, fields map[string]any) {
	t.Helper()
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.AuthDir(), name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeCodexAccount writes the Codex auth file name whose access token is
// token; rewriting it is a re-login under the same account id.
func writeCodexAccount(t *testing.T, name, token string) {
	t.Helper()
	writeAuthFile(t, name, map[string]any{"type": "codex", "email": token + "@example.com", "access_token": token, "account_id": "acct-" + token})
}

func usageCard(st control.State, provider, id string) (control.UsageAccount, bool) {
	for _, a := range st.Usage.Accounts {
		if a.Provider == provider && a.ID == id {
			return a, true
		}
	}
	return control.UsageAccount{}, false
}

func cardLoaded(st control.State, provider, id string) bool {
	card, ok := usageCard(st, provider, id)
	return ok && !card.Loading && card.Error == "" && len(card.Windows) > 0
}

func fiveHourRemaining(card control.UsageAccount) float64 {
	for _, w := range card.Windows {
		if w.Title == "5-hour" && w.RemainingPercent != nil {
			return *w.RemainingPercent
		}
	}
	return -1
}

// A Codex sample is served from the polling cache for 15 seconds; past
// that, any refresh reaches the server.
const codexPollingBudget = 16 * time.Second

func TestUsageRefetchesOnlyWhenUsageAccountsChange(t *testing.T) {
	client, _, api := startUsageDaemon(t)
	writeCodexAccount(t, "codex-a.json", "a")
	stateWhen(t, client, 10*time.Second, func(s control.State) bool { return cardLoaded(s, "codex", "codex-a.json") }, "codex usage card")
	if got := api.readsOf("a"); got != 1 {
		t.Fatalf("usage reads after adding the account = %d, want 1", got)
	}

	time.Sleep(codexPollingBudget)
	// A Kimi login changes the auth directory but no account usage is read for.
	writeAuthFile(t, "kimi-k.json", map[string]any{"type": "kimi", "email": "k@example.com"})
	stateWhen(t, client, 10*time.Second, func(s control.State) bool {
		for _, p := range s.Providers {
			if p.ID == "kimi" {
				return len(p.Accounts) == 1
			}
		}
		return false
	}, "kimi account to appear")
	time.Sleep(time.Second)
	if got := api.readsOf("a"); got != 1 {
		t.Fatalf("usage reads after an unrelated auth change = %d, want 1", got)
	}

	if res := callOK(t, client, "usage.refresh", nil); !res.OK {
		t.Fatalf("usage.refresh = %+v", res)
	}
	waitFor(t, 10*time.Second, func() bool { return api.readsOf("a") == 2 }, "manual refresh to refetch usage")
}

func TestUsageRefetchesWhenCredentialIsRewritten(t *testing.T) {
	client, _, api := startUsageDaemon(t)
	api.set("a", 0, true)
	writeCodexAccount(t, "codex-a.json", "a")
	stateWhen(t, client, 10*time.Second, func(s control.State) bool {
		card, ok := usageCard(s, "codex", "codex-a.json")
		return ok && !card.Loading && card.Error != ""
	}, "codex error card")

	api.set("a", 0, false)
	writeCodexAccount(t, "codex-a.json", "a")
	stateWhen(t, client, 10*time.Second, func(s control.State) bool { return cardLoaded(s, "codex", "codex-a.json") },
		"re-login to replace the error card")
	if got := api.readsOf("a"); got != 2 {
		t.Fatalf("usage reads = %d, want 2", got)
	}
}

func TestUsageRedeemResetRefreshesCard(t *testing.T) {
	client, _, api := startUsageDaemon(t)
	api.set("a", 90, false)
	writeCodexAccount(t, "codex-a.json", "a")
	stateWhen(t, client, 10*time.Second, func(s control.State) bool {
		card, _ := usageCard(s, "codex", "codex-a.json")
		return cardLoaded(s, "codex", "codex-a.json") && fiveHourRemaining(card) == 10
	}, "pre-reset usage card")

	if res := callOK(t, client, "usage.redeemReset", map[string]any{"provider": "codex", "accountId": "codex-a.json"}); !res.OK {
		t.Fatalf("usage.redeemReset = %+v", res)
	}
	stateWhen(t, client, 10*time.Second, func(s control.State) bool {
		card, _ := usageCard(s, "codex", "codex-a.json")
		return cardLoaded(s, "codex", "codex-a.json") && fiveHourRemaining(card) == 100
	}, "post-reset usage card")
	if got := api.readsOf("a"); got != 2 {
		t.Fatalf("usage reads = %d, want 2", got)
	}

	res := callOK(t, client, "usage.redeemReset", map[string]any{"provider": "codex", "accountId": "codex-missing.json"})
	if res.OK || res.Error != "Unknown account." {
		t.Fatalf("redeem for an unknown account = %+v", res)
	}
}

func TestUsageCardsFollowAccountAndProviderSwitches(t *testing.T) {
	client, d, _ := startUsageDaemon(t)
	writeCodexAccount(t, "codex-a.json", "a")
	writeCodexAccount(t, "codex-b.json", "b")
	writeAuthFile(t, "grok-cli.json", map[string]any{
		"type": "grok-cli", "access": "a", "refresh": "r", "expires": float64(time.Now().Add(time.Hour).UnixMilli()),
	})
	credentials := meta.Credentials{IdentityToken: "meta-identity", APIKey: "meta-key", APIKeyExpiresAt: float64(time.Now().Add(24 * time.Hour).Unix())}
	metaID := meta.AccountForCredentials(credentials).ID
	if !d.metaStore.Save(credentials) {
		t.Fatal("could not save the Meta account")
	}
	stateWhen(t, client, 15*time.Second, func(s control.State) bool {
		return cardLoaded(s, "codex", "codex-a.json") && cardLoaded(s, "codex", "codex-b.json") &&
			cardLoaded(s, "grok", "grok-cli.json") && cardLoaded(s, "meta", metaID)
	}, "codex, grok and meta usage cards")

	without := func(provider, id, what string) {
		t.Helper()
		stateWhen(t, client, 10*time.Second, func(s control.State) bool {
			_, ok := usageCard(s, provider, id)
			return !ok
		}, what)
	}
	endpoint := func(query string) (int, string) {
		t.Helper()
		status, body, ok := d.serveUsageEndpoint("/droidproxy/usage?" + query)
		if !ok {
			t.Fatalf("usage endpoint did not answer %q", query)
		}
		return status, string(body)
	}

	if res := callOK(t, client, "account.toggleDisabled", map[string]any{"provider": "codex", "accountId": "codex-b.json"}); !res.OK {
		t.Fatalf("disable codex-b = %+v", res)
	}
	without("codex", "codex-b.json", "disabled account's card to drop")

	if res := callOK(t, client, "provider.setEnabled", map[string]any{"provider": "grok", "enabled": false}); !res.OK {
		t.Fatalf("grok off = %+v", res)
	}
	without("grok", "grok-cli.json", "grok card to hide")
	if status, body := endpoint("provider=grok"); status != http.StatusNotFound || !strings.Contains(body, `"id": "grok-cli.json"`) {
		t.Fatalf("endpoint with grok off = %d %s", status, body)
	}
	if res := callOK(t, client, "usage.redeemReset", map[string]any{"provider": "grok", "accountId": "grok-cli.json"}); res.OK || res.Error != "Unknown account." {
		t.Fatalf("redeem on a switched-off provider = %+v", res)
	}

	if res := callOK(t, client, "provider.setEnabled", map[string]any{"provider": "meta", "enabled": false}); !res.OK {
		t.Fatalf("meta off = %+v", res)
	}
	without("meta", metaID, "meta card to hide")
	stateWhen(t, client, 10*time.Second, func(s control.State) bool { return !s.Usage.Refreshing }, "usage refresh to settle")
	events.Publish(events.MetaUsageChanged)
	time.Sleep(300 * time.Millisecond)
	st, _ := client.State()
	if _, ok := usageCard(st, "meta", metaID); ok {
		t.Fatal("a live Meta sample brought back the card of a switched-off provider")
	}

	for _, provider := range []string{"grok", "meta"} {
		if res := callOK(t, client, "provider.setEnabled", map[string]any{"provider": provider, "enabled": true}); !res.OK {
			t.Fatalf("%s on = %+v", provider, res)
		}
	}
	stateWhen(t, client, 10*time.Second, func(s control.State) bool {
		return cardLoaded(s, "grok", "grok-cli.json") && cardLoaded(s, "meta", metaID)
	}, "grok and meta cards to return")
	if res := callOK(t, client, "usage.redeemReset", map[string]any{"provider": "grok", "accountId": "grok-cli.json"}); res.OK || res.Error != "Banked resets are only available for Codex and Claude accounts." {
		t.Fatalf("redeem on a grok account = %+v", res)
	}

	// The panel gates only Grok and Meta on their provider switch; the
	// endpoint gates every provider.
	if res := callOK(t, client, "provider.setEnabled", map[string]any{"provider": "codex", "enabled": false}); !res.OK {
		t.Fatalf("codex off = %+v", res)
	}
	time.Sleep(300 * time.Millisecond)
	if st, _ := client.State(); !cardLoaded(st, "codex", "codex-a.json") {
		t.Fatal("switching codex off must keep its panel card")
	}
	if status, body := endpoint("provider=codex"); status != http.StatusNotFound {
		t.Fatalf("endpoint with codex off = %d %s", status, body)
	}
	if status, body := endpoint("provider=grok"); status != http.StatusOK || !strings.Contains(body, `"id": "grok-cli.json"`) {
		t.Fatalf("endpoint with grok on = %d %s", status, body)
	}
}

// writeClaudeAccount writes the Claude auth file name whose access token is
// token.
func writeClaudeAccount(t *testing.T, name, token string) {
	t.Helper()
	writeAuthFile(t, name, map[string]any{
		"type": "claude", "email": token + "@example.com", "access_token": token,
		"expired": time.Now().Add(24 * time.Hour).UTC().Format("2006-01-02T15:04:05Z"),
	})
}

func TestUsageRefreshButtonSkipsPollingAllowance(t *testing.T) {
	client, _, api := startUsageDaemon(t)
	writeClaudeAccount(t, "claude-c.json", "c")
	stateWhen(t, client, 10*time.Second, func(s control.State) bool { return cardLoaded(s, "claude", "claude-c.json") }, "claude usage card")
	if got := api.readsOf("c"); got != 1 {
		t.Fatalf("usage reads after adding the account = %d, want 1", got)
	}

	if res := callOK(t, client, "usage.refresh", nil); !res.OK {
		t.Fatalf("usage.refresh = %+v", res)
	}
	waitFor(t, 5*time.Second, func() bool { return api.readsOf("c") == 2 }, "Refresh to refetch inside the 300s polling allowance")
}

func TestUsageRefreshButtonKeepsRateLimitBackoff(t *testing.T) {
	client, _, api := startUsageDaemon(t)
	api.setStatus("c", http.StatusTooManyRequests)
	writeClaudeAccount(t, "claude-c.json", "c")
	rateLimited := func(s control.State) bool {
		card, ok := usageCard(s, "claude", "claude-c.json")
		return ok && !card.Loading && card.Error == "Claude usage API returned 429"
	}
	stateWhen(t, client, 10*time.Second, rateLimited, "rate-limited claude card")

	api.setStatus("c", 0)
	if res := callOK(t, client, "usage.refresh", nil); !res.OK {
		t.Fatalf("usage.refresh = %+v", res)
	}
	st := stateWhen(t, client, 10*time.Second, func(s control.State) bool { return !s.Usage.Refreshing }, "usage refresh to settle")
	if !rateLimited(st) {
		t.Fatalf("claude card after Refresh = %+v, want the 429 kept", st.Usage.Accounts)
	}
	if got := api.readsOf("c"); got != 1 {
		t.Fatalf("usage reads = %d, want 1: Refresh broke the rate-limit backoff", got)
	}
}
