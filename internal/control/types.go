// Package control implements the daemon's local control API: HTTP/1.1 over a
// Unix socket, used by the Omarchy shell plugin (through `droidproxy ctl`),
// the CLI, and scripts. docs/control-api.md is the contract.
package control

import (
	"encoding/json"
)

// State is the full snapshot served by GET /v1/state and carried by "state"
// events. Every key is always present; slices encode as [] (never null).
type State struct {
	App       AppInfo         `json:"app"`
	Server    ServerState     `json:"server"`
	Settings  Settings        `json:"settings"`
	Paths     PathsInfo       `json:"paths"`
	Factory   FactoryState    `json:"factory"`
	Providers []ProviderState `json:"providers"`
	Copilot   CopilotState    `json:"copilot"`
	Meta      MetaState       `json:"meta"`
	Grok      GrokState       `json:"grok"`
	Usage     UsageState      `json:"usage"`
	Update    UpdateState     `json:"update"`
}

type AppInfo struct {
	Name               string `json:"name"`
	Version            string `json:"version"`
	Commit             string `json:"commit"`
	RepoURL            string `json:"repoUrl"`
	IssuesURL          string `json:"issuesUrl"`
	CLIProxyAPIURL     string `json:"cliProxyApiUrl"`
	CLIProxyAPIVersion string `json:"cliProxyApiVersion"`
}

type ServerState struct {
	Running      bool   `json:"running"`
	Starting     bool   `json:"starting"`
	ProxyPort    int    `json:"proxyPort"`
	BackendPort  int    `json:"backendPort"`
	URL          string `json:"url"`
	DashboardURL string `json:"dashboardUrl"`
	LastError    string `json:"lastError"`
}

type Settings struct {
	LaunchAtLogin             bool   `json:"launchAtLogin"`
	AllowRemote               bool   `json:"allowRemote"`
	SecretKey                 string `json:"secretKey"`
	BindAddress               string `json:"bindAddress"`
	Beta                      bool   `json:"beta"`
	VerboseLogging            bool   `json:"verboseLogging"`
	SequentialAccountFailover bool   `json:"sequentialAccountFailover"`
	GPT6AstraFastMode         bool   `json:"gpt6AstraFastMode"`
	GPT61SolFastMode          bool   `json:"gpt61SolFastMode"`
	GPT61TerraFastMode        bool   `json:"gpt61TerraFastMode"`
	GPT6LunaFastMode          bool   `json:"gpt6LunaFastMode"`
	MetaContributorMode       bool   `json:"metaContributorMode"`
	WindowPrimerEnabledClaude bool   `json:"windowPrimerEnabled.claude"`
	WindowPrimerMinutesClaude int    `json:"windowPrimerMinutes.claude"`
	WindowPrimerEnabledCodex  bool   `json:"windowPrimerEnabled.codex"`
	WindowPrimerMinutesCodex  int    `json:"windowPrimerMinutes.codex"`
	WindowPrimerEnabledMeta   bool   `json:"windowPrimerEnabled.meta"`
	WindowPrimerMinutesMeta   int    `json:"windowPrimerMinutes.meta"`
	AutoCheckUpdates          bool   `json:"autoCheckUpdates"`
	AutoInstallUpdates        bool   `json:"autoInstallUpdates"`
	RequestJournal            bool   `json:"requestJournal"`
}

type PathsInfo struct {
	AuthDir         string `json:"authDir"`
	LogsDir         string `json:"logsDir"`
	FactorySettings string `json:"factorySettings"`
	DebugLog        string `json:"debugLog"`
}

type FactoryState struct {
	ModelsInstalled bool `json:"modelsInstalled"`
}

// Provider kinds.
const (
	KindStandard = "standard"
	KindCopilot  = "copilot"
	KindMeta     = "meta"
	KindJunie    = "junie"
	KindGrok     = "grok"
)

type ProviderState struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Icon    string `json:"icon"`
	Color   string `json:"color"`
	Kind    string `json:"kind"`
	Enabled bool   `json:"enabled"`
	// PrimerApplies is false only when every account's usage payload states
	// the plan has no short (5-hour) window, so Auto-start daily is moot.
	PrimerApplies  bool           `json:"primerApplies"`
	Authenticating bool           `json:"authenticating"`
	Help           string         `json:"help"`
	Accounts       []AccountState `json:"accounts"`
	Models         []ModelState   `json:"models"`
}

