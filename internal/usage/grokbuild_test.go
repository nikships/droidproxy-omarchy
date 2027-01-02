package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/auth"
	"github.com/nikships/droidproxy-omarchy/internal/grok"
	"github.com/nikships/droidproxy-omarchy/internal/grokbuild"
)

func grokBuildEnv(t *testing.T, status int, body string) (*testEnv, auth.Account, *atomic.Int32) {
	t.Helper()
	env := newTestEnv(t, nil, nil, nil)
	calls := &atomic.Int32{}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/control/usage" || r.Header.Get("Authorization") != "Bearer gw-token" {
			t.Errorf("request = %s %s %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(gateway.Close)
	port := gateway.Listener.Addr().(*net.TCPAddr).Port
	env.tracker.SetGrokBuildGateway(func(context.Context) (grokbuild.Endpoint, error) {
		return grokbuild.Endpoint{Port: port, Token: "gw-token"}, nil
	})
	account := auth.Account{ID: auth.GrokBuildAccountID, Email: "g@x.com", Type: auth.Grok, FilePath: grokbuild.AuthPath(filepath.Join(env.home, ".droidproxy", "grok-build"))}
	return env, account, calls
}

func refreshNow(t *testing.T, tracker *Tracker, accounts ...auth.Account) []AccountUsage {
	t.Helper()
	tracker.SetAccounts(accounts)
	waitFor(t, func() bool { return !tracker.IsRefreshing() })
	return tracker.Accounts()
}

func TestGrokBuildUsageGoesThroughCache(t *testing.T) {
	env, account, calls := grokBuildEnv(t, 200, `{"windows":[
		{"title":"Weekly","usedPercent":42.5,"resetsAtMs":1800000000000,"lengthSeconds":604800,"overageBilled":false},
		{"title":"Credits","usedPercent":100,"resetsAtMs":null,"lengthSeconds":null,"overageBilled":true}]}`)

	cards := refreshNow(t, env.tracker, account)
	if len(cards) != 1 || cards[0].ID != "grok-build" || cards[0].Provider != "grok" || cards[0].Email != "g@x.com · Grok Build" || len(cards[0].Windows) != 2 {
		t.Fatalf("cards = %+v", cards)
	}
	weekly, credits := cards[0].Windows[0], cards[0].Windows[1]
	if weekly.Title != "Weekly" || *weekly.RemainingPercent != 57.5 || weekly.ResetDate.UnixMilli() != 1_800_000_000_000 || weekly.ResetText == "" || weekly.LengthSeconds != 604800 {
		t.Fatalf("weekly = %+v", weekly)
	}
	if credits.Title != "Credits" || *credits.RemainingPercent != 0 || credits.ResetDate != nil || credits.ResetText != "" || credits.LengthSeconds != 0 {
		t.Fatalf("credits = %+v", credits)
	}

	status, body := env.tracker.ServeEndpoint(EndpointFilter{Provider: "grok", Account: "grok-build"}, time.UnixMilli(1_800_000_000_000-60_000))
	var root struct {
		Accounts []struct {
			ID      string           `json:"id"`
			Windows []map[string]any `json:"windows"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(body, &root); err != nil || status != 200 || len(root.Accounts) != 1 || root.Accounts[0].ID != "grok-build" {
		t.Fatalf("endpoint = %d %s", status, body)
	}
	first, second := root.Accounts[0].Windows[0], root.Accounts[0].Windows[1]
	if first["used_percent"] != 42.5 || first["resets_in_seconds"] != 60.0 || first["overage_billed"] != nil {
		t.Fatalf("first window = %v", first)
	}
	if second["resets_at"] != nil || second["overage_billed"] != true {
		t.Fatalf("second window = %v", second)
	}
	if calls.Load() != 1 {
		t.Fatalf("gateway reads = %d, want 1", calls.Load())
	}
}

func TestGrokBuildUsageErrors(t *testing.T) {
	for _, c := range []struct {
		status     int
		body, want string
	}{
		{502, `{"error":{"message":"Grok Build is down."}}`, "Grok Build is down."},
		{401, `nope`, "Grok Build usage returned 401"},
		{200, `{"windows":[]}`, "Usage response did not include quota windows"},
	} {
		env, account, _ := grokBuildEnv(t, c.status, c.body)
		if cards := refreshNow(t, env.tracker, account); len(cards) != 1 || cards[0].Error != c.want {
			t.Errorf("%d %s -> %+v", c.status, c.body, cards)
		}
	}

	env, account, _ := grokBuildEnv(t, 200, `{}`)
	env.tracker.SetGrokBuildGateway(func(context.Context) (grokbuild.Endpoint, error) {
		return grokbuild.Endpoint{}, &grokbuild.Failure{Message: grokbuild.MissingNodeMessage}
	})
	if cards := refreshNow(t, env.tracker, account); len(cards) != 1 || cards[0].Error != grokbuild.MissingNodeMessage {
		t.Fatalf("cards without gateway = %+v", cards)
	}
}

func TestGrokBuildUsageBesideLegacy(t *testing.T) {
	env, account, _ := grokBuildEnv(t, 200, `{"windows":[{"title":"Monthly","usedPercent":10,"resetsAtMs":null,"lengthSeconds":2592000,"overageBilled":false}]}`)
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"config":{"creditUsagePercent":20,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","end":"2030-01-08T00:00:00Z"}}}`)
	}))
	t.Cleanup(legacy.Close)
	env.tracker.SetBaseURLsWithGrok("", "", "", legacy.URL)
	env.tracker.SetGrokToken(func() (string, *grok.AuthError) { return "grok-bearer", nil })
	authDir := filepath.Join(env.home, ".cli-proxy-api")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := writeAccountFile(t, authDir, "grok-cli.json", map[string]any{
		"type": "grok-cli", "access": "a", "refresh": "r", "expires": float64(time.Now().Add(time.Hour).UnixMilli()),
	})
	other := auth.Account{ID: "grok-cli.json", Email: "g@x.com", Type: auth.Grok, FilePath: path}

	titles := map[string]string{}
	for _, card := range refreshNow(t, env.tracker, account, other) {
		titles[card.ID] = card.Windows[0].Title
	}
	if len(titles) != 2 || titles["grok-build"] != "Monthly" || titles["grok-cli.json"] != "Weekly" {
		t.Fatalf("titles = %v", titles)
	}

	account.Disabled = true
	if cards := refreshNow(t, env.tracker, account, other); len(cards) != 1 || cards[0].ID != "grok-cli.json" {
		t.Fatalf("cards with Grok Build disabled = %+v", cards)
	}
}
