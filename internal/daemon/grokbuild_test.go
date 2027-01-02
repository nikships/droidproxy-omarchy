package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/control"
	"github.com/nikships/droidproxy-omarchy/internal/grok"
	"github.com/nikships/droidproxy-omarchy/internal/grokbuild"
	"github.com/nikships/droidproxy-omarchy/internal/paths"
)

const grokBuildURL = "https://example.test/login"

type fakeGrokBuild struct {
	mu       sync.Mutex
	status   map[string]string
	initial  map[string]string
	startErr error
	cancels  int
	opened   []string
	messages []control.Event
}

func (f *fakeGrokBuild) set(status map[string]string) {
	f.mu.Lock()
	f.status = status
	f.mu.Unlock()
}

func (f *fakeGrokBuild) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "POST /control/login":
		f.status = f.initial
	case "POST /control/login/cancel":
		f.cancels++
		f.status = map[string]string{"state": "idle"}
	}
	_ = json.NewEncoder(w).Encode(f.status)
}

func (f *fakeGrokBuild) snapshot() (cancels int, opened []string, messages []control.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancels, append([]string(nil), f.opened...), append([]control.Event(nil), f.messages...)
}

func writeGrokBuildAuth(t *testing.T, expires any) {
	t.Helper()
	dir := paths.GrokBuildDataDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Error(err)
	}
	data, _ := json.Marshal(map[string]any{"version": 1, "apiKey": "secret", "email": "dev@example.test", "expiresAtMs": expires, "createdAtMs": 1000})
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), data, 0o600); err != nil {
		t.Error(err)
	}
}

func startGrokBuildDaemon(t *testing.T) (*control.Client, *Daemon, *fakeGrokBuild) {
	t.Helper()
	f := &fakeGrokBuild{initial: map[string]string{"state": "waiting", "url": grokBuildURL}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	port := srv.Listener.Addr().(*net.TCPAddr).Port

	oldFactory, oldOpen, oldApp, oldWait := grokBuildFactory, openGrokBuildURL, appOpensSignIn, grokBuildEarlyWait
	// Every sign-in here settles quickly; a long limit keeps a busy machine
	// from turning an expected early answer into a late one.
	grokBuildEarlyWait = 30 * time.Second
	grokBuildFactory = func() *grokbuild.Gateway {
		g := grokbuild.NewGateway("")
		g.PollInterval = 10 * time.Millisecond
		g.External = func() (grokbuild.Endpoint, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return grokbuild.Endpoint{Port: port, Token: "t"}, f.startErr
		}
		return g
	}
	openGrokBuildURL = func(url string) error {
		f.mu.Lock()
		f.opened = append(f.opened, url)
		f.mu.Unlock()
		return nil
	}
	appOpensSignIn = false
	t.Cleanup(func() {
		grokBuildFactory, openGrokBuildURL, appOpensSignIn, grokBuildEarlyWait = oldFactory, oldOpen, oldApp, oldWait
	})

	client, d, _ := startUsageDaemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan struct{})
	var once sync.Once
	go func() {
		_ = client.Watch(ctx, func(ev control.Event) {
			once.Do(func() { close(ready) })
			if ev.Type == control.EventMessage {
				f.mu.Lock()
				f.messages = append(f.messages, ev)
				f.mu.Unlock()
			}
		})
	}()
	<-ready
	return client, d, f
}

func grokProvider(st control.State) control.ProviderState {
	for _, p := range st.Providers {
		if p.ID == "grok" {
			return p
		}
	}
	return control.ProviderState{}
}

func waitMessage(t *testing.T, f *fakeGrokBuild, body, level string) {
	t.Helper()
	waitFor(t, 5*time.Second, func() bool {
		_, _, messages := f.snapshot()
		for _, m := range messages {
			if m.Body == body && m.Level == level {
				return true
			}
		}
		return false
	}, "message "+body)
}

