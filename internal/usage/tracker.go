package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/auth"
	"github.com/nikships/droidproxy-omarchy/internal/grok"
	"github.com/nikships/droidproxy-omarchy/internal/grokbuild"
	"github.com/nikships/droidproxy-omarchy/internal/logx"
	"github.com/nikships/droidproxy-omarchy/internal/meta"
	"github.com/nikships/droidproxy-omarchy/internal/prefs"
)

const (
	requestTimeout = 15 * time.Second
	// The Grok Build gateway makes two upstream calls in a row, each with
	// its own 10 second limit.
	grokBuildRequestTimeout = 25 * time.Second

	unreachableRetryStart = 5 * time.Second
	unreachableRetryMax   = time.Minute

	codexUsageEndpoint       = "https://chatgpt.com/backend-api/wham/usage"
	claudeUsageEndpoint      = "https://api.anthropic.com/api/oauth/usage"
	claudeTokenEndpoint      = "https://platform.claude.com/v1/oauth/token"
	grokUsageEndpoint        = "https://cli-chat-proxy.grok.com/v1/billing?format=credits"
	antigravityUsageEndpoint = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"

	// The Antigravity Hub client identity CLIProxyAPI sends; Cloud Code
	// rejects some model calls from older client versions.
	antigravityUserAgent = "antigravity/hub/2.29.0 (aidev_client; os_type=darwin; arch=arm64; cl=1013060670)"

	// Public OAuth client id of the Claude CLI, same as the macOS app.
	claudeClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
)

// Tracker fetches OAuth usage for Codex and Claude accounts. The HTTP client
// and endpoints are injectable so tests never touch the network.
type Tracker struct {
	mu         sync.Mutex
	accounts   []AccountUsage
	refreshin  bool
	generation int
	onChange   func()
	// authAccounts is every account the daemon knows, from the last
	// SetAccounts; fingerprint identifies the part of it usage is read for.
	authAccounts []auth.Account
	fingerprint  string

	client              *http.Client
	codexUsageURL       string
	claudeUsageURL      string
	claudeTokenURL      string
	grokUsageURL        string
	antigravityUsageURL string

	// grokToken resolves the SuperGrok bearer. Defaults to grok.AccessToken;
	// tests inject a stub so no refresh is attempted.
	grokToken func() (string, *grok.AuthError)
	// grokBuildGateway starts or returns the Grok Build gateway, which reads
	// the Grok Build account's usage.
	grokBuildGateway func(context.Context) (grokbuild.Endpoint, error)
	// metaSnapshots reads last-observed Meta usage. Defaults to the shared
	// store; tests inject an in-memory stub.
	metaSnapshots func(accountID string) *meta.UsageSnapshot
	// probeMeta refreshes a stale Meta snapshot before it is read. Defaults to
	// a live api.meta.ai probe; tests inject a stub.
	probeMeta func(accountID string) meta.ProbeOutcome

	cache *usageCache
	// after runs f once d has passed and returns a func that cancels it;
	// tests inject a manual timer.
	after func(d time.Duration, f func()) (stop func())
	// stopRetry cancels the pending retry of error cards time can clear.
	stopRetry func()
}

// NewTracker creates a tracker with the default HTTP client and endpoints.
// Its usage polling cache lives in dataDir and is timed by now.
func NewTracker(dataDir string, now func() time.Time) *Tracker {
	return &Tracker{
		client:              &http.Client{Timeout: requestTimeout},
		codexUsageURL:       codexUsageEndpoint,
		claudeUsageURL:      claudeUsageEndpoint,
		claudeTokenURL:      claudeTokenEndpoint,
		grokUsageURL:        grokUsageEndpoint,
		antigravityUsageURL: antigravityUsageEndpoint,
		grokToken:           grok.AccessToken,
		metaSnapshots:       func(accountID string) *meta.UsageSnapshot { return meta.SharedUsageStore().Snapshot(accountID) },
		probeMeta:           func(accountID string) meta.ProbeOutcome { return meta.NewUsageProber().Probe(accountID, false) },
		cache: newUsageCache(filepath.Join(dataDir, "usage-cache.json"), now, func() time.Duration {
			return time.Duration(rand.Int64N(int64(30 * time.Second)))
		}),
		after: func(d time.Duration, f func()) func() {
			timer := time.AfterFunc(d, f)
			return func() { timer.Stop() }
		},
	}
}

