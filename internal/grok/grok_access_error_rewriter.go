package grok

import (
	"strings"
	"unicode/utf8"
)

// MissingBetaAccessMessage is shown when SuperGrok OAuth is connected but the
// account has not been granted Grok 5 Beta.
const MissingBetaAccessMessage = "This Grok account does not have Grok 5 Beta access. xAI currently grants grok-5-beta only to accounts in the Grok Build beta (it draws from the weekly SuperGrok pool). Use DroidProxy: Grok 4.7 or DroidProxy: Grok 4.7 Fast, or wait until your account is granted the beta."

var accessDeniedStatuses = map[int]struct{}{
	400: {}, 401: {}, 403: {}, 404: {}, 422: {},
}

var accessDeniedNeedles = []string{
	"not found", "does not exist", "no access", "not available",
	"unknown model", "model_not_found", "permission", "forbidden",
	"not authorized", "not entitled", "not enabled",
	"not allowed", "unsupported model", "invalid model",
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
	// 403 on grok-5-beta is treated as missing beta access. Other error
	// statuses need an access-denial phrase, not just the model id in the
	// body (a 400 can name grok-5-beta while describing a validation error).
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
	for _, needle := range accessDeniedNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func rewrittenAccessErrorJSON(original string, status int) string {
	payload := map[string]any{
		"error": map[string]any{
			"message": MissingBetaAccessMessage,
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
		return `{"error":{"message":"` + MissingBetaAccessMessage + `","code":"model_not_found"}}`
	}
	return out
}
