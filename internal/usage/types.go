// Package usage tracks OAuth quota windows for Codex and Claude accounts
// (macOS OAuthUsageTracker).
package usage

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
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
	// OverageBilled means use past 100% is billed and requests keep working.
	OverageBilled bool `json:"-"`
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
	failure      failureKind
	// RetryAfter is the provider's Retry-After; the cache waits at least
	// that long before the next request.
	RetryAfter *time.Time `json:"-"`
	// ResetCredits is the banked-reset state (Codex and Claude only).
	ResetCredits *ResetCredits `json:"-"`
}

// failureKind sorts a failed usage read by what can clear it. Each failure
// is classified once, where it is built; the zero value is a read that
// failed nothing.
type failureKind string

const (
	// failurePermanent needs a Re-login or a change on the provider's side:
	// rejected credentials, other 4xx answers, failed token refreshes that
	// got an answer, and answers without quota windows.
	failurePermanent failureKind = "permanent"
	// failureLocal was decided without a request (missing or expired stored
	// token). It reserves no Polling allowance, so a token renewed seconds
	// later is read at once.
	failureLocal failureKind = "local"
	// failureUnreachable is Unreachable: it reserves no Polling allowance,
	// and the tracker retries it on a short backoff.
	failureUnreachable failureKind = "unreachable"
	// failureTransient was sent but got no usable answer: a timeout, a
	// dropped connection, or HTTP 5xx. The tracker retries it once the
	// Polling allowance has passed.
	failureTransient failureKind = "transient"
	// failureRateLimited is HTTP 429. It starts a Rate-limit backoff, after
	// which the tracker retries it. A good sample carries it when a side
	// request (Codex banked resets, the Meta probe) was refused.
	failureRateLimited failureKind = "rateLimited"
)

// clearsWithTime reports whether waiting and asking again can clear the
// failure.
func (f failureKind) clearsWithTime() bool {
	return f == failureUnreachable || f == failureTransient || f == failureRateLimited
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
		failure:      failurePermanent,
	}
}

// localFailure is failedAccount for checks that never leave the machine.
func localFailure(account auth.Account, message string) AccountUsage {
	usage := failedAccount(account, message)
	usage.failure = failureLocal
	return usage
}

// requestFailure is failedAccount for an error from sending a request.
func requestFailure(account auth.Account, err error) AccountUsage {
	usage := failedAccount(account, errText(err))
	usage.failure = transportFailure(err)
	return usage
}

// transportFailure classifies an error from sending a request. Errors the
// HTTP client did not raise, such as a refused token refresh, are permanent.
func transportFailure(err error) failureKind {
	var urlErr *url.Error
	switch {
	case unreachable(err):
		return failureUnreachable
	case errors.As(err, &urlErr):
		return failureTransient
	}
	return failurePermanent
}

func failedResponse(account auth.Account, message string, status int, header http.Header) AccountUsage {
	usage := failedAccount(account, message)
	switch {
	case status == http.StatusTooManyRequests:
		usage.failure = failureRateLimited
	case status >= 500:
		usage.failure = failureTransient
	}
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