// SetClient injects the HTTP client used for all usage and token requests.
func (t *Tracker) SetClient(client *http.Client) {
	t.mu.Lock()
	t.client = client
	t.mu.Unlock()
}

// SetBaseURLs overrides the endpoints (tests point these at httptest servers).
func (t *Tracker) SetBaseURLs(codexUsage, claudeUsage, claudeToken string) {
	t.SetBaseURLsWithGrok(codexUsage, claudeUsage, claudeToken, grokUsageEndpoint)
}

// SetBaseURLsWithGrok overrides all endpoints including the Grok billing URL.
func (t *Tracker) SetBaseURLsWithGrok(codexUsage, claudeUsage, claudeToken, grokUsage string) {
	t.mu.Lock()
	t.codexUsageURL, t.claudeUsageURL, t.claudeTokenURL, t.grokUsageURL = codexUsage, claudeUsage, claudeToken, grokUsage
	t.mu.Unlock()
}

// SetAntigravityBaseURL overrides the Antigravity quota endpoint (tests only).
func (t *Tracker) SetAntigravityBaseURL(antigravityUsage string) {
	t.mu.Lock()
	t.antigravityUsageURL = antigravityUsage
	t.mu.Unlock()
}

// SetGrokToken injects the SuperGrok bearer resolver (tests only).
func (t *Tracker) SetGrokToken(fn func() (string, *grok.AuthError)) {
	t.mu.Lock()
	t.grokToken = fn
	t.mu.Unlock()
}

// SetGrokBuildGateway injects the resolver for the Grok Build gateway.
func (t *Tracker) SetGrokBuildGateway(fn func(context.Context) (grokbuild.Endpoint, error)) {
	t.mu.Lock()
	t.grokBuildGateway = fn
	t.mu.Unlock()
}

// SetMetaSnapshots injects the Meta usage reader (tests only).
func (t *Tracker) SetMetaSnapshots(fn func(accountID string) *meta.UsageSnapshot) {
	t.mu.Lock()
	t.metaSnapshots = fn
	t.mu.Unlock()
}

// SetMetaProbe injects the stale-snapshot Meta probe (tests only).
func (t *Tracker) SetMetaProbe(fn func(accountID string) meta.ProbeOutcome) {
	t.mu.Lock()
	t.probeMeta = fn
	t.mu.Unlock()
}

// SetOnChange registers a callback invoked whenever the snapshot changes
// (refresh started or completed).
func (t *Tracker) SetOnChange(fn func()) {
	t.mu.Lock()
	t.onChange = fn
	t.mu.Unlock()
}

// Accounts returns a copy of the current snapshot.
func (t *Tracker) Accounts() []AccountUsage {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]AccountUsage(nil), t.accounts...)
}

// IsRefreshing reports whether a refresh is in flight.
func (t *Tracker) IsRefreshing() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refreshin
}

// usageProviders are the providers with usage cards, in endpoint order.
var usageProviders = []auth.ServiceType{auth.Codex, auth.Claude, auth.Grok, auth.Meta, auth.Antigravity}

// SetAccounts stores every account the daemon knows and refreshes usage when
// the accounts usage is read for changed since the last call. Call it on
// every auth change and provider switch.
func (t *Tracker) SetAccounts(accounts []auth.Account) {
	t.mu.Lock()
	t.authAccounts = append([]auth.Account(nil), accounts...)
	fingerprint := usageFingerprint(shown(t.authAccounts))
	changed := fingerprint != t.fingerprint
	t.fingerprint = fingerprint
	t.mu.Unlock()
	if changed {
		t.Refresh()
	}
}

func (t *Tracker) storedAccounts() []auth.Account {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.authAccounts
}

