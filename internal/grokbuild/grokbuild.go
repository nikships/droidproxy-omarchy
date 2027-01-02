// Package grokbuild is the Grok Build sign-in, which reaches Grok 5 through
// the official Grok Build SDK. The SDK runs in a local Node gateway
// (grok-build-gateway.mjs) that owns the sign-in and writes
// ~/.droidproxy/grok-build/auth.json. The sign-in and the gateway exist only
// while the Beta switch is on.
package grokbuild

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/logx"
	"github.com/nikships/droidproxy-omarchy/internal/prefs"
)

const (
	// Grok5ModelID is Grok 5 Beta, which only this sign-in serves.
	Grok5ModelID = "grok-5-beta"
	ScriptName   = "grok-build-gateway.mjs"

	MissingNodeMessage = "Grok Build sign-in needs Node.js 22.13 or newer. Install Node.js and try again."
	BetaOffMessage     = "Turn on Beta in DroidProxy settings and sign in with Grok Build to use Grok 5."
	signedOutMessage   = "Sign in with Grok Build in DroidProxy settings to use Grok 5."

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

// ActiveAccount is LoadAccount while the Beta switch is on. Turning Beta off
// hides the sign-in and keeps its file.
func ActiveAccount(dir string) *Account {
	if !prefs.BetaFlag() {
		return nil
	}
	return LoadAccount(dir)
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

// Route says where a Grok request goes. The zero value is the legacy route.
type Route struct {
	Gateway bool
	// Refusal is the reason a Grok 5 request can't be served.
	Refusal string
}

// RouteFor picks the route for model. Grok 5 only exists on the gateway.
// Other Grok chat models keep the legacy route while a legacy sign-in
// exists. Grok Imagine stays on api.x.ai.
func RouteFor(model string, beta bool, account *Account, hasLegacy func() bool) Route {
	if !strings.HasPrefix(model, "grok-") || strings.HasPrefix(model, "grok-imagine") {
		return Route{}
	}
	connected := beta && account != nil && !account.Disabled
	if strings.HasPrefix(model, "grok-5") {
		switch {
		case connected:
			return Route{Gateway: true}
		case beta:
			return Route{Refusal: signedOutMessage}
		}
		return Route{Refusal: BetaOffMessage}
	}
	return Route{Gateway: connected && !hasLegacy()}
}

// InferencePath returns the gateway path for a normalized client path,
// without its query. Requests carry the gateway token, so only the two
// inference paths pass and a client can't reach the control routes.
func InferencePath(normalized string) (string, bool) {
	path, _, _ := strings.Cut(normalized, "?")
	return path, path == "/v1/responses" || path == "/v1/chat/completions"
}

// ErrorBody is the OpenAI-shaped error the gateway also answers with.
func ErrorBody(message, kind, code string) []byte {
	type detail struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}
	body, _ := json.Marshal(map[string]detail{"error": {message, kind, code}})
	return body
}

// UnavailableBody is the error answered when the gateway can't start.
func UnavailableBody(message string) []byte {
	return ErrorBody(message, "server_error", "grok_build_unavailable")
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
