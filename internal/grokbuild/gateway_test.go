package grokbuild

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/prefs"
)

const helperEnv = "GROKBUILD_TEST_HELPER"

// TestMain turns the test binary into a fake gateway when it is started the
// way Gateway starts Node.
func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" && len(os.Args) == 4 && os.Args[2] == "--dir" {
		runFakeGateway(mode, os.Args[1], os.Args[3])
		return
	}
	config, err := os.MkdirTemp("", "grokbuild-config")
	if err != nil {
		panic(err)
	}
	os.Setenv("XDG_CONFIG_HOME", config)
	if err := prefs.Shared().Set(prefs.KeyBetaFlag, true); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(config)
	os.Exit(code)
}

type helperReport struct {
	Script, Token, Parent, Path, Cwd string
	PID                              int
}

func runFakeGateway(mode, script, dir string) {
	switch mode {
	case "exit":
		os.Exit(3)
	case "silent":
		time.Sleep(time.Minute)
		return
	}
	token := os.Getenv("DROIDPROXY_GATEWAY_TOKEN")
	cwd, _ := os.Getwd()
	report, _ := json.Marshal(helperReport{script, token, os.Getenv("DROIDPROXY_PARENT_PID"), os.Getenv("PATH"), cwd, os.Getpid()})
	_ = os.WriteFile(filepath.Join(dir, "report.json"), report, 0o600)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(4)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	info := fmt.Sprintf(`{"port":%d,"pid":%d}`, port, os.Getpid())
	_ = writePrivate(filepath.Join(dir, "gateway.json"), []byte(info))
	_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":{"message":"Unauthorized"}}`)
			return
		}
		fmt.Fprint(w, `{"state":"done","url":null,"error":null,"email":"dev@example.test"}`)
	}))
}

func helperGateway(t *testing.T, mode string) (*Gateway, *atomic.Int32) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(filepath.Join(t.TempDir(), "grok-build"))
	starts := &atomic.Int32{}
	g.FindNode = func() (string, bool) { starts.Add(1); return exe, true }
	g.Env = []string{helperEnv + "=" + mode, "GORACE=atexit_sleep_ms=0"}
	t.Cleanup(g.Close)
	return g, starts
}

