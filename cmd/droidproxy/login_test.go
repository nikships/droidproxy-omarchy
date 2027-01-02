package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/control"
)

func TestParseLoginArgs(t *testing.T) {
	for _, c := range []struct {
		args     []string
		provider string
		legacy   bool
		bad      bool
	}{
		{args: []string{"grok"}, provider: "grok"},
		{args: []string{"grok", "--legacy"}, provider: "grok", legacy: true},
		{args: []string{"--legacy", "grok"}, provider: "grok", legacy: true},
		{args: []string{"claude"}, provider: "claude"},
		{args: []string{"claude", "--legacy"}, bad: true},
		{args: []string{"grok", "extra"}, bad: true},
		{bad: true},
	} {
		provider, legacy, err := parseLoginArgs(c.args)
		if (err != nil) != c.bad || provider != c.provider || legacy != c.legacy {
			t.Errorf("%v -> %q %v %v", c.args, provider, legacy, err)
		}
	}
}

type fakeLoginDaemon struct {
	mu     sync.Mutex
	srv    *control.Server
	state  control.GrokState
	beta   bool
	calls  []string
	onCall func(method string) control.CallResult
}

func (f *fakeLoginDaemon) State() control.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return control.State{Grok: f.state, Settings: control.Settings{Beta: f.beta}}
}

func (f *fakeLoginDaemon) set(g control.GrokState) {
	f.mu.Lock()
	f.state = g
	f.mu.Unlock()
	f.srv.NotifyStateChanged()
}

func (f *fakeLoginDaemon) Call(_ context.Context, method string, params json.RawMessage) control.CallResult {
	f.mu.Lock()
	f.calls = append(f.calls, method+" "+string(params))
	f.mu.Unlock()
	if f.onCall != nil {
		return f.onCall(method)
	}
	return control.OK("")
}

func startLoginDaemon(t *testing.T) (*fakeLoginDaemon, *control.Client, *bytes.Buffer) {
	t.Helper()
	dir, err := os.MkdirTemp("", "dp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "c.sock")
	t.Setenv("DROIDPROXY_SOCKET", sock)
	f := &fakeLoginDaemon{beta: true}
	f.srv = control.NewServer(f)
	if err := f.srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	go f.srv.Serve()
	t.Cleanup(func() { _ = f.srv.Close() })
	buf := &bytes.Buffer{}
	old := stdout
	stdout = buf
	t.Cleanup(func() { stdout = old })
	return f, control.NewClient(sock), buf
}

var waitingLogin = control.GrokState{Authenticating: true, Method: control.GrokMethodBuild, VerificationURL: "https://example.test/login"}

func TestLoginLegacyFlag(t *testing.T) {
	f, _, _ := startLoginDaemon(t)
	if err := cmdLogin([]string{"grok", "--legacy"}); err != nil {
		t.Fatal(err)
	}
	if err := cmdLogin([]string{"claude"}); err != nil {
		t.Fatal(err)
	}
	want := `provider.connect {"method":"legacy","provider":"grok"}|provider.connect {"provider":"claude"}`
	if got := strings.Join(f.calls, "|"); got != want {
		t.Fatalf("calls = %s", got)
	}
}

func TestLoginGrokWithBetaOff(t *testing.T) {
	f, _, out := startLoginDaemon(t)
	f.mu.Lock()
	f.beta = false
	f.mu.Unlock()
	if err := cmdLogin([]string{"grok"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := strings.Join(f.calls, "|"); got != `provider.connect {"provider":"grok"}` || out.Len() != 0 {
		t.Fatalf("calls = %s, output = %q", got, out)
	}
}

func TestLoginGrokBuild(t *testing.T) {
	f, _, out := startLoginDaemon(t)
	f.onCall = func(string) control.CallResult {
		f.set(waitingLogin)
		go func() {
			time.Sleep(100 * time.Millisecond)
			f.set(control.GrokState{})
			time.Sleep(200 * time.Millisecond)
			f.srv.PostMessage("t", "Grok Build connected as a@b.c.", control.LevelInfo)
		}()
		return control.OK("")
	}
	if err := cmdLogin([]string{"grok"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Preparing Grok Build sign-in…", "https://example.test/login", "Grok Build connected as a@b.c."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
}

func TestLoginGrokBuildFailures(t *testing.T) {
	f, client, _ := startLoginDaemon(t)
	f.onCall = func(string) control.CallResult { return control.Fail("no node") }
	if err := followGrokBuildLogin(context.Background(), client); err == nil || err.Error() != "no node" {
		t.Fatalf("err = %v", err)
	}

	f.onCall = func(string) control.CallResult {
		f.set(waitingLogin)
		go func() {
			time.Sleep(50 * time.Millisecond)
			f.set(control.GrokState{LastError: "denied"})
		}()
		return control.OK("")
	}
	if err := followGrokBuildLogin(context.Background(), client); err == nil || err.Error() != "denied" {
		t.Fatalf("err = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	f.onCall = func(method string) control.CallResult {
		if method == "provider.connect" {
			f.set(waitingLogin)
			time.AfterFunc(50*time.Millisecond, cancel)
		}
		return control.OK("")
	}
	if err := followGrokBuildLogin(ctx, client); err == nil {
		t.Fatal("expected cancellation")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if last := f.calls[len(f.calls)-1]; !strings.HasPrefix(last, "provider.cancelAuth") {
		t.Fatalf("last call = %s", last)
	}
}