// ModelState is one catalog model row: desired state (Enabled) and whether
// its DroidProxy entry is currently written to the Factory config.
type ModelState struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"displayName"`
	Enabled     bool   `json:"enabled"`
	Installed   bool   `json:"installed"`
}

type AccountState struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email"`
	Expired     bool   `json:"expired"`
	Disabled    bool   `json:"disabled"`
}

// Copilot gateway states.
const (
	GatewayIdle     = "idle"
	GatewayStarting = "starting"
	GatewayRunning  = "running"
	GatewayFailed   = "failed"
)

type CopilotState struct {
	Enabled         bool           `json:"enabled"`
	HasCredentials  bool           `json:"hasCredentials"`
	Authenticating  bool           `json:"authenticating"`
	DeviceCode      string         `json:"deviceCode"`
	VerificationURL string         `json:"verificationUrl"`
	GatewayState    string         `json:"gatewayState"`
	GatewayFailure  string         `json:"gatewayFailure"`
	Port            int            `json:"port"`
	AvailableModels []CopilotModel `json:"availableModels"`
	SelectedModels  []string       `json:"selectedModels"`
	MaxSelected     int            `json:"maxSelected"`
}

type CopilotModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type MetaState struct {
	Authenticating  bool   `json:"authenticating"`
	DeviceCode      string `json:"deviceCode"`
	VerificationURL string `json:"verificationUrl"`
	LastError       string `json:"lastError"`
}

// Grok sign-in methods, for GrokState.Method and provider.connect's method.
const (
	GrokMethodBuild  = "grok-build"
	GrokMethodLegacy = "legacy"
)

// GrokState describes the Grok sign-in in progress. The Grok Build sign-in
// has no UserCode; VerificationURL is its browser page. The Windows app opens
// that page itself, so it must stay in this field.
type GrokState struct {
	Authenticating  bool   `json:"authenticating"`
	UserCode        string `json:"userCode"`
	VerificationURL string `json:"verificationUrl"`
	// Method is "grok-build" or "legacy" while signing in with Beta on, else "".
	Method string `json:"method"`
	// LastError is why the last Grok Build sign-in failed, until the next one.
	LastError string `json:"lastError"`
}

type UsageState struct {
	Visible    bool           `json:"visible"`
	Refreshing bool           `json:"refreshing"`
	Accounts   []UsageAccount `json:"accounts"`
}

type UsageAccount struct {
	// ID is the account id (auth file name, or Meta account id).
	ID           string        `json:"id"`
	Provider     string        `json:"provider"`
	ProviderName string        `json:"providerName"`
	Email        string        `json:"email"`
	Loading      bool          `json:"loading"`
	Error        string        `json:"error"`
	Windows      []UsageWindow `json:"windows"`
	// UpdatedAt is the last successful fetch (RFC 3339), or "" when never
	// fetched. Meta cards carry the last-observed time instead ("as of").
	UpdatedAt string `json:"updatedAt"`
	// ResetCredits is present when the account holds banked usage resets.
	ResetCredits *UsageResetCredits `json:"resetCredits,omitempty"`
}

// UsageResetCredits is the banked-reset summary shown next to a quota
// gauge. The credit id itself never leaves the daemon.
type UsageResetCredits struct {
	AvailableCount int    `json:"availableCount"`
	NextExpiresAt  string `json:"nextExpiresAt,omitempty"`
}

type UsageWindow struct {
	Title string `json:"title"`
	// RemainingPercent is nil when the provider gave no reading, so a real
	// 0% (exhausted) stays distinct from unknown. HasRemaining keeps its
	// Mac meaning: some quota is actually left (> 0).
	RemainingPercent *float64 `json:"remainingPercent,omitempty"`
	HasRemaining     bool     `json:"hasRemaining"`
	ResetText        string   `json:"resetText"`
}

// Update states.
const (
	UpdateIdle        = "idle"
	UpdateChecking    = "checking"
	UpdateUpToDate    = "upToDate"
	UpdateAvailable   = "available"
	UpdateDownloading = "downloading"
	UpdateInstalling  = "installing"
	UpdateError       = "error"
)