func readReport(t *testing.T, g *Gateway) helperReport {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(g.Dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r helperReport
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestGatewayLifecycle(t *testing.T) {
	g, starts := helperGateway(t, "ok")
	if err := os.MkdirAll(g.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.Dir, "gateway.json"), []byte(`{"port":1,"pid":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	results := make([]Endpoint, 8)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e, err := g.EnsureRunning(context.Background())
			if err != nil {
				t.Error(err)
			}
			results[i] = e
		}()
	}
	wg.Wait()
	if starts.Load() != 1 {
		t.Fatalf("starts = %d", starts.Load())
	}
	for _, e := range results {
		if e != results[0] {
			t.Fatalf("endpoints differ: %v", results)
		}
	}

	r := readReport(t, g)
	exe, _ := os.Executable()
	if secret, err := hex.DecodeString(r.Token); err != nil || len(secret) != 32 || r.Token != results[0].Token {
		t.Fatalf("bad token %q", r.Token)
	}
	if r.Parent != strconv.Itoa(os.Getpid()) {
		t.Fatalf("parent = %s", r.Parent)
	}
	if !strings.HasPrefix(r.Path, filepath.Dir(exe)) {
		t.Fatalf("PATH = %s", r.Path)
	}
	if r.Script != filepath.Join(g.Dir, ScriptName) {
		t.Fatalf("script = %s", r.Script)
	}
	if script, _ := os.ReadFile(r.Script); !bytes.Equal(script, gatewayScript) || len(script) == 0 {
		t.Fatal("script was not written")
	}
	if info, _ := os.Stat(g.Dir); runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %o", info.Mode().Perm())
	}
	if email, err := g.SignIn(context.Background(), nil); err != nil || email != "dev@example.test" {
		t.Fatalf("SignIn = %q %v", email, err)
	}

	// A gateway that died is replaced.
	g.mu.Lock()
	first := g.child
	g.mu.Unlock()
	_ = first.cmd.Process.Kill()
	<-first.exited
	second, err := g.EnsureRunning(context.Background())
	if err != nil || second.Token == results[0].Token || starts.Load() != 2 {
		t.Fatalf("restart = %v %v (%d starts)", second, err, starts.Load())
	}

	// Removing the account stops the gateway.
	writeAuth(t, g.Dir, `{"apiKey":"k"}`)
	g.mu.Lock()
	running := g.child
	g.mu.Unlock()
	if !g.Remove() || running.alive() || LoadAccount(g.Dir) != nil {
		t.Fatal("Remove left the gateway or the account behind")
	}

	if _, err := g.EnsureRunning(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	running = g.child
	g.mu.Unlock()
	g.Close()
	if running.alive() {
		t.Fatal("gateway survived Close")
	}
	if _, err := g.EnsureRunning(context.Background()); err == nil {
		t.Fatal("gateway started after Close")
	}
}

func TestBetaOffHidesAccountAndRefusesStart(t *testing.T) {
	g, starts := helperGateway(t, "ok")
	if err := os.MkdirAll(g.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeAuth(t, g.Dir, `{"apiKey":"k","email":"a@b.c"}`)
	setBeta := func(on bool) {
		if err := prefs.Shared().Set(prefs.KeyBetaFlag, on); err != nil {
			t.Fatal(err)
		}
	}
	setBeta(false)
	t.Cleanup(func() { setBeta(true) })

	if _, ok := g.AuthAccount(); ok {
		t.Fatal("account shown with Beta off")
	}
	_, err := g.EnsureRunning(context.Background())
	wantFailure(t, err, BetaOffMessage)
	if starts.Load() != 0 {
		t.Fatal("gateway started with Beta off")
	}

	setBeta(true)
	if a, ok := g.AuthAccount(); !ok || a.Email != "a@b.c" {
		t.Fatalf("account after Beta on = %+v", a)
	}
	if _, err := g.EnsureRunning(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func wantFailure(t *testing.T, err error, message string) {
	t.Helper()
	var f *Failure
	if !errors.As(err, &f) || (message != "" && f.Message != message) {
		t.Fatalf("err = %v, want %q", err, message)
	}
}

func TestStartFailures(t *testing.T) {
	ctx := context.Background()

	g, _ := helperGateway(t, "ok")
	g.script = nil
	_, err := g.EnsureRunning(ctx)
	wantFailure(t, err, "")

	g, _ = helperGateway(t, "ok")
	g.FindNode = func() (string, bool) { return "", false }
	_, err = g.EnsureRunning(ctx)
	wantFailure(t, err, "Grok Build sign-in needs Node.js 22.13 or newer. Install Node.js and try again.")

	g, _ = helperGateway(t, "exit")
	_, err = g.EnsureRunning(ctx)
	wantFailure(t, err, startFailedMessage)

	g, _ = helperGateway(t, "silent")
	g.startTimeout = 200 * time.Millisecond
	_, err = g.EnsureRunning(ctx)
	wantFailure(t, err, startFailedMessage)

	g, _ = helperGateway(t, "silent")
	done := make(chan error, 1)
	go func() { _, err := g.EnsureRunning(ctx); done <- err }()
	for {
		g.mu.Lock()
		starting := g.starting != nil
		g.mu.Unlock()
		if starting {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	g.Close()
	select {
	case err := <-done:
		wantFailure(t, err, startFailedMessage)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not abort the start")
	}
}

// fakeControl replays login answers; the last one repeats.
type fakeControl struct {
	mu      sync.Mutex
	answers []string
	calls   []string
}

func (f *fakeControl) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":{"message":"Unauthorized"}}`)
		return
	}
	if r.URL.Path == "/control/login/cancel" {
		fmt.Fprint(w, `{"state":"idle"}`)
		return
	}
	answer := f.answers[0]
	if len(f.answers) > 1 {
		f.answers = f.answers[1:]
	}
	fmt.Fprint(w, answer)
}

func (f *fakeControl) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func controlGateway(t *testing.T, answers ...string) (*Gateway, *fakeControl) {
	t.Helper()
	f := &fakeControl{answers: answers}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	g := NewGateway(t.TempDir())
	g.PollInterval = 5 * time.Millisecond
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	g.External = func() (Endpoint, error) { return Endpoint{Port: port, Token: "tok"}, nil }
	return g, f
}

const waiting = `{"state":"waiting","url":"https://example.test/login","error":null,"email":null}`

func TestSignInOpensURLOnce(t *testing.T) {
	g, f := controlGateway(t, `{"state":"starting","url":null}`, waiting, waiting, `{"state":"done","email":"a@b.c"}`)
	var opened []string
	email, err := g.SignIn(context.Background(), func(u string) { opened = append(opened, u) })
	if err != nil || email != "a@b.c" {
		t.Fatalf("SignIn = %q %v", email, err)
	}
	if len(opened) != 1 || opened[0] != "https://example.test/login" {
		t.Fatalf("opened = %v", opened)
	}
	if calls := strings.Join(f.seen(), ","); calls != "POST /control/login,GET /control/login,GET /control/login,GET /control/login" {
		t.Fatalf("calls = %s", calls)
	}
}

func TestSignInFailures(t *testing.T) {
	ctx := context.Background()
	g, _ := controlGateway(t, waiting, `{"state":"error","error":"denied"}`)
	_, err := g.SignIn(ctx, nil)
	wantFailure(t, err, "denied")

	g, _ = controlGateway(t, `{"state":"error","error":null}`)
	_, err = g.SignIn(ctx, nil)
	wantFailure(t, err, loginFailedMessage)

	g, _ = controlGateway(t, `nope`)
	_, err = g.SignIn(ctx, nil)
	wantFailure(t, err, unexpectedMessage)

	g, _ = controlGateway(t, waiting, `{"state":"idle"}`)
	if _, err = g.SignIn(ctx, nil); !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v", err)
	}
}

func TestSignInCancel(t *testing.T) {
	g, f := controlGateway(t, waiting)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := g.SignIn(ctx, func(string) { cancel() }); !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v", err)
	}
	if calls := f.seen(); calls[len(calls)-1] != "POST /control/login/cancel" {
		t.Fatalf("calls = %v", calls)
	}
}
