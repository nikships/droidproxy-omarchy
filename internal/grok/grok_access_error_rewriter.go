package grok

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// RefusalGuidance follows the upstream text when Grok 5 Beta is refused. The
// same 404 covers an unknown model id and a team without access, and the Grok
// Build app grants the beta on a separate service, so it does not claim the
// account lacks access.
const RefusalGuidance = "DroidProxy reaches Grok through xAI's SuperGrok chat proxy. That proxy may not offer Grok 5 Beta to this sign-in, even when the model works for you in Grok Build, which uses a separate service by default. You can switch to DroidProxy: Grok 4.7 or DroidProxy: Grok 4.7 Fast."

// maxUpstreamDetailLength caps the upstream text copied into error.message.
const maxUpstreamDetailLength = 600

var accessDeniedStatuses = map[int]struct{}{
	400: {}, 403: {}, 404: {}, 422: {},
}

var modelFailureNeedles = []string{
	"unknown model", "model_not_found", "unsupported model", "invalid model",
}

var modelEntitlementNeedles = []string{
	"does not exist", "no access", "not entitled", "not enabled",
	"not found", "not available",
}

// RewriteAccessErrorHTTPResponse rewrites a complete HTTP error for
// grok-5-beta when upstream refused the model. Returns the original bytes
// when unchanged.
func RewriteAccessErrorHTTPResponse(raw []byte, model string) []byte {
	if !ShouldRewriteAccessError(model) {
		return raw
	}
	parsed := splitHTTPResponse(raw)
	if parsed == nil {
		return raw
	}
	if _, ok := accessDeniedStatuses[parsed.statusCode]; !ok {
		return raw
	}

	body := parsed.body
	if parsed.isChunked {
		decoded, ok := decodeChunkedBody(body)
		if !ok {
			return raw
		}
		body = decoded
	}
	bodyText := ""
	if utf8.Valid(body) {
		bodyText = string(body)
	}
	// Any 403 on grok-5-beta is treated as a refusal. 401 is left
	// alone (expired token). 400/404/422 need a model-entitlement phrase,
	// not just the model id in the body.
	if parsed.statusCode != 403 && !LooksLikeMissingAccess(bodyText) {
		return raw
	}

	rewrittenBody := rewrittenAccessErrorJSON(bodyText, parsed.statusCode)
	headers := make([][2]string, 0, len(parsed.headers)+1)
	for _, h := range parsed.headers {
		if strings.ToLower(h[0]) == "content-type" {
			continue
		}
		headers = append(headers, h)
	}
	headers = append(headers, [2]string{"Content-Type", "application/json"})
	return buildHTTPResponse(parsed.statusLine, headers, rewrittenBody, false)
}

// ShouldRewriteAccessError is true only for grok-5-beta requests.
func ShouldRewriteAccessError(model string) bool {
	return model == BetaModelID
}

// LooksLikeMissingAccess reports whether an upstream error body looks like a
// model-access denial rather than a request-shape 400.
func LooksLikeMissingAccess(body string) bool {
	lower := strings.ToLower(body)
	for _, needle := range modelFailureNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	mentionsModel := strings.Contains(lower, BetaModelID)
	if !mentionsModel {
		return false
	}
	for _, needle := range modelEntitlementNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func rewrittenAccessErrorJSON(original string, status int) string {
	payload := map[string]any{
		"error": map[string]any{
			"message": refusalMessage(original, status),
			"type":    "invalid_request_error",
			"code":    "model_not_found",
			"param":   "model",
		},
		"status": status,
	}
	if original != "" {
		if obj := decodeJSONAny([]byte(original)); obj != nil {
			payload["upstream"] = obj
		}
	}
	out, ok := marshalJSONCompact(payload)
	if !ok {
		return `{"error":{"message":"` + RefusalGuidance + `","code":"model_not_found"}}`
	}
	return out
}

// refusalMessage puts the upstream text first: Droid shows only error.message.
func refusalMessage(original string, status int) string {
	prefix := fmt.Sprintf("Grok 5 Beta is unavailable through DroidProxy (HTTP %d)", status)
	detail := upstreamDetail(original)
	if detail == "" {
		return prefix + ". " + RefusalGuidance
	}
	ending := "."
	for _, mark := range []string{".", "!", "?", "…"} {
		if strings.HasSuffix(detail, mark) {
			ending = ""
			break
		}
	}
	return prefix + ". Upstream said: " + detail + ending + " " + RefusalGuidance
}

// upstreamDetail returns readable text from {"error":"…"},
// {"error":{"message":"…"}}, {"message":"…"}, or a plain-text body, on one line.
func upstreamDetail(original string) string {
	text := original
	if obj := decodeJSONMap([]byte(original)); obj != nil {
		nested, _ := obj["error"].(map[string]any)
		for _, candidate := range []any{obj["error"], nested["message"], obj["message"], obj["detail"], obj["msg"]} {
			if found, ok := candidate.(string); ok && strings.TrimSpace(found) != "" {
				text = found
				break
			}
		}
	}
	collapsed := strings.Join(strings.Fields(text), " ")
	if runes := []rune(collapsed); len(runes) > maxUpstreamDetailLength {
		return string(runes[:maxUpstreamDetailLength]) + "…"
	}
	return collapsed
}
