// Package usage tracks OAuth quota windows for Codex and Claude accounts
// (macOS OAuthUsageTracker).
package usage

import (
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/auth"
)

// Window is one quota window. RemainingPercent/HasRemaining/ResetText are the
// fields the control API serializes (docs/control-api.md "usage").
type Window struct {
	Title            string     `json:"title"`
	RemainingPercent *float64   `json:"remainingPercent"`
	HasRemaining     bool       `json:"hasRemaining"`
	ResetText        string     `json:"resetText"`
	UsedPercent      *float64   `json:"-"`
	ResetDate        *time.Time `json:"-"`
	// LengthSeconds is the window's full length when the payload or the
	// bucket name states it (0 = unstated). It distinguishes plans with a
	// short (5-hour-class) window from weekly-only plans.
	LengthSeconds int `json:"-"`
}

// shortWindowMaxSeconds bounds a "short" window: the 5-hour class, with
// slack for providers that round to 5–6 hours.
const shortWindowMaxSeconds = 6 * 3600

// HasShortWindow reports whether this account's plan includes a short
// (5-hour-class) quota window, and whether the payload said so at all.
// Weekly-only plans (Claude Max/Ultra class, GPT Pro) report (false, true);
// an account whose windows carry no lengths or titles reports (false, false).
func (a AccountUsage) HasShortWindow() (has, known bool) {
	for _, w := range a.Windows {
		switch {
		case w.LengthSeconds > 0:
			known = true
			if w.LengthSeconds <= shortWindowMaxSeconds {
				has = true
			}
		case w.Title == "5-hour":
			has, known = true, true
		}
	}
	return has, known
}

// AccountUsage is the usage snapshot for one account.
type AccountUsage struct {
	ID           string     `json:"-"`
	Provider     string     `json:"provider"`
	ProviderName string     `json:"providerName"`
	Email        string     `json:"email"`
	Loading      bool       `json:"loading"`
	Error        string     `json:"error"`
	Windows      []Window   `json:"windows"`
	UpdatedAt    *time.Time `json:"-"`
	// RateLimited (HTTP 429) and RetryAfter drive the polling cache backoff.
	RateLimited bool       `json:"-"`
	RetryAfter  *time.Time `json:"-"`
	// LocalFailure marks failures decided without an upstream request
	// (missing/expired stored token): the cache must not reserve the
	// polling budget for them, or a token renewed seconds later would
	// still show the cached error until the reservation lapses.
	LocalFailure bool `json:"-"`
	// Unreachable marks a request that never reached the server (DNS or
	// connect failure). It cost no quota, so it spends no polling budget,
	// and the tracker retries it until the network is back.
	Unreachable bool `json:"-"`
	// ResetCredits is the banked-reset state (Codex and Claude only).
	ResetCredits *ResetCredits `json:"-"`
}

// newWindow builds a Window from a used percentage, computing the
// remaining fields like the Swift remainingPercent property.
func newWindow(title string, usedPercent *float64, resetText string, resetDate *time.Time) Window {
	w := Window{Title: title, ResetText: resetText, ResetDate: resetDate}
	if usedPercent != nil {
		remaining := 100 - *usedPercent
		if remaining < 0 {
			remaining = 0
		}
		w.UsedPercent = usedPercent
		w.RemainingPercent = &remaining
		w.HasRemaining = remaining > 0
	}
	return w
}

func loadingPlaceholder(account auth.Account, provider auth.ServiceType) AccountUsage {
	return AccountUsage{
		ID:           account.ID,
		Provider:     string(provider),
		ProviderName: provider.DisplayName(),
		Email:        account.DisplayName(),
		Loading:      true,
	}
}

func successAccount(account auth.Account, windows []Window) AccountUsage {
	now := time.Now()
	return AccountUsage{
		ID:           account.ID,
		Provider:     string(account.Type),
		ProviderName: account.Type.DisplayName(),
		Email:        account.DisplayName(),
		Windows:      windows,
		UpdatedAt:    &now,
	}
}

func failedAccount(account auth.Account, message string) AccountUsage {
	now := time.Now()
	return AccountUsage{
		ID:           account.ID,
		Provider:     string(account.Type),
		ProviderName: account.Type.DisplayName(),
		Email:        account.DisplayName(),
		Error:        message,
		UpdatedAt:    &now,
	}
}

// localFailure is failedAccount for checks that never leave the machine.
func localFailure(account auth.Account, message string) AccountUsage {
	usage := failedAccount(account, message)
	usage.LocalFailure = true
	return usage
}

// requestFailure is failedAccount for an error from sending a request.
func requestFailure(account auth.Account, err error) AccountUsage {
	usage := failedAccount(account, errText(err))
	usage.Unreachable = unreachable(err)
	return usage
}

func failedResponse(account auth.Account, message string, status int, header http.Header) AccountUsage {
	usage := failedAccount(account, message)
	usage.RateLimited = status == http.StatusTooManyRequests
	usage.RetryAfter = retryAfterDate(header.Get("Retry-After"), time.Now())
	return usage
}

// authValues reads the auth file and returns its non-empty string fields.
func authValues(path string) (map[string]string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var jsonData map[string]any
	if err := json.Unmarshal(data, &jsonData); err != nil {
		return nil, false
	}
	values := make(map[string]string, len(jsonData))
	for key, value := range jsonData {
		if s, ok := value.(string); ok && s != "" {
			values[key] = s
		}
	}
	return values, true
}