// shown drops the accounts of a switched-off Grok or Meta provider: they show
// no usage (SettingsView parity), and for Meta this also keeps a stale card
// from spending quota on a probe.
func shown(accounts []auth.Account) []auth.Account {
	var out []auth.Account
	for _, a := range accounts {
		if (a.Type == auth.Grok || a.Type == auth.Meta) && !prefs.IsProviderEnabled(string(a.Type)) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// usageFingerprint mirrors SettingsView.codexUsageAccountSignature, extended
// to every usage-tracked provider: enabled, unexpired account ids (Meta
// ignores key expiry). A re-login or token renewal rewrites the credential
// file in place under the same ID, so each file-based account also carries
// its credential write time; IDs alone would never retrigger a refresh and an
// error card from the old credential would stick.
func usageFingerprint(accounts []auth.Account) string {
	var ids []string
	for _, a := range accounts {
		if !slices.Contains(usageProviders, a.Type) || a.Disabled || a.Type != auth.Meta && a.IsExpired() {
			continue
		}
		id := string(a.Type) + "/" + a.ID
		if a.Type != auth.Meta {
			id += "@" + strconv.FormatInt(a.CredentialModTime.UnixNano(), 10)
			if a.IsAccessExpired() {
				id += "#access-expired"
			}
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return strings.Join(ids, "|")
}

// RefreshNow is Refresh for a person asking for fresh numbers: it skips the
// Polling allowance, but not a Rate-limit backoff.
func (t *Tracker) RefreshNow() {
	for _, a := range eligibleAccounts(shown(t.storedAccounts())) {
		t.cache.skipAllowance(a)
	}
	t.Refresh()
}

// Refresh fetches usage for every eligible stored account, within each
// account's Polling allowance. Accounts are queried concurrently; the
// snapshot starts as loading placeholders and is replaced by the sorted
// results. An empty selection clears the snapshot.
func (t *Tracker) Refresh() {
	enabled := eligibleAccounts(shown(t.storedAccounts()))

	t.mu.Lock()
	t.generation++
	generation := t.generation
	if t.stopRetry != nil {
		t.stopRetry()
		t.stopRetry = nil
	}
	if len(enabled) == 0 {
		t.accounts = nil
		t.refreshin = false
		notify := t.onChange
		t.mu.Unlock()
		if notify != nil {
			notify()
		}
		return
	}

	placeholders := make([]AccountUsage, len(enabled))
	for i, a := range enabled {
		placeholders[i] = loadingPlaceholder(a, a.Type)
	}
	t.accounts = placeholders
	t.refreshin = true
	notify := t.onChange
	t.mu.Unlock()
	if notify != nil {
		notify()
	}

	go func() {
		results := t.fetch(enabled)
		if t.publish(generation, results) {
			t.retryLater(generation, enabled, results, unreachableRetryStart)
		}
	}()
}

// retryLater schedules one wake-up that refetches the error cards time can
// clear: Unreachable ones after backoff, the rest when the cache allows
// their next request. Meta is left out: its card updates from live traffic,
// and its probe is a real request.
func (t *Tracker) retryLater(generation int, accounts []auth.Account, results []AccountUsage, backoff time.Duration) {
	byKey := make(map[string]AccountUsage, len(results))
	for _, r := range results {
		byKey[usageKey(r.Provider, r.ID)] = r
	}
	now := t.cache.now()
	var pending []auth.Account
	var wait time.Duration
	for _, a := range accounts {
		r := byKey[usageKey(string(a.Type), a.ID)]
		if a.Type == auth.Meta || r.Error == "" || !r.failure.clearsWithTime() {
			continue
		}
		due := backoff
		if r.failure != failureUnreachable {
			due = max(0, t.cache.nextAttempt(a).Sub(now))
		}
		if len(pending) == 0 || due < wait {
			wait = due
		}
		pending = append(pending, a)
	}
	if len(pending) == 0 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if generation != t.generation {
		return
	}
	t.stopRetry = t.after(wait, func() {
		t.mu.Lock()
		current := generation == t.generation
		t.mu.Unlock()
		if !current {
			return
		}
		results := t.fetch(pending)
		if t.publish(generation, results) {
			t.retryLater(generation, pending, results, min(2*backoff, unreachableRetryMax))
		}
	})
}

// publish merges results into the snapshot unless a newer refresh has
// started, and reports whether it did.
func (t *Tracker) publish(generation int, results []AccountUsage) bool {
	t.mu.Lock()
	if generation != t.generation {
		t.mu.Unlock()
		return false
	}
	fresh := make(map[string]AccountUsage, len(results))
	for _, r := range results {
		fresh[usageKey(r.Provider, r.ID)] = r
	}
	merged := make([]AccountUsage, 0, len(t.accounts)+len(results))
	for _, a := range t.accounts {
		key := usageKey(a.Provider, a.ID)
		if r, ok := fresh[key]; ok {
			a = r
			delete(fresh, key)
		}
		merged = append(merged, a)
	}
	for _, r := range fresh {
		merged = append(merged, r)
	}
	t.accounts = sortAccountUsages(merged)
	t.refreshin = false
	notify := t.onChange
	t.mu.Unlock()
	if notify != nil {
		notify()
	}
	return true
}

func usageKey(provider, id string) string { return provider + "/" + id }

// eligibleAccounts keeps the accounts usage is read for. Disabled and expired
// accounts are skipped; Meta ignores key expiry, since a stale card still
// shows its "as of" time.
func eligibleAccounts(accounts []auth.Account) []auth.Account {
	var enabled []auth.Account
	for _, st := range []auth.ServiceType{auth.Codex, auth.Claude, auth.Antigravity} {
		for _, a := range ofType(accounts, st) {
			if !a.Disabled && !a.IsExpired() {
				enabled = append(enabled, a)
			}
		}
	}
	enabled = append(enabled, activeGrokAccounts(ofType(accounts, auth.Grok))...)
	for _, a := range ofType(accounts, auth.Meta) {
		if !a.Disabled {
			enabled = append(enabled, a)
		}
	}
	return enabled
}

func ofType(accounts []auth.Account, st auth.ServiceType) []auth.Account {
	var out []auth.Account
	for _, a := range accounts {
		if a.Type == st {
			out = append(out, a)
		}
	}
	return out
}

// fetch reads usage for already-filtered accounts concurrently and returns
// the sorted results.
func (t *Tracker) fetch(accounts []auth.Account) []AccountUsage {
	results := make([]AccountUsage, len(accounts))
	var wg sync.WaitGroup
	for i, account := range accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch account.Type {
			case auth.Claude:
				results[i] = t.cache.usage(account, func() AccountUsage { return t.fetchClaudeUsage(account) })
			case auth.Grok:
				results[i] = t.cache.usage(account, func() AccountUsage { return t.fetchGrokUsage(account) })
			case auth.Meta:
				results[i] = t.cache.usage(account, func() AccountUsage { return t.fetchMetaUsage(account) })
			case auth.Antigravity:
				results[i] = t.cache.usage(account, func() AccountUsage { return t.fetchAntigravityUsage(account) })
			default:
				results[i] = t.cache.usage(account, func() AccountUsage { return t.fetchCodexUsage(account) })
			}
		}()
	}
	wg.Wait()
	return sortAccountUsages(results)
}

// UpdateMetaAccounts replaces only the Meta cards from the local
// last-observed store. Used for live updates when ThinkingProxy sniffs a new
// snapshot, so a Meta response does not refetch Codex/Claude/Grok usage over
// the network.
func (t *Tracker) UpdateMetaAccounts() {
	var fresh []AccountUsage
	for _, a := range ofType(shown(t.storedAccounts()), auth.Meta) {
		if !a.Disabled {
			usage := t.storedMetaUsage(a)
			if usage.Error == "" {
				// Keep the polling cache in step with the live sample so
				// endpoint reads and the next refresh cannot resurrect
				// the older one.
				t.cache.recordObserved(a, usage)
			}
			fresh = append(fresh, usage)
		}
	}
	t.mu.Lock()
	hasMeta := false
	for _, a := range t.accounts {
		if a.Provider == string(auth.Meta) {
			hasMeta = true
			break
		}
	}
	if !hasMeta && len(fresh) == 0 {
		t.mu.Unlock()
		return
	}
	kept := make([]AccountUsage, 0, len(t.accounts)+len(fresh))
	for _, a := range t.accounts {
		if a.Provider != string(auth.Meta) {
			kept = append(kept, a)
		}
	}
	t.accounts = sortAccountUsages(append(kept, fresh...))
	notify := t.onChange
	t.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// sortAccountUsages returns a sorted copy: by provider id, then by email
// (case-insensitive).
func sortAccountUsages(values []AccountUsage) []AccountUsage {
	sorted := append([]AccountUsage(nil), values...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Provider == sorted[j].Provider {
			return strings.ToLower(sorted[i].Email) < strings.ToLower(sorted[j].Email)
		}
		return sorted[i].Provider < sorted[j].Provider
	})
	return sorted
}

// activeGrokAccounts mirrors the macOS tracker: the Grok bearer resolver only
// serves the newest enabled credential file, so other Grok auth files have no
// token source (and are not used for requests either). The Grok Build
// account serves requests alongside it.
func activeGrokAccounts(accounts []auth.Account) []auth.Account {
	activeFile := ""
	if _, activePath, ok := grok.LoadActiveCredentials(); ok {
		activeFile = filepath.Base(activePath)
	}
	var out []auth.Account
	for _, a := range accounts {
		if !a.Disabled && !a.IsExpired() && (a.IsGrokBuild() || activeFile != "" && a.ID == activeFile) {
			out = append(out, a)
		}
	}
	return out
}

// Request helper.

func (t *Tracker) clientAndURL(kind string) (*http.Client, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch kind {
	case "codex":
		return t.client, t.codexUsageURL
	case "claude":
		return t.client, t.claudeUsageURL
	case "grok":
		return t.client, t.grokUsageURL
	case "antigravity":
		return t.client, t.antigravityUsageURL
	default:
		return t.client, t.claudeTokenURL
	}
}

// errText maps transport errors to the user-facing strings URLSession
// produced on macOS.
func errText(err error) string {
	var dnsErr *net.DNSError
	switch {
	case errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(err.Error(), "context deadline exceeded") ||
		strings.Contains(err.Error(), "Client.Timeout"):
		return "The request timed out."
	case errors.As(err, &dnsErr):
		return "A server with the specified hostname could not be found."
	case unreachable(err):
		return "Could not connect to the server."
	}
	return err.Error()
}

// unreachable reports whether a request failed before reaching the server:
// the host name did not resolve or the connection was never made.
func unreachable(err error) bool {
	var dnsErr *net.DNSError
	var opErr *net.OpError
	return errors.As(err, &dnsErr) || errors.As(err, &opErr) && opErr.Op == "dial"
}

func doJSON(client *http.Client, request *http.Request) ([]byte, int, http.Header, error) {
	response, err := client.Do(request)
	if err != nil {
		return nil, 0, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, response.StatusCode, response.Header, err
	}
	return data, response.StatusCode, response.Header, nil
}

// Codex.

func (t *Tracker) fetchCodexUsage(account auth.Account) AccountUsage {
	authData, ok := authValues(account.FilePath)
	if !ok {
		return localFailure(account, "Missing access token")
	}
	token, ok := authData["access_token"]
	if !ok {
		return localFailure(account, "Missing access token")
	}
	if account.IsAccessExpired() {
		return localFailure(account, "Access token expired; it renews on this account's next request")
	}
	client, endpoint := t.clientAndURL("codex")
	if _, err := url.Parse(endpoint); err != nil {
		return localFailure(account, "Invalid usage endpoint")
	}

	request, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return localFailure(account, "Invalid usage endpoint")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "codex-cli")
	if accountID, ok := authData["account_id"]; ok {
		request.Header.Set("ChatGPT-Account-Id", accountID)
	}

	usage := t.fetchJSONUsage(account, client, request, parseCodexWindows)
	if usage.Error == "" {
		credits, limited, retryAfter := t.fetchCodexResetCredits(account)
		usage.ResetCredits = credits
		if limited {
			usage.failure = failureRateLimited
			usage.RetryAfter = retryAfter
		}
	}
	return usage
}

func (t *Tracker) fetchJSONUsage(account auth.Account, client *http.Client, request *http.Request, parse func(any) []Window) AccountUsage {
	data, status, header, err := doJSON(client, request)
	if err != nil {
		return requestFailure(account, err)
	}
	if status < 200 || status >= 300 {
		return failedResponse(account, fmt.Sprintf("Usage API returned %d", status), status, header)
	}
	var body any
	if err := json.Unmarshal(data, &body); err != nil {
		return failedAccount(account, "Usage response did not include quota windows")
	}
	windows := parse(body)
	if len(windows) == 0 {
		return failedAccount(account, "Usage response did not include quota windows")
	}
	return successAccount(account, windows)
}

// Grok.

func (t *Tracker) fetchGrokUsage(account auth.Account) AccountUsage {
	if account.IsGrokBuild() {
		return t.fetchGrokBuildUsage(account)
	}
	t.mu.Lock()
	resolveToken := t.grokToken
	t.mu.Unlock()
	token, authErr := resolveToken()
	if authErr != nil {
		return failedAccount(account, authErr.Error())
	}

	client, endpoint := t.clientAndURL("grok")
	if _, err := url.Parse(endpoint); err != nil {
		return localFailure(account, "Invalid usage endpoint")
	}
	request, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return localFailure(account, "Invalid usage endpoint")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	for _, h := range grok.BuildProxyClientHeaders() {
		request.Header.Set(h[0], h[1])
	}
	request.Header.Set("Accept", "application/json")

	data, status, header, err := doJSON(client, request)
	if err != nil {
		return requestFailure(account, err)
	}
	// No retry on 401: the bearer resolver refreshes only on local expiry,
	// so a retry would resend the same rejected token.
	if status == 401 || status == 403 {
		return failedAccount(account, fmt.Sprintf("Grok rejected the stored credentials (HTTP %d). Reconnect Grok in Settings.", status))
	}
	if status < 200 || status >= 300 {
		return failedResponse(account, fmt.Sprintf("Grok usage API returned %d", status), status, header)
	}
	windows := ParseGrokWindows(data)
	if len(windows) == 0 {
		return failedAccount(account, "Usage response did not include quota windows")
	}
	return successAccount(account, windows)
}

func (t *Tracker) fetchGrokBuildUsage(account auth.Account) AccountUsage {
	t.mu.Lock()
	gateway := t.grokBuildGateway
	client := *t.client
	t.mu.Unlock()
	if gateway == nil {
		return localFailure(account, "Invalid usage endpoint")
	}
	endpoint, err := gateway(context.Background())
	if err != nil {
		return localFailure(account, err.Error())
	}

	client.Timeout = grokBuildRequestTimeout
	request, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(endpoint.Port)+"/control/usage", nil)
	if err != nil {
		return localFailure(account, "Invalid usage endpoint")
	}
	request.Header.Set("Authorization", "Bearer "+endpoint.Token)
	request.Header.Set("Accept", "application/json")

	data, status, header, err := doJSON(&client, request)
	if err != nil {
		return requestFailure(account, err)
	}
	if status != http.StatusOK {
		var body struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &body)
		message := body.Error.Message
		if message == "" {
			message = fmt.Sprintf("Grok Build usage returned %d", status)
		}
		return failedResponse(account, message, status, header)
	}
	windows := parseGrokBuildWindows(data)
	if len(windows) == 0 {
		return failedAccount(account, "Usage response did not include quota windows")
	}
	return successAccount(account, windows)
}

