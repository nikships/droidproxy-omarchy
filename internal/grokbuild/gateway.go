package grokbuild

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/auth"
	"github.com/nikships/droidproxy-omarchy/internal/logx"
	"github.com/nikships/droidproxy-omarchy/internal/paths"
	"github.com/nikships/droidproxy-omarchy/internal/prefs"
)

//go:embed grok-build-gateway.mjs
var gatewayScript []byte

// ErrCancelled means the sign-in was cancelled.
var ErrCancelled = errors.New("Grok Build sign-in cancelled")

const (
	startTimeout = 15 * time.Second
	startPoll    = 100 * time.Millisecond
	stopGrace    = 2 * time.Second
	// POST /control/login can block for 20 seconds while the SDK installs.
	callTimeout   = 40 * time.Second
	cancelTimeout = 5 * time.Second
)

// Gateway starts the Node gateway on first use and keeps it for the life of
// the daemon. Configure the exported fields before the first call.
type Gateway struct {
	Dir string
	// FindNode locates Node. Defaults to FindNode.
	FindNode func() (string, bool)
	// Env is extra "KEY=value" environment for the child.
	Env []string
	// PollInterval is the gap between sign-in polls (default 1s).
	PollInterval time.Duration
	// External, when set, stands in for the child process. Tests point it
	// at an httptest server.
	External func() (Endpoint, error)

	script       []byte
	startTimeout time.Duration
	client       *http.Client

	mu       sync.Mutex
	child    *child
	starting *launch
	closed   bool

	// signInSlot keeps a cancelled sign-in's cancel from reaching the
	// gateway after the next sign-in started.
	signInSlot chan struct{}
}

type child struct {
	cmd      *exec.Cmd
	endpoint Endpoint
	exited   chan struct{}
}