type UpdateState struct {
	State          string  `json:"state"`
	CurrentVersion string  `json:"currentVersion"`
	LatestVersion  string  `json:"latestVersion"`
	Notes          string  `json:"notes"`
	ReleaseURL     string  `json:"releaseUrl"`
	Error          string  `json:"error"`
	LastChecked    string  `json:"lastChecked"`
	Progress       float64 `json:"progress"`
}

// Normalized returns a copy of s whose slices (including nested ones) are
// non-nil, so they encode as [] instead of null. The receiver is not mutated,
// which keeps it safe to call on snapshots shared between goroutines.
func (s State) Normalized() State {
	if s.Providers == nil {
		s.Providers = []ProviderState{}
	} else {
		ps := make([]ProviderState, len(s.Providers))
		copy(ps, s.Providers)
		for i := range ps {
			if ps[i].Accounts == nil {
				ps[i].Accounts = []AccountState{}
			}
		}
		s.Providers = ps
	}
	if s.Copilot.AvailableModels == nil {
		s.Copilot.AvailableModels = []CopilotModel{}
	}
	if s.Copilot.SelectedModels == nil {
		s.Copilot.SelectedModels = []string{}
	}
	if s.Usage.Accounts == nil {
		s.Usage.Accounts = []UsageAccount{}
	} else {
		as := make([]UsageAccount, len(s.Usage.Accounts))
		copy(as, s.Usage.Accounts)
		for i := range as {
			if as[i].Windows == nil {
				as[i].Windows = []UsageWindow{}
			}
		}
		s.Usage.Accounts = as
	}
	if s.Update.State == "" {
		s.Update.State = UpdateIdle
	}
	return s
}

// MarshalJSON always encodes the normalized form.
func (s State) MarshalJSON() ([]byte, error) {
	type plain State
	return json.Marshal(plain(s.Normalized()))
}

// Event types.
const (
	EventState   = "state"
	EventMessage = "message"
	EventOffline = "offline"
)

// Message levels.
const (
	LevelInfo  = "info"
	LevelError = "error"
)

// Event is one NDJSON line of GET /v1/events.
type Event struct {
	Type  string
	State *State
	// Message fields.
	ID    string
	Title string
	Body  string
	Level string
}

type stateEventJSON struct {
	Type  string `json:"type"`
	State State  `json:"state"`
}

type messageEventJSON struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
	Level string `json:"level"`
}

type bareEventJSON struct {
	Type string `json:"type"`
}

// MarshalJSON emits exactly the keys documented for each event type.
func (e Event) MarshalJSON() ([]byte, error) {
	switch e.Type {
	case EventState:
		var st State
		if e.State != nil {
			st = *e.State
		}
		return json.Marshal(stateEventJSON{Type: e.Type, State: st})
	case EventMessage:
		level := e.Level
		if level == "" {
			level = LevelInfo
		}
		return json.Marshal(messageEventJSON{Type: e.Type, ID: e.ID, Title: e.Title, Body: e.Body, Level: level})
	default:
		return json.Marshal(bareEventJSON{Type: e.Type})
	}
}

// UnmarshalJSON accepts any event line.
func (e *Event) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type  string `json:"type"`
		State *State `json:"state"`
		ID    string `json:"id"`
		Title string `json:"title"`
		Body  string `json:"body"`
		Level string `json:"level"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*e = Event{Type: raw.Type, State: raw.State, ID: raw.ID, Title: raw.Title, Body: raw.Body, Level: raw.Level}
	return nil
}

// DefaultTitle is used by clients when a CallResult has no title.
const DefaultTitle = "DroidProxy"

// CallResult is the body of every POST /v1/call/<method> response.
type CallResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
	Title   string `json:"title,omitempty"`
}

// OK returns a successful result. An empty message means no dialog is needed.
func OK(message string) CallResult { return CallResult{OK: true, Message: message} }

// Fail returns a failed result carrying the user-facing error text.
func Fail(errText string) CallResult { return CallResult{OK: false, Error: errText} }

// WithTitle returns r with its dialog title set.
func (r CallResult) WithTitle(title string) CallResult {
	r.Title = title
	return r
}