// Antigravity.

func (t *Tracker) fetchAntigravityUsage(account auth.Account) AccountUsage {
	authData, ok := authValues(account.FilePath)
	if !ok {
		return localFailure(account, "Missing access token")
	}
	token, ok := authData["access_token"]
	if !ok {
		return localFailure(account, "Missing access token")
	}
	if account.IsAccessExpired() {
		return localFailure(account, "Access token expired; it renews on this account's next request")
	}
	project, ok := authData["project_id"]
	if !ok {
		return localFailure(account, "Missing project ID")
	}
	client, endpoint := t.clientAndURL("antigravity")
	if _, err := url.Parse(endpoint); err != nil {
		return localFailure(account, "Invalid usage endpoint")
	}
	body, err := json.Marshal(map[string]string{"project": project})
	if err != nil {
		return localFailure(account, "Invalid usage request")
	}
	request, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return localFailure(account, "Invalid usage endpoint")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", antigravityUserAgent)

	data, status, header, err := doJSON(client, request)
	if err != nil {
		return requestFailure(account, err)
	}
	if status < 200 || status >= 300 {
		return failedResponse(account, fmt.Sprintf("Antigravity usage API returned %d", status), status, header)
	}
	windows := ParseAntigravityQuotaSummaryWindows(data)
	if len(windows) == 0 {
		return failedAccount(account, "Usage response did not include quota windows")
	}
	return successAccount(account, windows)
}