func (c *child) alive() bool {
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

type launch struct {
	done     chan struct{}
	abort    chan struct{}
	endpoint Endpoint
	err      error
}

// NewGateway returns a gateway for dir ("" means ~/.droidproxy/grok-build).
func NewGateway(dir string) *Gateway {
	if dir == "" {
		dir = paths.GrokBuildDataDir()
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return &Gateway{
		Dir:          dir,
		FindNode:     FindNode,
		PollInterval: time.Second,
		script:       gatewayScript,
		startTimeout: startTimeout,
		// No proxy from the environment: the gateway is always on loopback.
		client:     &http.Client{Transport: &http.Transport{DisableKeepAlives: true}},
		signInSlot: make(chan struct{}, 1),
	}
}

// EnsureRunning returns the running gateway, starting it when needed.
// Concurrent callers share one start. It refuses while Beta is off. The
// check holds g.mu, so a Stop after Beta is turned off catches every start.
func (g *Gateway) EnsureRunning(ctx context.Context) (Endpoint, error) {
	g.mu.Lock()
	if !prefs.BetaFlag() {
		g.mu.Unlock()
		return Endpoint{}, &Failure{BetaOffMessage}
	}
	if g.closed {
		g.mu.Unlock()
		return Endpoint{}, &Failure{startFailedMessage}
	}
	if g.External != nil {
		g.mu.Unlock()
		return g.External()
	}
	if g.child != nil && g.child.alive() {
		endpoint := g.child.endpoint
		g.mu.Unlock()
		return endpoint, nil
	}
	g.child = nil
	l := g.starting
	if l == nil {
		l = &launch{done: make(chan struct{}), abort: make(chan struct{})}
		g.starting = l
		go g.run(l)
	}
	g.mu.Unlock()

	select {
	case <-l.done:
		select {
		case <-l.abort:
			if l.err != nil {
				// This start was cut short by Stop; begin a fresh one.
				return g.EnsureRunning(ctx)
			}
		default:
		}
		return l.endpoint, l.err
	case <-ctx.Done():
		return Endpoint{}, ctx.Err()
	}
}

func (g *Gateway) run(l *launch) {
	c, err := g.launch(l.abort)
	g.mu.Lock()
	if err == nil {
		select {
		case <-l.abort:
			g.mu.Unlock()
			g.kill(c)
			g.mu.Lock()
			err = &Failure{startFailedMessage}
		default:
			g.child = c
			l.endpoint = c.endpoint
		}
	}
	l.err = err
	g.starting = nil
	close(l.done)
	g.mu.Unlock()
}

// Stop ends the gateway. The next EnsureRunning starts it again.
func (g *Gateway) Stop() { g.stop(false) }

// Close ends the gateway for good, for daemon shutdown.
func (g *Gateway) Close() { g.stop(true) }

func (g *Gateway) stop(final bool) {
	g.mu.Lock()
	if final {
		g.closed = true
	}
	c, l := g.child, g.starting
	g.child = nil
	if l != nil {
		select {
		case <-l.abort:
		default:
			close(l.abort)
		}
	}
	g.mu.Unlock()
	if c != nil {
		g.kill(c)
	}
	if l != nil {
		<-l.done
	}
}

func (g *Gateway) kill(c *child) {
	if c.alive() {
		_ = terminate(c.cmd.Process)
		select {
		case <-c.exited:
		case <-time.After(stopGrace):
			_ = c.cmd.Process.Kill()
			<-c.exited
		}
	}
	info := filepath.Join(g.Dir, "gateway.json")
	if data, err := os.ReadFile(info); err == nil {
		if _, ok := parsePort(data, c.cmd.Process.Pid); ok {
			_ = os.Remove(info)
		}
	}
}

func (g *Gateway) launch(abort <-chan struct{}) (*child, error) {
	if len(g.script) == 0 {
		return nil, &Failure{"This DroidProxy build is missing its Grok Build component. Reinstall DroidProxy."}
	}
	node, ok := g.FindNode()
	if !ok {
		return nil, &Failure{MissingNodeMessage}
	}
	fail := func(what string, err any) (*child, error) {
		logx.Logf("[GrokBuild] %s: %v", what, err)
		return nil, &Failure{startFailedMessage}
	}
	if err := paths.EnsureDir(g.Dir, 0o700); err != nil {
		return fail("Couldn't create the state directory", err)
	}
	script := filepath.Join(g.Dir, ScriptName)
	if err := writePrivate(script, g.script); err != nil {
		return fail("Couldn't write the gateway script", err)
	}
	info := filepath.Join(g.Dir, "gateway.json")
	_ = os.Remove(info)

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return fail("Couldn't create a gateway token", err)
	}
	token := hex.EncodeToString(secret)

	path := filepath.Dir(node)
	if inherited := os.Getenv("PATH"); inherited != "" {
		path += string(os.PathListSeparator) + inherited
	}
	cmd := exec.Command(node, script, "--dir", g.Dir)
	cmd.Dir = g.Dir
	// os/exec keeps the last value of a repeated key. Nil stdio is the null device.
	cmd.Env = append(os.Environ(),
		"PATH="+path,
		"DROIDPROXY_GATEWAY_TOKEN="+token,
		"DROIDPROXY_PARENT_PID="+strconv.Itoa(os.Getpid()),
	)
	cmd.Env = append(cmd.Env, g.Env...)
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return fail("Couldn't start the gateway", err)
	}
	c := &child{cmd: cmd, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(c.exited)
	}()

	deadline := time.NewTimer(g.startTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(startPoll)
	defer tick.Stop()
	for {
		if data, err := os.ReadFile(info); err == nil {
			if port, ok := parsePort(data, cmd.Process.Pid); ok {
				logx.Logf("[GrokBuild] Gateway listening on port %d", port)
				c.endpoint = Endpoint{Port: port, Token: token}
				return c, nil
			}
		}
		select {
		case <-tick.C:
			continue
		case <-c.exited:
			return fail("Gateway exited during startup", cmd.ProcessState)
		case <-deadline.C:
			g.kill(c)
			return fail("Gateway startup", errors.New("timed out"))
		case <-abort:
			g.kill(c)
			return nil, &Failure{startFailedMessage}
		}
	}
}

func (g *Gateway) call(ctx context.Context, endpoint Endpoint, method, path string, timeout time.Duration) (LoginStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1:"+strconv.Itoa(endpoint.Port)+path, body)
	if err != nil {
		return LoginStatus{}, &Failure{unexpectedMessage}
	}
	req.Header.Set("Authorization", "Bearer "+endpoint.Token)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			logx.Logf("[GrokBuild] %s %s failed: %v", method, path, err)
		}
		return LoginStatus{}, &Failure{startFailedMessage}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return LoginStatus{}, &Failure{unexpectedMessage}
	}
	status, ok := parseLoginStatus(data)
	if !ok {
		return LoginStatus{}, &Failure{unexpectedMessage}
	}
	return status, nil
}

