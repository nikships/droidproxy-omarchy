package proxy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/nikships/droidproxy-omarchy/internal/grok"
	"github.com/nikships/droidproxy-omarchy/internal/journal"
	"github.com/nikships/droidproxy-omarchy/internal/logx"
	"github.com/nikships/droidproxy-omarchy/internal/meta"
)

// forwardRequest relays one request to CLIProxyAPI. obs is nil unless the
// request journal observes this request.
func (p *Proxy) forwardRequest(method, path, version string, headers [][2]string, body string, client net.Conn, obs *journal.Observation) {
	defer obs.Finish(journal.EndCancelled)
	target, err := p.dialBackend()
	if err != nil {
		logx.Logf("[ThinkingProxy] Target connection failed: %v", err)
		obs.Finish(journal.EndBackendUnreachable)
		sendError(client, 502, "Bad Gateway")
		return
	}
	defer target.Close()

	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s\r\n", method, path, version)
	excluded := map[string]bool{
		"content-length": true, "host": true, "transfer-encoding": true,
	}
	for _, h := range headers {
		name := strings.ToLower(h[0])
		// Observed responses must arrive uncompressed so usage can be read.
		if excluded[name] || (obs != nil && name == "accept-encoding") {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	fmt.Fprintf(&b, "Host: %s:%d\r\n", p.targetHost(), p.targetPort())
	b.WriteString("Connection: close\r\n")
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(body))
	b.WriteString(body)

	if _, err := io.WriteString(target, b.String()); err != nil {
		logx.Logf("[ThinkingProxy] Send error: %v", err)
		obs.Finish(journal.EndSendFailed)
		return
	}
	streamProxy(target, client, obs)
}

func (p *Proxy) forwardToGrok(method, path, version string, headers [][2]string, body, model string, client net.Conn) {
	token, err := p.resolveGrokToken()
	if err != nil {
		logx.Logf("[ThinkingProxy] Grok auth error: %s", err.Error())
		status, message := grokAuthHTTPStatus(err)
		sendError(client, status, message)
		return
	}
	p.sendGrokUpstream(method, path, version, headers, body, model, token, client)
}

func (p *Proxy) resolveGrokToken() (string, error) {
	if p.GrokAccessToken != nil {
		return p.GrokAccessToken()
	}
	token, authErr := grok.AccessToken()
	if authErr != nil {
		return "", authErr
	}
	return token, nil
}

func grokAuthHTTPStatus(err error) (int, string) {
	if ae, ok := err.(*grok.AuthError); ok {
		switch ae.Kind {
		case grok.AuthErrNotLoggedIn:
			return 401, "Not logged in to Grok. Connect Grok in DroidProxy settings."
		case grok.AuthErrReauthRequired:
			return 401, ae.Error()
		}
	}
	return 502, "Grok authentication failed: " + err.Error()
}

func (p *Proxy) sendGrokUpstream(method, path, version string, headers [][2]string, body, model, accessToken string, client net.Conn) {
	host := grok.UpstreamHost(model)
	upstreamPath := grok.NormalizeUpstreamPath(path)
	target, err := p.dialTLS(host)
	if err != nil {
		logx.Logf("[ThinkingProxy] Connection to %s failed: %v", host, err)
		sendError(client, 502, "Bad Gateway - Could not connect to "+host)
		return
	}
	defer target.Close()

	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s\r\n", method, upstreamPath, version)
	for _, h := range grok.FilterClientHeaders(headers) {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	fmt.Fprintf(&b, "Host: %s\r\n", host)
	fmt.Fprintf(&b, "Authorization: Bearer %s\r\n", accessToken)
	for _, h := range grok.UpstreamAuthHeaders(model) {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	b.WriteString("Content-Type: application/json\r\n")
	b.WriteString("Accept-Encoding: identity\r\n")
	b.WriteString("Connection: close\r\n")
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(body))
	b.WriteString(body)

	logx.Debugf("FORWARD GROK: %s %s -> %s", method, upstreamPath, host)
	if _, err := io.WriteString(target, b.String()); err != nil {
		logx.Logf("[ThinkingProxy] Send error to %s: %v", host, err)
		return
	}
	p.relayUpstreamResponse(target, client, "Grok", true, model)
}

func (p *Proxy) forwardToMeta(method, path, version string, headers [][2]string, body string, client net.Conn) {
	apiKey, accountID, ok := p.resolveMetaServingAccount()
	if !ok {
		logx.Logf("[ThinkingProxy] Error: No active Meta Muse API key found")
		sendError(client, 401, "No active Meta Muse API key found. Connect Meta Muse in DroidProxy settings.")
		return
	}

	host := meta.APIHost
	upstreamPath := meta.UpstreamPath(path)
	target, err := p.dialTLS(host)
	if err != nil {
		logx.Logf("[ThinkingProxy] Connection to %s failed: %v", host, err)
		sendError(client, 502, "Bad Gateway - Could not connect to "+host)
		return
	}
	defer target.Close()

	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s\r\n", method, upstreamPath, version)
	for _, h := range meta.HeadersForForwarding(headers) {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	fmt.Fprintf(&b, "Host: %s\r\n", host)
	fmt.Fprintf(&b, "Authorization: Bearer %s\r\n", apiKey)
	b.WriteString("Content-Type: application/json\r\n")
	b.WriteString("Accept-Encoding: identity\r\n")
	b.WriteString("Connection: close\r\n")
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(body))
	b.WriteString(body)

	logx.Debugf("FORWARD META: %s %s -> %s", method, upstreamPath, host)
	if _, err := io.WriteString(target, b.String()); err != nil {
		logx.Logf("[ThinkingProxy] Send error to %s: %v", host, err)
		return
	}
	p.relayMetaResponse(target, client, accountID)
}

// resolveMetaServingAccount returns the API key and account id of the first
// usable Meta account. Responses TLS-forward uses one key (no per-request
// failover on this path); Completions fail over through CLIProxyAPI instead.
func (p *Proxy) resolveMetaServingAccount() (apiKey, accountID string, ok bool) {
	if p.MetaAPIKey != nil {
		key, keyOK := p.MetaAPIKey()
		if !keyOK {
			return "", "", false
		}
		return key, "", true
	}
	now := time.Now()
	for _, a := range meta.Shared().Accounts() {
		if a.Disabled || a.Credentials.APIKey == "" {
			continue
		}
		if meta.APIKeyExpiredAt(a.Credentials.APIKeyExpiresAt, now) {
			continue
		}
		return a.Credentials.APIKey, a.ID, true
	}
	return "", "", false
}

// relayMetaResponse streams the Meta upstream response to the client while
// sniffing `response.subscription_usage` SSE events into the Meta usage
// store. Relayed bytes pass through unchanged; only the serving account ever
// gets observations.
func (p *Proxy) relayMetaResponse(target, client net.Conn, accountID string) {
	record := p.MetaUsageRecorder
	if record == nil {
		record = func(id string, snapshot meta.UsageSnapshot) {
			meta.SharedUsageStore().Record(id, snapshot)
		}
	}
	pending := ""
	now := time.Now()
	buf := make([]byte, readChunkSize)
	for {
		n, err := target.Read(buf)
		if n > 0 {
			if accountID != "" {
				var snapshots []meta.UsageSnapshot
				pending, snapshots = meta.ScanUsageChunk(buf[:n], pending, now)
				for _, snapshot := range snapshots {
					record(accountID, snapshot)
					logx.Debugf("META USAGE: window=%.0f%% weekly=%.0f%%",
						snapshot.WindowUsedPercent, snapshot.WeeklyUsedPercent)
				}
			}
			if _, werr := client.Write(buf[:n]); werr != nil {
				logx.Logf("[ThinkingProxy] Send Meta response error: %v", werr)
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				logx.Logf("[ThinkingProxy] Receive Meta response error: %v", err)
			}
			return
		}
	}
}

func (p *Proxy) relayUpstreamResponse(target, client net.Conn, label string, rewriteGrokNativeToolCalls bool, model string) {
	if rewriteGrokNativeToolCalls {
		p.accumulateAndRewriteGrokResponse(target, client, label, model)
		return
	}
	streamProxy(target, client, nil)
}

func (p *Proxy) accumulateAndRewriteGrokResponse(target, client net.Conn, label, model string) {
	var accumulated []byte
	buf := make([]byte, readChunkSize)
	for {
		n, err := target.Read(buf)
		if n > 0 {
			accumulated = append(accumulated, buf[:n]...)
			if len(accumulated) > grokRewriteBufferLimit {
				logx.Debugf("GROK REWRITE ABORTED: response exceeded %d bytes; relaying unchanged", grokRewriteBufferLimit)
				if _, werr := client.Write(accumulated); werr != nil {
					logx.Logf("[ThinkingProxy] Send %s response error: %v", label, werr)
					return
				}
				streamProxy(target, client, nil)
				return
			}
		}
		if err == io.EOF {
			p.sendRewrittenGrokResponse(accumulated, client, label, model)
			return
		}
		if err != nil {
			logx.Logf("[ThinkingProxy] Receive %s response error: %v", label, err)
			if len(accumulated) > 0 {
				p.sendRewrittenGrokResponse(accumulated, client, label, model)
			}
			return
		}
	}
}

func (p *Proxy) sendRewrittenGrokResponse(raw []byte, client net.Conn, label, model string) {
	afterTools := grok.RewriteHTTPResponse(raw)
	rewritten := grok.RewriteAccessErrorHTTPResponse(afterTools, model)
	if string(rewritten) != string(raw) {
		logx.Debugf("REWROTE %s GROK RESPONSE (native tool markup, EndFeatureRun repair, and/or access error)", label)
		logx.Logf("[ThinkingProxy] Rewrote %s Grok response (native tool markup, EndFeatureRun repair, and/or access error)", label)
	}
	if _, err := client.Write(rewritten); err != nil {
		logx.Logf("[ThinkingProxy] Send %s rewritten response error: %v", label, err)
	}
}

// streamProxy copies the response unchanged. obs sees each chunk after the
// client write returned, with the bytes the client accepted.
func streamProxy(from, to net.Conn, obs *journal.Observation) {
	buf := make([]byte, readChunkSize)
	for {
		n, err := from.Read(buf)
		readAt := time.Now()
		if n > 0 {
			if written, werr := to.Write(buf[:n]); werr != nil {
				logx.Logf("[ThinkingProxy] Send response error: %v", werr)
				obs.WriteFailed(buf[:n], written, readAt)
				return
			}
			obs.Delivered(buf[:n], readAt)
		}
		if err != nil {
			if err != io.EOF {
				logx.Logf("[ThinkingProxy] Receive response error: %v", err)
				obs.Finish(journal.EndReadError)
			} else {
				obs.Finish(journal.EndEOF)
			}
			return
		}
	}
}

func sendJSON(conn net.Conn, statusCode int, body []byte) {
	headers := fmt.Sprintf(
		"HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nCache-Control: no-store\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
		statusCode, http.StatusText(statusCode), len(body),
	)
	_, _ = conn.Write(append([]byte(headers), body...))
}

func sendError(conn net.Conn, statusCode int, message string) {
	body := []byte(message)
	headers := fmt.Sprintf(
		"HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
		statusCode, message, len(body),
	)
	_, _ = conn.Write(append([]byte(headers), body...))
}
