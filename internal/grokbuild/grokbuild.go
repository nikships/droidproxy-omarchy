// Package grokbuild is the Grok Build sign-in, which reaches Grok 5 through
// the official Grok Build SDK. The SDK runs in a local Node gateway
// (grok-build-gateway.mjs) that owns the sign-in and writes
// ~/.droidproxy/grok-build/auth.json.
package grokbuild

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/auth"
	"github.com/nikships/droidproxy-omarchy/internal/logx"
)

const (
	AccountID  = auth.GrokBuildAccountID
	ScriptName = "grok-build-gateway.mjs"

	MissingNodeMessage = "Grok Build sign-in needs Node.js 22.13 or newer. Install Node.js and try again."

	startFailedMessage = "The Grok Build connection didn't start. See ~/.droidproxy/grok-build/gateway.log."
	unexpectedMessage  = "The Grok Build connection gave an unexpected answer."
	loginFailedMessage = "The Grok Build sign-in failed."
)

// Failure is an error whose text is meant for the user.
type Failure struct{ Message string }

func (f *Failure) Error() string { return f.Message }

// Account is the stored sign-in without its API key, which only the gateway
// uses.
type Account struct {
	Email     string
	Expires   *time.Time
	Disabled  bool
	CreatedAt time.Time
}

// AuthPath is the credential file the gateway writes.
func AuthPath(dir string) string { return filepath.Join(dir, "auth.json") }

func readAuth(dir string) map[string]json.RawMessage {
	data, err := os.ReadFile(AuthPath(dir))
	if err != nil {
		return nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil || stringOf(obj["apiKey"]) == "" {
		return nil
	}
	return obj
}

func stringOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func dateOf(raw json.RawMessage) *time.Time {
	var ms float64
	if json.Unmarshal(raw, &ms) != nil || ms <= 0 {
		return nil
	}
	t := time.UnixMilli(int64(ms))
	return &t
}

// LoadAccount returns the stored sign-in, or nil when there is none.
func LoadAccount(dir string) *Account {
	obj := readAuth(dir)
	if obj == nil {
		return nil
	}
	a := &Account{Email: stringOf(obj["email"]), Expires: dateOf(obj["expiresAtMs"])}
	_ = json.Unmarshal(obj["disabled"], &a.Disabled)
	if created := dateOf(obj["createdAtMs"]); created != nil {
		a.CreatedAt = *created
	}
	return a
}

// SetDisabled writes the disabled flag and keeps every other field.
func SetDisabled(dir string, disabled bool) bool {
	obj := readAuth(dir)
	if obj == nil {
		return false
	}
	obj["disabled"], _ = json.Marshal(disabled)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		logx.Logf("[GrokBuild] Couldn't update the sign-in: %v", err)
		return false
	}
	if err := writePrivate(AuthPath(dir), bytes.TrimSpace(buf.Bytes())); err != nil {
		logx.Logf("[GrokBuild] Couldn't update the sign-in: %v", err)
		return false
	}
	return true
}

// RemoveAccount deletes the stored sign-in.
func RemoveAccount(dir string) bool {
	if err := os.Remove(AuthPath(dir)); err != nil {
		logx.Logf("[GrokBuild] Couldn't remove the sign-in: %v", err)
		return false
	}
	return true
}

// writePrivate replaces path atomically with an owner-only file.
func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, 0o600)
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}

// Label is the account's display name.
func Label(email string) string { return auth.GrokBuildLabel(email) }

// Serves reports whether a request for model goes to the gateway. Grok 5
// always takes this route. Other Grok chat models keep the legacy route while
// a legacy sign-in exists. Grok Imagine stays on api.x.ai.
func Serves(model string, account *Account, hasLegacy func() bool) bool {
	if !strings.HasPrefix(model, "grok-") || strings.HasPrefix(model, "grok-imagine") || account == nil || account.Disabled {
		return false
	}
	return strings.HasPrefix(model, "grok-5") || !hasLegacy()
}

// UnavailableBody is the error answered when the gateway can't start.
func UnavailableBody(message string) []byte {
	type detail struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}
	body, _ := json.Marshal(map[string]detail{"error": {message, "server_error", "grok_build_unavailable"}})
	return body
}

// Endpoint is a running gateway.
type Endpoint struct {
	Port  int
	Token string
}

// LoginStatus is the gateway's answer on /control/login.
type LoginStatus struct {
	State string
	URL   string
	Error string
	Email string
}

func parsePort(data []byte, pid int) (int, bool) {
	var info struct {
		Port int `json:"port"`
		PID  int `json:"pid"`
	}
	if json.Unmarshal(data, &info) != nil || info.PID != pid || info.Port <= 0 || info.Port > 65535 {
		return 0, false
	}
	return info.Port, true
}

func parseLoginStatus(data []byte) (LoginStatus, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil {
		return LoginStatus{}, false
	}
	var state string
	if raw := obj["state"]; len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &state) != nil {
		return LoginStatus{}, false
	}
	status := LoginStatus{State: state, Error: stringOf(obj["error"]), Email: stringOf(obj["email"])}
	if link := stringOf(obj["url"]); link != "" {
		if u, err := url.Parse(link); err == nil && u.Scheme == "https" && u.Host != "" {
			status.URL = link
		}
	}
	return status, true
}