// Meta.

// fetchMetaUsage probes for a fresh snapshot when the stored one is stale,
// then reads the store. Meta has no usage endpoint: the 5-hour window and
// weekly percents arrive as `response.subscription_usage` SSE events that
// ThinkingProxy sniffs into the store and the probe requests. A failed probe
// or expired key falls back to the stored snapshot, so a stale card still
// shows its "as of" time.
func (t *Tracker) fetchMetaUsage(account auth.Account) AccountUsage {
	t.mu.Lock()
	probe := t.probeMeta
	t.mu.Unlock()
	outcome := probe(account.ID)
	usage := t.storedMetaUsage(account)
	if outcome.RateLimited {
		// The stored snapshot still serves, but the cache must honor
		// the provider cooldown instead of the 60s probe interval.
		usage.failure = failureRateLimited
		usage.RetryAfter = retryAfterDate(outcome.RetryAfter, time.Now())
	}
	return usage
}

// storedMetaUsage is the account's last observed Meta usage, without probing.
func (t *Tracker) storedMetaUsage(account auth.Account) AccountUsage {
	t.mu.Lock()
	readSnapshot := t.metaSnapshots
	t.mu.Unlock()
	snapshot := readSnapshot(account.ID)
	if snapshot == nil {
		return failedAccount(account, "No usage observed yet — send a Meta request through DroidProxy")
	}
	windows := ParseMetaWindows(*snapshot, time.Now())
	if len(windows) == 0 {
		return failedAccount(account, "Stored Meta usage was incomplete")
	}
	usage := successAccount(account, windows)
	observed := snapshot.ObservedAt
	usage.UpdatedAt = &observed
	return usage
}