func TestGrokBuildSignIn(t *testing.T) {
	client, _, f := startGrokBuildDaemon(t)
	f.initial = map[string]string{"state": "starting"}

	done := make(chan control.CallResult, 1)
	go func() {
		res, _ := client.Call(context.Background(), "provider.connect", map[string]any{"provider": "grok"})
		done <- res
	}()
	st := stateWhen(t, client, 5*time.Second, func(s control.State) bool { return s.Grok.Authenticating }, "sign-in to start")
	if st.Grok.Method != "grok-build" || st.Grok.VerificationURL != "" || !grokProvider(st).Authenticating {
		t.Fatalf("preparing state = %+v", st.Grok)
	}
	if help := grokProvider(st).Help; help != "Sign in with Grok Build to use Grok 5 Beta, Grok 4.7, and Grok 4.7 Fast with your Grok subscription." {
		t.Fatalf("help = %q", help)
	}

	// The state changes before the gateway hears of the sign-in, and a POST
	// arriving later would overwrite the next status.
	waitFor(t, 5*time.Second, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.status != nil
	}, "gateway login")
	f.set(map[string]string{"state": "waiting", "url": grokBuildURL})
	if res := <-done; !res.OK {
		t.Fatalf("connect = %+v", res)
	}
	st = stateWhen(t, client, 5*time.Second, func(s control.State) bool { return s.Grok.VerificationURL != "" }, "sign-in url")
	// The Windows app reads exactly these fields.
	if st.Grok.VerificationURL != grokBuildURL || st.Grok.UserCode != "" || !grokProvider(st).Authenticating {
		t.Fatalf("waiting state = %+v", st.Grok)
	}
	time.Sleep(50 * time.Millisecond)
	if _, opened, _ := f.snapshot(); len(opened) != 1 || opened[0] != grokBuildURL {
		t.Fatalf("opened = %v", opened)
	}

	writeGrokBuildAuth(t, nil)
	f.set(map[string]string{"state": "done", "email": "dev@example.test"})
	waitMessage(t, f, "Grok Build connected as dev@example.test. Select DroidProxy: Grok 5 Beta in Droid with /model.", control.LevelInfo)
	st = stateWhen(t, client, 5*time.Second, func(s control.State) bool { return !s.Grok.Authenticating }, "sign-in to end")
	p := grokProvider(st)
	want := control.AccountState{ID: "grok-build", DisplayName: "dev@example.test · Grok Build", Email: "dev@example.test"}
	if p.Authenticating || len(p.Accounts) != 1 || p.Accounts[0] != want || st.Grok != (control.GrokState{}) {
		t.Fatalf("after sign-in: %+v %+v", p, st.Grok)
	}
	if len(st.Usage.Accounts) != 0 {
		t.Fatalf("usage = %+v", st.Usage.Accounts)
	}
}

func TestGrokBuildCancelAndErrors(t *testing.T) {
	client, _, f := startGrokBuildDaemon(t)
	connect := map[string]any{"provider": "grok"}

	if res := callOK(t, client, "provider.connect", connect); !res.OK {
		t.Fatalf("connect = %+v", res)
	}
	if res := callOK(t, client, "provider.cancelAuth", connect); !res.OK {
		t.Fatalf("cancel = %+v", res)
	}
	st, _ := client.State()
	if st.Grok != (control.GrokState{}) || grokProvider(st).Authenticating {
		t.Fatalf("after cancel = %+v", st.Grok)
	}
	waitFor(t, 5*time.Second, func() bool { c, _, _ := f.snapshot(); return c == 1 }, "gateway cancel")

	if res := callOK(t, client, "provider.connect", connect); !res.OK {
		t.Fatalf("connect = %+v", res)
	}
	f.set(map[string]string{"state": "error", "error": "denied"})
	waitMessage(t, f, "denied", control.LevelError)
	st, _ = client.State()
	if st.Grok.LastError != "denied" || st.Grok.Authenticating {
		t.Fatalf("after error = %+v", st.Grok)
	}

	f.mu.Lock()
	f.startErr = &grokbuild.Failure{Message: grokbuild.MissingNodeMessage}
	f.mu.Unlock()
	if res := callOK(t, client, "provider.connect", connect); res.OK || res.Error != grokbuild.MissingNodeMessage {
		t.Fatalf("connect without node = %+v", res)
	}
	if res := callOK(t, client, "provider.connect", map[string]any{"provider": "grok", "method": "nope"}); res.OK {
		t.Fatal("accepted an unknown method")
	}
}

