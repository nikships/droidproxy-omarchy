package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/control"
)

const loginUsage = "usage: droidproxy login <provider>  (claude, codex, grok, copilot, meta, …)\n       droidproxy login grok --legacy"

// parseLoginArgs accepts --legacy before or after the provider; the flag
// package alone stops at the first positional argument.
func parseLoginArgs(args []string) (provider string, legacy bool, err error) {
	fs := newFlagSet("login")
	flagLegacy := fs.Bool("legacy", false, "use the legacy SuperGrok sign-in")
	if err := fs.Parse(args); err != nil {
		return "", false, err
	}
	if fs.NArg() == 0 {
		return "", false, errors.New(loginUsage)
	}
	provider = fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return "", false, err
	}
	if fs.NArg() != 0 {
		return "", false, errors.New(loginUsage)
	}
	if *flagLegacy && !isGrokProvider(provider) {
		return "", false, errors.New("--legacy only applies to grok")
	}
	return provider, *flagLegacy, nil
}

func isGrokProvider(provider string) bool {
	p := strings.ToLower(provider)
	return p == "grok" || p == "grok-cli"
}

// loginGrokBuild starts the Grok Build sign-in and follows it to the end, so
// the terminal shows the sign-in page and the outcome. Ctrl-C cancels it.
func loginGrokBuild(client *control.Client) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return followGrokBuildLogin(ctx, client)
}

func followGrokBuildLogin(ctx context.Context, client *control.Client) error {
	watchCtx, cancelWatch := context.WithCancel(context.Background())
	defer cancelWatch()
	events := make(chan control.Event, 64)
	go func() {
		defer close(events)
		_ = client.Watch(watchCtx, func(ev control.Event) {
			select {
			case events <- ev:
			case <-watchCtx.Done():
			}
		})
	}()
	// Subscribe before starting so no outcome is missed.
	if _, ok := <-events; !ok {
		_, err := client.State()
		if err == nil {
			err = errors.New("lost the connection to the daemon")
		}
		return offlineOrErr(err)
	}

	fmt.Fprintln(stdout, "Preparing Grok Build sign-in…")
	params := map[string]any{"provider": "grok"}
	// Naming the method keeps a Beta switch turned off meanwhile from
	// starting the legacy flow.
	res, err := client.Call(context.Background(), "provider.connect", map[string]any{"provider": "grok", "method": control.GrokMethodBuild})
	if err != nil {
		return offlineOrErr(err)
	}
	if !res.OK {
		return errors.New(res.Error)
	}
	st, err := client.State()
	if err != nil {
		return offlineOrErr(err)
	}

	shown := false
	var ended <-chan time.Time
	observe := func(g control.GrokState) error {
		if g.Method == control.GrokMethodBuild {
			if g.VerificationURL != "" && !shown {
				shown = true
				fmt.Fprintf(stdout, "Waiting for approval in your browser…\nIf it didn't open, visit: %s\n", g.VerificationURL)
			}
			return nil
		}
		if g.LastError != "" {
			return errors.New(g.LastError)
		}
		if ended == nil {
			// The success message can arrive just after the state change.
			ended = time.After(time.Second)
		}
		return nil
	}
	if err := observe(st.Grok); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			_, _ = client.Call(context.Background(), "provider.cancelAuth", params)
			return errors.New("sign-in cancelled")
		case <-ended:
			return errors.New("sign-in cancelled")
		case ev, ok := <-events:
			if !ok {
				return errors.New("lost the connection to the daemon")
			}
			switch {
			case ev.Type == control.EventMessage && strings.HasPrefix(ev.Body, "Grok Build connected"):
				fmt.Fprintln(stdout, ev.Body)
				return nil
			case ev.Type == control.EventState && ev.State != nil:
				// Queued events can predate the call, so read the live state.
				if st, err = client.State(); err != nil {
					return offlineOrErr(err)
				}
				if err := observe(st.Grok); err != nil {
					return err
				}
			}
		}
	}
}