// Claude.

func (t *Tracker) fetchClaudeUsage(account auth.Account) AccountUsage {
	authData, ok := authValues(account.FilePath)
	if !ok {
		return localFailure(account, "Missing access token")
	}
	token, ok := authData["access_token"]
	if !ok {
		return localFailure(account, "Missing access token")
	}

	client, endpoint := t.clientAndURL("claude")
	expired := false
	if exp, ok := authData["expired"]; ok {
		if date := parseISO8601Date(exp); date != nil && !date.After(time.Now()) {
			expired = true
		}
	}

	if expired {
		newToken, err := t.refreshClaudeTokens(account.FilePath)
		if err != nil {
			usage := requestFailure(account, err)
			usage.Error = "Token refresh failed: " + usage.Error
			return usage
		}
		token = newToken
	}
	return t.executeClaudeUsageRequest(account, client, endpoint, token)
}

func (t *Tracker) executeClaudeUsageRequest(account auth.Account, client *http.Client, endpoint, token string) AccountUsage {
	data, status, header, err := doJSON(client, makeClaudeUsageRequest(endpoint, token))
	if err != nil {
		return requestFailure(account, err)
	}
	if status == 401 || status == 403 {
		return t.retryClaudeUsageAfterRefresh(account, client, endpoint)
	}
	if status < 200 || status >= 300 {
		return failedResponse(account, fmt.Sprintf("Claude usage API returned %d", status), status, header)
	}
	windows := ParseClaudeWindows(data)
	if len(windows) == 0 {
		return failedAccount(account, "Usage response did not include quota windows")
	}
	return claudeSuccess(account, data, windows)
}

