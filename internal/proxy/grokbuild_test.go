package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/grokbuild"
	"github.com/nikships/droidproxy-omarchy/internal/paths"
	"github.com/nikships/droidproxy-omarchy/internal/prefs"
)

type seenRequest struct {
	path, body string
	header     http.Header
}

type grokBuildRig struct {
	proxy *Proxy
	mu    sync.Mutex
	seen  []seenRequest
}

func (r *grokBuildRig) requests() []seenRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]seenRequest(nil), r.seen...)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeGrokBuildAuth(t *testing.T, extra string) {
	writeFile(t, grokbuild.AuthPath(paths.GrokBuildDataDir()), `{"version":1,"apiKey":"k","email":"a@b.c","expiresAtMs":null`+extra+`}`)
}

func startGrokBuildRig(t *testing.T, handler http.HandlerFunc) *grokBuildRig {
	t.Helper()
	isolateHome(t)
	rig := &grokBuildRig{}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rig.mu.Lock()
		rig.seen = append(rig.seen, seenRequest{r.URL.RequestURI(), string(body), r.Header.Clone()})
		rig.mu.Unlock()
		if handler != nil {
			handler(w, r)
			return
		}
		fmt.Fprint(w, "from-gateway")
	}))
	t.Cleanup(gateway.Close)
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "from-legacy")
	}))
	t.Cleanup(legacy.Close)

	_, port := splitHostPort(t, gateway.Listener.Addr().String())
	p := New()
	p.Port = freePort(t)
	p.GrokBuildGateway = func(context.Context) (grokbuild.Endpoint, error) {
		return grokbuild.Endpoint{Port: port, Token: "gw-token"}, nil
	}
	p.GrokAccessToken = func() (string, error) { return "legacy-token", nil }
	p.DialTLS = func(network, _ string, _ *tls.Config) (net.Conn, error) {
		return net.Dial(network, legacy.Listener.Addr().String())
	}
	rig.proxy = p
	return rig
}

func (r *grokBuildRig) start(t *testing.T) {
	t.Helper()
	if err := r.proxy.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.proxy.Stop)
}

func (r *grokBuildRig) url(path string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", r.proxy.Port, path)
}

func (r *grokBuildRig) post(t *testing.T, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.url(path), strings.NewReader(body))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer client")
	req.Header.Set("X-Client", "1")
	req.Header.Set("User-Agent", "")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(got)
}

func TestGrokBuildForwardsOriginalBody(t *testing.T) {
	rig := startGrokBuildRig(t, nil)
	writeGrokBuildAuth(t, "")
	rig.start(t)

	body := `{"model":"grok-5-beta", "input":"hi","tools":[{"type":"custom","name":"Read","parameters":{"type":"object"}}]}`
	if status, got := rig.post(t, "/api/v1/responses", body); status != 200 || got != "from-gateway" {
		t.Fatalf("status=%d body=%s", status, got)
	}
	seen := rig.requests()[0]
	if seen.path != "/v1/responses" || seen.body != body {
		t.Fatalf("forwarded %s %s", seen.path, seen.body)
	}
	if seen.header.Get("Authorization") != "Bearer gw-token" || seen.header.Get("Content-Type") != "application/json" {
		t.Fatalf("headers = %v", seen.header)
	}
	for name := range seen.header {
		if name != "Authorization" && name != "Content-Type" && name != "Content-Length" && name != "Connection" {
			t.Errorf("unexpected header %s", name)
		}
	}
}

func TestGrokBuildRouting(t *testing.T) {
	rig := startGrokBuildRig(t, nil)
	rig.start(t)
	check := func(model, want string) {
		t.Helper()
		if _, got := rig.post(t, "/v1/responses", `{"model":"`+model+`"}`); got != want {
			t.Fatalf("%s -> %q, want %q", model, got, want)
		}
	}
	check("grok-5-beta", "from-legacy")

	writeGrokBuildAuth(t, "")
	check("grok-5-beta", "from-gateway")
	check("grok-4.7", "from-gateway")
	check("grok-imagine-image-2.0", "from-legacy")

	writeFile(t, filepath.Join(paths.AuthDir(), "grok-cli.json"),
		fmt.Sprintf(`{"type":"grok-cli","access":"a","refresh":"r","expires":%d}`, time.Now().Add(time.Hour).UnixMilli()))
	check("grok-5-beta", "from-gateway")
	check("grok-4.7", "from-legacy")

	writeGrokBuildAuth(t, `,"disabled":true`)
	check("grok-5-beta", "from-legacy")

	writeGrokBuildAuth(t, "")
	if err := prefs.SetProviderEnabled("grok", false); err != nil {
		t.Fatal(err)
	}
	if status, _ := rig.post(t, "/v1/responses", `{"model":"grok-5-beta"}`); status != 400 {
		t.Fatalf("disabled provider status = %d", status)
	}
}

func TestGrokBuildUnavailable(t *testing.T) {
	rig := startGrokBuildRig(t, nil)
	rig.proxy.GrokBuildGateway = func(context.Context) (grokbuild.Endpoint, error) {
		return grokbuild.Endpoint{}, &grokbuild.Failure{Message: grokbuild.MissingNodeMessage}
	}
	writeGrokBuildAuth(t, "")
	rig.start(t)
	status, got := rig.post(t, "/v1/responses", `{"model":"grok-5-beta"}`)
	want := `{"error":{"message":"Grok Build sign-in needs Node.js 22.13 or newer. Install Node.js and try again.","type":"server_error","code":"grok_build_unavailable"}}`
	if status != 502 || got != want {
		t.Fatalf("status=%d body=%s", status, got)
	}
}

func TestGrokBuildRejectsControlPaths(t *testing.T) {
	for _, path := range []string{"/v1/../control/logout", "/v1/%2e%2e/control/logout", `/v1/..\control/logout`, "/v1/.\t./control", "/v1/x?a\nb", "/control/logout"} {
		if safeGrokBuildPath(path) {
			t.Errorf("accepted %q", path)
		}
	}
	for _, path := range []string{"/v1/responses", "/v1/chat/completions/", "/v1/responses?beta=true"} {
		if !safeGrokBuildPath(path) {
			t.Errorf("rejected %q", path)
		}
	}
}

func TestGrokBuildStreamsAndCancels(t *testing.T) {
	for _, how := range []string{"client", "stop"} {
		t.Run(how, func(t *testing.T) {
			cancelled := make(chan struct{})
			rig := startGrokBuildRig(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: first\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					close(cancelled)
				case <-time.After(10 * time.Second):
				}
			})
			writeGrokBuildAuth(t, "")
			rig.start(t)

			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Post(rig.url("/v1/responses"), "application/json", strings.NewReader(`{"model":"grok-5-beta"}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			// The gateway is still open, so this line proves nothing is buffered.
			if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != "data: first\n" {
				t.Fatalf("line=%q err=%v", line, err)
			}
			if how == "client" {
				resp.Body.Close()
			} else {
				rig.proxy.Stop()
			}
			select {
			case <-cancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("upstream request was not cancelled")
			}
		})
	}
}
