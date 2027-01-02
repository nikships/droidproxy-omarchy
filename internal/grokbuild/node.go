package grokbuild

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/paths"
)

const nodeProbeTimeout = 10 * time.Second

// IsSupportedNode reports whether `node --version` output is 22.13 or newer.
func IsSupportedNode(version string) bool {
	parts := versionParts(version)
	if len(parts) < 2 {
		return false
	}
	return parts[0] > 22 || (parts[0] == 22 && parts[1] >= 13)
}

func versionParts(version string) []int {
	var parts []int
	for _, field := range strings.Split(strings.Trim(strings.TrimSpace(version), "v"), ".") {
		if n, err := strconv.Atoi(field); err == nil {
			parts = append(parts, n)
		}
	}
	return parts
}

func newerVersion(a, b string) bool {
	pa, pb := versionParts(a), versionParts(b)
	for i := 0; i < len(pa) && i < len(pb); i++ {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	if len(pa) != len(pb) {
		return len(pa) > len(pb)
	}
	return a > b
}

// nodeCandidates lists where Node may be installed. A daemon started by
// systemd often has a minimal PATH, so the usual version-manager locations
// are probed directly.
func nodeCandidates(goos, home, dataHome string, getenv func(string) string) []string {
	join := filepath.Join
	envOr := func(key, fallback string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return fallback
	}

	var dirs []string
	add := func(d ...string) {
		for _, dir := range d {
			if dir != "" {
				dirs = append(dirs, dir)
			}
		}
	}
	versions := func(root string, subs ...string) {
		if root == "" {
			return
		}
		entries, _ := os.ReadDir(root)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		sort.Slice(names, func(i, j int) bool { return newerVersion(names[i], names[j]) })
		for _, name := range names {
			for _, sub := range subs {
				add(join(root, name, sub))
			}
		}
	}

	sep, exe := ":", "node"
	if goos == "windows" {
		sep, exe = ";", "node.exe"
	}
	for _, dir := range strings.Split(getenv("PATH"), sep) {
		dir = strings.Trim(dir, `"`)
		// A relative PATH entry would run whatever sits in the working directory.
		if dir != "" && (filepath.IsAbs(dir) || (goos == "windows" && runtime.GOOS != "windows")) {
			add(dir)
		}
	}

	if goos == "windows" {
		appData := envOr("APPDATA", join(home, "AppData", "Roaming"))
		local := envOr("LOCALAPPDATA", join(home, "AppData", "Local"))
		for _, key := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)"} {
			if v := getenv(key); v != "" {
				add(join(v, "nodejs"))
			}
		}
		if getenv("ProgramFiles") == "" {
			add(join(`C:\Program Files`, "nodejs"))
		}
		add(join(local, "Programs", "nodejs"))
		add(getenv("NVM_SYMLINK"), `C:\nvm4w\nodejs`)
		versions(getenv("NVM_HOME"), "")
		versions(join(appData, "nvm"), "")
		versions(join(local, "nvm"), "")
		versions(join(local, "Author Software", "nvm", "installs"), "")
		for _, fnm := range []string{getenv("FNM_DIR"), join(appData, "fnm"), join(local, "fnm")} {
			if fnm != "" {
				versions(join(fnm, "node-versions"), "installation")
			}
		}
		versions(join(envOr("VOLTA_HOME", join(local, "Volta")), "tools", "image", "node"), "")
		versions(join(envOr("MISE_DATA_DIR", join(local, "mise")), "installs", "node"), "", "bin")
		scoop := envOr("SCOOP", join(home, "scoop"))
		add(join(scoop, "apps", "nodejs", "current"), join(scoop, "apps", "nodejs-lts", "current"))
	} else {
		mise := envOr("MISE_DATA_DIR", join(dataHome, "mise"))
		asdf := envOr("ASDF_DATA_DIR", join(home, ".asdf"))
		volta := envOr("VOLTA_HOME", join(home, ".volta"))
		versions(join(mise, "installs", "node"), "bin")
		versions(join(envOr("NVM_DIR", join(home, ".nvm")), "versions", "node"), "bin")
		versions(join(dataHome, "nvm"), "bin")
		for _, fnm := range []string{getenv("FNM_DIR"), join(dataHome, "fnm"), join(home, ".fnm")} {
			if fnm != "" {
				versions(join(fnm, "node-versions"), join("installation", "bin"))
			}
		}
		versions(join(volta, "tools", "image", "node"), "bin")
		versions(join(asdf, "installs", "nodejs"), "bin")
		versions(join(home, ".nodenv", "versions"), "bin")
		add(join(mise, "shims"), join(volta, "bin"), join(asdf, "shims"))
		add(join(home, ".local", "bin"), "/usr/local/bin", "/usr/bin", "/home/linuxbrew/.linuxbrew/bin")
	}

	seen := map[string]bool{}
	var out []string
	for _, dir := range dirs {
		candidate := join(dir, exe)
		key := candidate
		if goos == "windows" {
			key = strings.ToLower(key)
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, candidate)
		}
	}
	return out
}

// FindNode returns the first installed Node that is new enough.
func FindNode() (string, bool) {
	return findNode(nodeCandidates(runtime.GOOS, paths.Home(), paths.DataHome(), os.Getenv), probeNode)
}

func findNode(candidates []string, probe func(node string, args ...string) (string, bool)) (string, bool) {
	for _, candidate := range candidates {
		if !isExecutable(candidate) {
			continue
		}
		version, ok := probe(candidate, "--version")
		if !ok || !IsSupportedNode(version) {
			continue
		}
		return resolveNode(candidate, probe), true
	}
	return "", false
}

// resolveNode swaps a version-manager shim or wrapper script for the real
// binary. Shims such as volta's and asdf's run Node as their child, and then
// the pid in gateway.json would not match the process DroidProxy started.
func resolveNode(candidate string, probe func(node string, args ...string) (string, bool)) string {
	real, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		real = candidate
	}
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(real)), ".exe")
	if (base == "node" || base == "nodejs") && !isScript(real) {
		return candidate
	}
	resolved, ok := probe(candidate, "-p", "process.execPath")
	resolved = strings.TrimSpace(resolved)
	if ok && filepath.IsAbs(resolved) && isExecutable(resolved) {
		return resolved
	}
	return candidate
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0
}

func isScript(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 2)
	n, _ := f.Read(head)
	return n == 2 && string(head) == "#!"
}

func probeNode(node string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), nodeProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, args...)
	cmd.WaitDelay = time.Second
	hideWindow(cmd)
	out, err := cmd.Output()
	return string(out), err == nil
}