func (t *Tracker) retryClaudeUsageAfterRefresh(account auth.Account, client *http.Client, endpoint string) AccountUsage {
	if _, ok := authValues(account.FilePath); !ok {
		return failedAccount(account, "Failed to read credentials for retry")
	}
	newToken, err := t.refreshClaudeTokens(account.FilePath)
	if err != nil {
		usage := requestFailure(account, err)
		usage.Error = "Retry token refresh failed: " + usage.Error
		return usage
	}
	data, status, header, err := doJSON(client, makeClaudeUsageRequest(endpoint, newToken))
	if err != nil || data == nil {
		usage := failedAccount(account, "No HTTP response on retry")
		if err != nil {
			usage.failure = transportFailure(err)
		}
		return usage
	}
	if status != 200 {
		return failedResponse(account, fmt.Sprintf("Claude usage returned %d after refresh retry", status), status, header)
	}
	windows := ParseClaudeWindows(data)
	if len(windows) == 0 {
		return failedAccount(account, "Usage response did not include quota windows")
	}
	return claudeSuccess(account, data, windows)
}

func makeClaudeUsageRequest(endpoint, token string) *http.Request {
	// cedar_ember=1 asks the usage payload to include banked-reset grants.
	if parsed, err := url.Parse(endpoint); err == nil {
		query := parsed.Query()
		query.Set("cedar_ember", "1")
		query.Set("skip_spend", "1")
		parsed.RawQuery = query.Encode()
		endpoint = parsed.String()
	}
	request, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("anthropic-beta", "oauth-2025-04-20")
	return request
}

