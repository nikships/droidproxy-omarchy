package grokbuild

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeAuth(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(AuthPath(dir), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadsDisablesAndRemovesTheSignIn(t *testing.T) {
	dir := t.TempDir()
	if LoadAccount(dir) != nil {
		t.Fatal("expected no account")
	}
	writeAuth(t, dir, `{"version":1,"apiKey":"k","email":"a@b.c","expiresAtMs":2000000000000,"createdAtMs":1000,"extra":{"x":[1]}}`)
	a := LoadAccount(dir)
	if a == nil || a.Email != "a@b.c" || a.Expires == nil || a.Expires.Unix() != 2_000_000_000 || a.Disabled {
		t.Fatalf("account = %+v", a)
	}

	if !SetDisabled(dir, true) {
		t.Fatal("SetDisabled failed")
	}
	if a := LoadAccount(dir); a == nil || !a.Disabled {
		t.Fatalf("account after disable = %+v", a)
	}
	info, err := os.Stat(AuthPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
	data, _ := os.ReadFile(AuthPath(dir))
	want := `{"apiKey":"k","createdAtMs":1000,"disabled":true,"email":"a@b.c","expiresAtMs":2000000000000,"extra":{"x":[1]},"version":1}`
	if string(data) != want {
		t.Fatalf("auth.json = %s", data)
	}

	if !RemoveAccount(dir) || LoadAccount(dir) != nil {
		t.Fatal("account was not removed")
	}
}

func TestMissingExpiryAndEmail(t *testing.T) {
	dir := t.TempDir()
	writeAuth(t, dir, `{"version":1,"apiKey":"k","email":"","expiresAtMs":null}`)
	a := LoadAccount(dir)
	if a == nil || a.Email != "" || a.Expires != nil {
		t.Fatalf("account = %+v", a)
	}
	writeAuth(t, dir, `{"version":1,"apiKey":""}`)
	if LoadAccount(dir) != nil {
		t.Fatal("an empty key is not an account")
	}
}

func TestAuthAccountExpires(t *testing.T) {
	dir := t.TempDir()
	g := NewGateway(dir)
	writeAuth(t, dir, `{"version":1,"apiKey":"k","email":"a@b.c","expiresAtMs":1000}`)
	a, ok := g.AuthAccount()
	if !ok || a.ID != "grok-build" || a.DisplayName() != "a@b.c · Grok Build" || !a.IsExpired() {
		t.Fatalf("account = %+v", a)
	}
	future, _ := json.Marshal(time.Now().Add(time.Hour).UnixMilli())
	writeAuth(t, dir, `{"version":1,"apiKey":"k","expiresAtMs":`+string(future)+`}`)
	if a, _ := g.AuthAccount(); a.IsExpired() || a.DisplayName() != "Grok Build" {
		t.Fatalf("account = %+v", a)
	}
}

func TestRouting(t *testing.T) {
	on, off := &Account{}, &Account{Disabled: true}
	legacy, gateway := Route{}, Route{Gateway: true}
	signedOut := Route{Refusal: "Sign in with Grok Build in DroidProxy settings to use Grok 5."}
	betaOff := Route{Refusal: "Turn on Beta in DroidProxy settings and sign in with Grok Build to use Grok 5."}
	cases := []struct {
		model   string
		beta    bool
		account *Account
		legacy  bool
		want    Route
	}{
		{"grok-5-beta", true, on, true, gateway},
		{"grok-5", true, on, false, gateway},
		{"grok-5-beta", true, nil, true, signedOut},
		{"grok-5-beta", true, off, false, signedOut},
		{"grok-5-beta", false, on, true, betaOff},
		{"grok-4.7", true, on, true, legacy},
		{"grok-4.7", true, on, false, gateway},
		{"grok-4.7", true, off, false, legacy},
		{"grok-4.7", false, on, false, legacy},
		{"grok-imagine-image-2.0", true, on, false, legacy},
		{"gpt-6-luna", true, on, false, legacy},
	}
	for _, c := range cases {
		if got := RouteFor(c.model, c.beta, c.account, func() bool { return c.legacy }); got != c.want {
			t.Errorf("RouteFor(%s, %v, %+v, %v) = %+v", c.model, c.beta, c.account, c.legacy, got)
		}
	}
	want := `{"error":{"message":"nope","type":"server_error","code":"grok_build_unavailable"}}`
	if got := string(UnavailableBody("nope")); got != want {
		t.Fatalf("body = %s", got)
	}
}

func TestNodeVersions(t *testing.T) {
	for version, want := range map[string]bool{
		"v22.13.0\n": true, "v24.1.0": true, "v22.12.0": false, "v20.18.0": false, "": false,
	} {
		if IsSupportedNode(version) != want {
			t.Errorf("IsSupportedNode(%q) != %v", version, want)
		}
	}
}

func touch(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestNodeCandidatesLinux(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix paths")
	}
	home := t.TempDir()
	data := filepath.Join(home, ".local", "share")
	var want []string
	for _, rel := range []string{
		".local/share/mise/installs/node/24.1.0/bin",
		".local/share/mise/installs/node/9.0.0/bin",
		".nvm/versions/node/v22.13.0/bin",
		".local/share/fnm/node-versions/v23.0.0/installation/bin",
		".volta/tools/image/node/22.14.0/bin",
		".asdf/installs/nodejs/22.15.0/bin",
	} {
		want = append(want, touch(t, filepath.Join(home, rel, "node"), ""))
	}
	got := nodeCandidates("linux", home, data, envOf(map[string]string{"PATH": "/opt/a:relative:/opt/a"}))
	if got[0] != "/opt/a/node" || slices.Contains(got, "relative/node") {
		t.Fatalf("candidates = %v", got)
	}
	last := 0
	for _, w := range want {
		i := slices.Index(got, w)
		if i <= last {
			t.Fatalf("%s at %d in %v", w, i, got)
		}
		last = i
	}
}

func TestNodeCandidatesWindows(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	pf, nvm := filepath.Join(root, "pf"), filepath.Join(root, "nvm")
	appData := filepath.Join(home, "AppData", "Roaming")
	want := []string{
		touch(t, filepath.Join(pf, "nodejs", "node.exe"), ""),
		touch(t, filepath.Join(nvm, "v24.0.0", "node.exe"), ""),
		touch(t, filepath.Join(appData, "nvm", "v22.13.0", "node.exe"), ""),
		touch(t, filepath.Join(appData, "fnm", "node-versions", "v22.13.0", "installation", "node.exe"), ""),
	}
	got := nodeCandidates("windows", home, "", envOf(map[string]string{"ProgramFiles": pf, "NVM_HOME": nvm, "NVM_SYMLINK": filepath.Join(root, "link")}))
	for _, w := range append(want, filepath.Join(root, "link", "node.exe")) {
		if !slices.Contains(got, w) {
			t.Errorf("missing %s in %v", w, got)
		}
	}
}

func TestFindNodePicksFirstNewEnough(t *testing.T) {
	dir := t.TempDir()
	exe := "node"
	if runtime.GOOS == "windows" {
		exe = "node.exe"
	}
	old := touch(t, filepath.Join(dir, "old", exe), "v20.0.0")
	good := touch(t, filepath.Join(dir, "good", exe), "v22.13.0")
	later := touch(t, filepath.Join(dir, "later", exe), "v24.0.0")
	probe := func(node string, args ...string) (string, bool) {
		if args[0] == "-p" {
			return later, true
		}
		data, err := os.ReadFile(node)
		return strings.TrimPrefix(string(data), "#!"), err == nil
	}
	got, ok := findNode([]string{filepath.Join(dir, "none", exe), old, good, later}, probe)
	if !ok || got != good {
		t.Fatalf("findNode = %q %v", got, ok)
	}
	if _, ok := findNode([]string{old}, probe); ok {
		t.Fatal("accepted an old node")
	}
	shim := touch(t, filepath.Join(dir, "shims", exe), "#!v24.0.0")
	if got, _ := findNode([]string{shim}, probe); got != later {
		t.Fatalf("shim resolved to %q", got)
	}
}

func TestGatewayMessages(t *testing.T) {
	info := []byte(`{"port":5123,"pid":42}`)
	if port, ok := parsePort(info, 42); !ok || port != 5123 {
		t.Fatalf("port = %d %v", port, ok)
	}
	if _, ok := parsePort(info, 7); ok {
		t.Fatal("accepted another pid")
	}
	status, ok := parseLoginStatus([]byte(`{"state":"waiting","url":"https://example.com/login","error":null,"email":null}`))
	if !ok || status != (LoginStatus{State: "waiting", URL: "https://example.com/login"}) {
		t.Fatalf("status = %+v", status)
	}
	if status, _ := parseLoginStatus([]byte(`{"state":"waiting","url":"file:///etc/passwd"}`)); status.URL != "" {
		t.Fatalf("url = %q", status.URL)
	}
	if _, ok := parseLoginStatus([]byte(`{"error":{"message":"Unauthorized"}}`)); ok {
		t.Fatal("accepted a body without state")
	}
}
