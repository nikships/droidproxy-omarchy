package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/grok"
	"github.com/nikships/droidproxy-omarchy/internal/grokbuild"
	"github.com/nikships/droidproxy-omarchy/internal/logx"
	"github.com/nikships/droidproxy-omarchy/internal/paths"
)

// grokBuildRelays tracks in-flight Grok Build requests. They have no fixed
// deadline, so Stop ends them instead of waiting.
type grokBuildRelays struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
}

func (r *grokBuildRelays) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ctx, r.cancel = context.WithCancel(context.Background())
}

func (r *grokBuildRelays) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
	}
}

func (r *grokBuildRelays) context() context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx == nil {
		r.ctx, r.cancel = context.WithCancel(context.Background())
	}
	return r.ctx
}

func (p *Proxy) servesGrokBuild(model string) bool {
	if p.GrokBuildGateway == nil {
		return false
	}
	return grokbuild.Serves(model, grokbuild.LoadAccount(paths.GrokBuildDataDir()), func() bool {
		_, _, ok := grok.LoadActiveCredentials()
		return ok
	})
}

// safeGrokBuildPath keeps forwarded requests under /v1. The proxy attaches
// the gateway token, and Node resolves dot segments, so /v1/../control/logout
// would otherwise reach the gateway's control routes.
func safeGrokBuildPath(target string) bool {
	path, query, _ := strings.Cut(target, "?")
	for i := 0; i < len(query); i++ {
		if query[i] <= ' ' || query[i] == 0x7f {
			return false
		}
	}
	for i := 0; i < len(path); i++ {
		c := path[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("/-_.~:", c) >= 0
		if !ok {
			return false
		}
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return path == "/v1" || strings.HasPrefix(path, "/v1/")
}

// forwardToGrokBuild sends the body as received to the Grok Build gateway and
// streams its answer back.
func (p *Proxy) forwardToGrokBuild(path, body string, client net.Conn) {
	upstreamPath := grok.NormalizeUpstreamPath(path)
	if !safeGrokBuildPath(upstreamPath) {
		sendError(client, 400, "Invalid request path")
		return
	}
	_ = client.SetDeadline(time.Time{})

	ctx, cancel := context.WithCancel(p.grokBuild.context())
	defer cancel()

	// The request is fully read, so the next read ends when the client leaves.
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		buf := make([]byte, 1024)
		for {
			if _, err := client.Read(buf); err != nil {
				cancel()
				return
			}
		}
	}()
	defer func() {
		_ = client.SetReadDeadline(time.Now())
		<-watched
	}()

	endpoint, err := p.GrokBuildGateway(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		logx.Logf("[ThinkingProxy] Grok Build gateway unavailable: %v", err)
		sendJSON(client, 502, grokbuild.UnavailableBody(err.Error()))
		return
	}

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(endpoint.Port))
	dialer := net.Dialer{Timeout: 10 * time.Second}
	target, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		logx.Logf("[ThinkingProxy] Grok Build connection failed: %v", err)
		sendJSON(client, 502, grokbuild.UnavailableBody("Couldn't reach the Grok Build connection. Try again."))
		return
	}
	defer target.Close()
	// Closing the gateway side stops the model run.
	stop := context.AfterFunc(ctx, func() {
		_ = target.Close()
		_ = client.SetWriteDeadline(time.Now())
	})
	defer stop()

	var b strings.Builder
	fmt.Fprintf(&b, "POST %s HTTP/1.1\r\nHost: %s\r\n", upstreamPath, addr)
	fmt.Fprintf(&b, "Authorization: Bearer %s\r\n", endpoint.Token)
	b.WriteString("Content-Type: application/json\r\nConnection: close\r\n")
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(body))
	b.WriteString(body)

	logx.Debugf("FORWARD GROK BUILD: POST %s", upstreamPath)
	if _, err := io.WriteString(target, b.String()); err != nil {
		logx.Logf("[ThinkingProxy] Send error to Grok Build: %v", err)
		return
	}
	buf := make([]byte, readChunkSize)
	for {
		n, err := target.Read(buf)
		if n > 0 {
			if _, werr := client.Write(buf[:n]); werr != nil {
				logx.Logf("[ThinkingProxy] Send Grok Build response error: %v", werr)
				return
			}
		}
		if err != nil {
			if err != io.EOF && ctx.Err() == nil {
				logx.Logf("[ThinkingProxy] Receive Grok Build response error: %v", err)
			}
			return
		}
	}
}