func claudeSuccess(account auth.Account, data []byte, windows []Window) AccountUsage {
	usage := successAccount(account, windows)
	usage.ResetCredits = parseClaudeResetCredits(data, time.Now())
	return usage
}

// refreshClaudeTokens refreshes the OAuth tokens for an auth file, rewrites
// the file pretty-printed (access_token, refresh_token, expired, last_refresh)
// and returns the new access token.
func (t *Tracker) refreshClaudeTokens(filePath string) (string, error) {
	authData, ok := authValues(filePath)
	if !ok {
		return "", errors.New("No refresh token available")
	}
	refreshToken, ok := authData["refresh_token"]
	if !ok {
		return "", errors.New("No refresh token available")
	}

	client, endpoint := t.clientAndURL("token")
	body := "client_id=" + claudeClientID + "&grant_type=refresh_token&refresh_token=" + formURLEncode(refreshToken)
	request, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewBufferString(body))
	if err != nil {
		return "", errors.New("Token refresh failed")
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	data, status, _, err := doJSON(client, request)
	if err != nil {
		return "", err
	}
	if status != 200 {
		return "", errors.New("Token refresh failed")
	}

	var tokens struct {
		AccessToken  string  `json:"access_token"`
		RefreshToken string  `json:"refresh_token"`
		ExpiresIn    float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &tokens); err != nil ||
		tokens.AccessToken == "" || tokens.RefreshToken == "" {
		return "", errors.New("Invalid token response format")
	}

	expiresIn := tokens.ExpiresIn
	if expiresIn == 0 {
		expiresIn = 3600
	}
	now := time.Now()
	newExpired := now.Add(time.Duration(expiresIn) * time.Second).UTC().Format("2006-01-02T15:04:05Z")

	var existing map[string]any
	if raw, err := os.ReadFile(filePath); err == nil {
		_ = json.Unmarshal(raw, &existing)
	}
	if existing == nil {
		existing = map[string]any{}
	}
	existing["access_token"] = tokens.AccessToken
	existing["refresh_token"] = tokens.RefreshToken
	existing["expired"] = newExpired
	existing["last_refresh"] = now.UTC().Format("2006-01-02T15:04:05Z")

	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(existing); err != nil {
		return "", err
	}
	if err := os.WriteFile(filePath, buf.Bytes(), 0o600); err != nil {
		return "", err
	}

	logx.Logf("[OAuthUsageTracker] Refreshed Claude tokens for %s", filePath)
	return tokens.AccessToken, nil
}

// formURLEncode percent-encodes with the unreserved set (RFC 3986), matching
// Swift's addingPercentEncoding(withAllowedCharacters:) in the tracker.
func formURLEncode(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9',
			c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0x0f])
		}
	}
	return b.String()
}