// SignIn runs the browser sign-in and returns the account's email. onURL is
// called once with the page to open. Cancelling ctx cancels the sign-in.
func (g *Gateway) SignIn(ctx context.Context, onURL func(string)) (string, error) {
	select {
	case g.signInSlot <- struct{}{}:
		defer func() { <-g.signInSlot }()
	case <-ctx.Done():
		return "", ErrCancelled
	}
	if ctx.Err() != nil {
		return "", ErrCancelled
	}
	endpoint, err := g.EnsureRunning(ctx)
	if ctx.Err() != nil {
		return "", ErrCancelled
	}
	if err != nil {
		return "", err
	}

	email, err := g.followLogin(ctx, endpoint, onURL)
	if err != nil && ctx.Err() != nil {
		// A fresh context, because requests on a cancelled one fail at once.
		_, _ = g.call(context.Background(), endpoint, http.MethodPost, "/control/login/cancel", cancelTimeout)
		return "", ErrCancelled
	}
	return email, err
}

func (g *Gateway) followLogin(ctx context.Context, endpoint Endpoint, onURL func(string)) (string, error) {
	status, err := g.call(ctx, endpoint, http.MethodPost, "/control/login", callTimeout)
	if err != nil {
		return "", err
	}
	opened := false
	for {
		switch status.State {
		case "done":
			return status.Email, nil
		case "error":
			if status.Error == "" {
				return "", &Failure{loginFailedMessage}
			}
			return "", &Failure{status.Error}
		case "starting", "waiting":
			if !opened && status.URL != "" {
				opened = true
				if onURL != nil {
					onURL(status.URL)
				}
			}
		default:
			return "", ErrCancelled
		}
		timer := time.NewTimer(g.PollInterval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		}
		if status, err = g.call(ctx, endpoint, http.MethodGet, "/control/login", callTimeout); err != nil {
			return "", err
		}
	}
}

// AuthAccount implements auth.GrokBuildStore.
func (g *Gateway) AuthAccount() (auth.Account, bool) {
	a := ActiveAccount(g.Dir)
	if a == nil {
		return auth.Account{}, false
	}
	return auth.Account{
		ID:                auth.GrokBuildAccountID,
		Email:             a.Email,
		Type:              auth.Grok,
		Expired:           a.Expires,
		FilePath:          AuthPath(g.Dir),
		CredentialModTime: a.CreatedAt,
		Disabled:          a.Disabled,
	}, true
}

// SetDisabled implements auth.GrokBuildStore.
func (g *Gateway) SetDisabled(disabled bool) bool { return SetDisabled(g.Dir, disabled) }

// Remove implements auth.GrokBuildStore. The gateway stops first so a
// sign-in finishing at the same moment can't write the file back.
func (g *Gateway) Remove() bool {
	g.Stop()
	return RemoveAccount(g.Dir)
}