func TestGrokLegacySignIn(t *testing.T) {
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/code" {
			fmt.Fprint(w, `{"device_code":"dc","user_code":"ABCD-EFGH","verification_uri_complete":"https://example.test/device","interval":5,"expires_in":900}`)
			return
		}
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":"authorization_pending"}`)
	}))
	t.Cleanup(legacy.Close)
	oldCode, oldToken, oldOpen := grok.DeviceCodeURL, grok.TokenURL, grok.OpenBrowser
	grok.DeviceCodeURL, grok.TokenURL = legacy.URL+"/code", legacy.URL+"/token"
	grok.OpenBrowser = func(string) error { return nil }
	t.Cleanup(func() { grok.DeviceCodeURL, grok.TokenURL, grok.OpenBrowser = oldCode, oldToken, oldOpen })

	client, _, f := startGrokBuildDaemon(t)
	if res := callOK(t, client, "provider.connect", map[string]any{"provider": "grok"}); !res.OK {
		t.Fatalf("connect = %+v", res)
	}
	if res := callOK(t, client, "provider.connect", map[string]any{"provider": "grok", "method": "legacy"}); !res.OK {
		t.Fatalf("legacy connect = %+v", res)
	}
	st := stateWhen(t, client, 5*time.Second, func(s control.State) bool { return s.Grok.UserCode != "" }, "legacy code")
	if st.Grok.Method != "legacy" || st.Grok.UserCode != "ABCD-EFGH" || st.Grok.VerificationURL != "https://example.test/device" {
		t.Fatalf("legacy state = %+v", st.Grok)
	}
	waitFor(t, 5*time.Second, func() bool { c, _, _ := f.snapshot(); return c == 1 }, "replaced sign-in to cancel")

	// The replaced legacy flow's completion must not clear the new sign-in.
	if res := callOK(t, client, "provider.connect", map[string]any{"provider": "grok"}); !res.OK {
		t.Fatalf("connect = %+v", res)
	}
	time.Sleep(100 * time.Millisecond)
	st, _ = client.State()
	if st.Grok.Method != "grok-build" || st.Grok.VerificationURL != grokBuildURL || st.Grok.UserCode != "" || !grokProvider(st).Authenticating {
		t.Fatalf("state after switching back = %+v", st.Grok)
	}
}

func TestGrokBuildAccountActions(t *testing.T) {
	client, d, _ := startGrokBuildDaemon(t)
	account := map[string]any{"provider": "grok", "accountId": "grok-build"}
	writeGrokBuildAuth(t, 1000)
	d.authMgr.CheckAuthStatus()
	st, _ := client.State()
	if a := grokProvider(st).Accounts; len(a) != 1 || !a[0].Expired {
		t.Fatalf("accounts = %+v", a)
	}

	writeGrokBuildAuth(t, nil)
	writeAuthFile(t, "grok-cli.json", map[string]any{
		"type": "grok-cli", "email": "dev@example.test", "access": "a", "refresh": "r", "expires": float64(time.Now().Add(time.Hour).UnixMilli()),
	})
	d.authMgr.CheckAuthStatus()
	st = stateWhen(t, client, 10*time.Second, func(s control.State) bool { return cardLoaded(s, "grok", "grok-cli.json") }, "legacy usage card")
	if a := grokProvider(st).Accounts; len(a) != 2 || a[0].ID != "grok-build" || len(st.Usage.Accounts) != 1 {
		t.Fatalf("accounts = %+v usage = %+v", a, st.Usage.Accounts)
	}

	if res := callOK(t, client, "account.toggleDisabled", account); !res.OK {
		t.Fatalf("toggle = %+v", res)
	}
	if a := grokbuild.LoadAccount(paths.GrokBuildDataDir()); a == nil || !a.Disabled || a.Email != "dev@example.test" {
		t.Fatalf("stored = %+v", a)
	}
	if res := callOK(t, client, "account.remove", account); !res.OK || res.Message == "" {
		t.Fatalf("remove = %+v", res)
	}
	if _, err := os.Stat(grokbuild.AuthPath(paths.GrokBuildDataDir())); !os.IsNotExist(err) {
		t.Fatalf("auth.json still there: %v", err)
	}
	st, _ = client.State()
	if a := grokProvider(st).Accounts; len(a) != 1 || a[0].ID != "grok-cli.json" {
		t.Fatalf("accounts after remove = %+v", a)
	}
}

func TestGrokBuildLeavesBrowserToWindowsApp(t *testing.T) {
	client, d, f := startGrokBuildDaemon(t)
	appOpensSignIn = true

	// Only the CLI is watching, so the daemon opens the page.
	callOK(t, client, "provider.connect", map[string]any{"provider": "grok"})
	waitFor(t, 5*time.Second, func() bool { _, o, _ := f.snapshot(); return len(o) == 1 }, "browser")

	conn, err := net.Dial("unix", client.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "GET /v1/events HTTP/1.1\r\nHost: droidproxy\r\n\r\n")
	waitFor(t, 5*time.Second, d.server.HasExternalSubscriber, "app subscriber")
	callOK(t, client, "provider.connect", map[string]any{"provider": "grok"})
	time.Sleep(50 * time.Millisecond)
	if _, o, _ := f.snapshot(); len(o) != 1 {
		t.Fatalf("daemon also opened the page: %v", o)
	}
	st, _ := client.State()
	if st.Grok.VerificationURL != grokBuildURL {
		t.Fatalf("state = %+v", st.Grok)
	}
}

func TestShutdownClosesGrokBuild(t *testing.T) {
	_, d, _ := startGrokBuildDaemon(t)
	d.cancel()
	waitFor(t, 10*time.Second, func() bool {
		_, err := d.grokBuild.EnsureRunning(context.Background())
		return err != nil
	}, "gateway to close")
}
