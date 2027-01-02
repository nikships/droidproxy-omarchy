package daemon

import (
	"context"
	"errors"
	"runtime"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/auth"
	"github.com/nikships/droidproxy-omarchy/internal/control"
	"github.com/nikships/droidproxy-omarchy/internal/desktop"
	"github.com/nikships/droidproxy-omarchy/internal/grokbuild"
	"github.com/nikships/droidproxy-omarchy/internal/logx"
	"github.com/nikships/droidproxy-omarchy/internal/prefs"
)

var (
	grokBuildFactory = func() *grokbuild.Gateway { return grokbuild.NewGateway("") }
	openGrokBuildURL = desktop.OpenURL
	// appOpensSignIn: the Windows app opens every new grok.verificationUrl
	// itself, so opening it here too would show the page twice.
	appOpensSignIn = runtime.GOOS == "windows"
	// grokBuildEarlyWait is how long provider.connect waits for an immediate
	// failure, such as a missing Node, to answer with it. The Windows app
	// clears messages when a call succeeds, which would hide an event sent
	// before the answer.
	grokBuildEarlyWait = 1500 * time.Millisecond
)

type grokBuildLogin struct {
	cancel context.CancelFunc
	// settled closes when the page is ready or the sign-in ended.
	settled chan struct{}
	// Guarded by Daemon.mu.
	awaited    bool
	earlyError string
}

// clearGrokLoginLocked cancels whichever Grok sign-in is running.
func (d *Daemon) clearGrokLoginLocked() {
	d.grokGeneration++
	if d.grokSession != nil {
		d.grokSession.Cancel()
		d.grokSession = nil
	}
	if d.grokBuildLogin != nil {
		d.grokBuildLogin.cancel()
		d.grokBuildLogin = nil
	}
	d.grokUserCode = ""
	d.grokVerifyURL = ""
	delete(d.loginInFlight, auth.Grok)
}

func grokBuildConnectedMessage(email string) string {
	who := ""
	if email != "" {
		who = " as " + email
	}
	return "Grok Build connected" + who + ". Apply Factory models, then select DroidProxy: Grok 5 Beta in Droid with /model."
}

func (d *Daemon) startGrokBuildLogin(ctx context.Context) control.CallResult {
	loginCtx, cancel := context.WithCancel(d.ctx)
	login := &grokBuildLogin{cancel: cancel, settled: make(chan struct{}), awaited: true}

	d.mu.Lock()
	if !prefs.BetaFlag() {
		d.mu.Unlock()
		cancel()
		return control.Fail(grokbuild.BetaOffMessage)
	}
	d.clearGrokLoginLocked()
	d.grokBuildLogin = login
	d.grokLastError = ""
	d.loginInFlight[auth.Grok] = true
	d.mu.Unlock()
	d.notifyStateChanged()
	logx.Logf("[Daemon] Starting Grok Build sign-in")

	go d.runGrokBuildLogin(loginCtx, login)

	timer := time.NewTimer(grokBuildEarlyWait)
	defer timer.Stop()
	select {
	case <-login.settled:
	case <-timer.C:
	case <-ctx.Done():
	}
	d.mu.Lock()
	login.awaited = false
	early := login.earlyError
	d.mu.Unlock()
	if early != "" {
		return control.Fail(early).WithTitle(authResultTitle)
	}
	return control.OK("")
}

func (d *Daemon) runGrokBuildLogin(ctx context.Context, login *grokBuildLogin) {
	defer login.cancel()
	settled := false
	settle := func() {
		if !settled {
			settled = true
			close(login.settled)
		}
	}
	defer settle()

	email, err := d.grokBuild.SignIn(ctx, func(url string) {
		d.mu.Lock()
		if d.grokBuildLogin != login {
			d.mu.Unlock()
			return
		}
		d.grokVerifyURL = url
		d.mu.Unlock()
		d.notifyStateChanged()
		settle()
		if appOpensSignIn && d.server != nil && d.server.HasExternalSubscriber() {
			return
		}
		if err := openGrokBuildURL(url); err != nil {
			logx.Logf("[Daemon] Could not open browser: %v", err)
		}
	})
	if err == nil {
		// The credentials are on disk even if this sign-in was just replaced.
		d.authMgr.CheckAuthStatus()
	}

	d.mu.Lock()
	if d.grokBuildLogin != login {
		d.mu.Unlock()
		return
	}
	d.grokBuildLogin = nil
	d.grokVerifyURL = ""
	delete(d.loginInFlight, auth.Grok)
	failed := err != nil && !errors.Is(err, grokbuild.ErrCancelled)
	report := failed
	if failed {
		d.grokLastError = err.Error()
		if login.awaited {
			login.earlyError = err.Error()
			report = false
		}
	}
	d.mu.Unlock()

	switch {
	case err == nil:
		d.postMessageEvent(authResultTitle, grokBuildConnectedMessage(email), control.LevelInfo)
	case report:
		d.postMessageEvent(authResultTitle, err.Error(), control.LevelError)
	}
	d.notifyStateChanged()
}

func (d *Daemon) stopGrokBuild(final bool) {
	d.mu.Lock()
	if d.grokBuildLogin != nil {
		d.clearGrokLoginLocked()
	}
	d.mu.Unlock()
	switch {
	case d.grokBuild == nil:
	case final:
		d.grokBuild.Close()
	default:
		d.grokBuild.Stop()
	}
}

// applyBeta shows or hides the Grok Build sign-in after the Beta switch
// changes. The rescan also refreshes usage, Factory status, and state.
func (d *Daemon) applyBeta() {
	if !prefs.BetaFlag() {
		d.stopGrokBuild(false)
		d.mu.Lock()
		d.grokLastError = ""
		d.mu.Unlock()
	}
	d.authMgr.CheckAuthStatus()
}
