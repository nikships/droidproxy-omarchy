package grok

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestRewrites403ForGrok5Beta(t *testing.T) {
	upstream := `{"error":{"message":"Forbidden","code":"permission_denied"}}`
	raw := httpResponse(403, upstream)
	rewritten := RewriteAccessErrorHTTPResponse(raw, "grok-5-beta")
	if bytes.Equal(rewritten, raw) {
		t.Fatal("expected rewrite")
	}
	body := httpBody(rewritten)
	if !strings.Contains(body, "Grok 5 Beta is unavailable through DroidProxy") {
		t.Errorf("body = %s", body)
	}
	if !strings.Contains(body, "model_not_found") {
		t.Errorf("body missing model_not_found: %s", body)
	}
	if !strings.HasPrefix(string(rewritten), "HTTP/1.1 403") {
		t.Errorf("status line = %q", string(rewritten[:min(40, len(rewritten))]))
	}
}

func TestRewrites404ThatMentionsTheModel(t *testing.T) {
	upstream := `{"error":{"message":"The model grok-5-beta does not exist or you do not have access to it"}}`
	raw := httpResponse(404, upstream)
	body := httpBody(RewriteAccessErrorHTTPResponse(raw, "grok-5-beta"))
	if !strings.Contains(body, "Grok 5 Beta is unavailable through DroidProxy") {
		t.Errorf("body = %s", body)
	}
}

func TestMessageCarriesUpstreamTextWithoutClaimingNoAccess(t *testing.T) {
	upstream := `{"error":"The model grok-5-beta does not exist or your team 00000000-0000-0000-0000-000000000000 does not have access to it.","code":"not-found"}`
	want := "Grok 5 Beta is unavailable through DroidProxy (HTTP 404). Upstream said: The model grok-5-beta does not exist or your team 00000000-0000-0000-0000-000000000000 does not have access to it. DroidProxy reaches Grok through xAI's SuperGrok chat proxy. That proxy may not offer Grok 5 Beta to this sign-in, even when the model works for you in Grok Build, which uses a separate service by default. You can switch to DroidProxy: Grok 4.7 or DroidProxy: Grok 4.7 Fast."
	if got := errorMessage(t, 404, upstream); got != want {
		t.Errorf("message = %q", got)
	}
}

func TestMessageReadsNestedAndPlainUpstreamText(t *testing.T) {
	nested := errorMessage(t, 403, `{"error":{"message":"Forbidden","code":"permission_denied"}}`)
	if !strings.HasPrefix(nested, "Grok 5 Beta is unavailable through DroidProxy (HTTP 403). Upstream said: Forbidden. DroidProxy reaches") {
		t.Errorf("nested = %q", nested)
	}
	plain := errorMessage(t, 403, "blocked by\n  policy\n")
	if !strings.HasPrefix(plain, "Grok 5 Beta is unavailable through DroidProxy (HTTP 403). Upstream said: blocked by policy. DroidProxy reaches") {
		t.Errorf("plain = %q", plain)
	}
	unknownShape := errorMessage(t, 403, `{"reason":"quota"}`)
	if !strings.Contains(unknownShape, `Upstream said: {"reason":"quota"}.`) {
		t.Errorf("unknown shape = %q", unknownShape)
	}
}

func TestMessageOmitsEmptyUpstreamAndCapsLongText(t *testing.T) {
	empty := errorMessage(t, 403, "")
	if !strings.HasPrefix(empty, "Grok 5 Beta is unavailable through DroidProxy (HTTP 403). DroidProxy reaches") {
		t.Errorf("empty = %q", empty)
	}
	long := errorMessage(t, 403, strings.Repeat("a", 2000))
	if !strings.Contains(long, "Upstream said: "+strings.Repeat("a", 600)+"… DroidProxy reaches") {
		t.Errorf("long = %q", long)
	}
}

func TestLeaves200Unchanged(t *testing.T) {
	raw := httpResponse(200, `{"id":"resp_1","output":[]}`)
	if got := RewriteAccessErrorHTTPResponse(raw, "grok-5-beta"); !bytes.Equal(got, raw) {
		t.Errorf("rewrote 200: %s", got)
	}
}

func TestLeavesGrok47ErrorsUnchanged(t *testing.T) {
	raw := httpResponse(403, `{"error":{"message":"Forbidden"}}`)
	if got := RewriteAccessErrorHTTPResponse(raw, "grok-4.7"); !bytes.Equal(got, raw) {
		t.Errorf("rewrote grok-4.7 403: %s", got)
	}
}

func TestLeavesUnrelated400Unchanged(t *testing.T) {
	raw := httpResponse(400, `{"error":{"message":"A tool_choice was set on the request but no tools were specified."}}`)
	if got := RewriteAccessErrorHTTPResponse(raw, "grok-5-beta"); !bytes.Equal(got, raw) {
		t.Errorf("rewrote unrelated 400: %s", got)
	}
}

func TestLeavesValidation400ThatNamesGrok5BetaUnchanged(t *testing.T) {
	raw := httpResponse(400, `{"error":{"message":"A parameter is unsupported for grok-5-beta"}}`)
	if got := RewriteAccessErrorHTTPResponse(raw, "grok-5-beta"); !bytes.Equal(got, raw) {
		t.Errorf("rewrote validation 400 that names grok-5-beta: %s", got)
	}
}

func TestLeaves401ExpiredTokenUnchanged(t *testing.T) {
	raw := httpResponse(401, `{"error":{"message":"Not authorized: access token expired","code":"invalid_token"}}`)
	if got := RewriteAccessErrorHTTPResponse(raw, "grok-5-beta"); !bytes.Equal(got, raw) {
		t.Errorf("rewrote 401 expired token: %s", got)
	}
}

func TestLeavesNonModel400ContainingNotFoundUnchanged(t *testing.T) {
	raw := httpResponse(400, `{"error":{"message":"tool_choice function Read not found"}}`)
	if got := RewriteAccessErrorHTTPResponse(raw, "grok-5-beta"); !bytes.Equal(got, raw) {
		t.Errorf("rewrote non-model 400 containing not found: %s", got)
	}
}

func TestRewrites404ThatSaysTheModelWasNotFound(t *testing.T) {
	upstream := `{"error":{"message":"The model grok-5-beta was not found"}}`
	raw := httpResponse(404, upstream)
	body := httpBody(RewriteAccessErrorHTTPResponse(raw, "grok-5-beta"))
	if !strings.Contains(body, "Grok 5 Beta is unavailable through DroidProxy") {
		t.Errorf("body = %s", body)
	}
}

func TestRewrites400WhenBodySaysModelNotFound(t *testing.T) {
	raw := httpResponse(400, `{"error":{"code":"model_not_found","message":"unknown model"}}`)
	body := httpBody(RewriteAccessErrorHTTPResponse(raw, "grok-5-beta"))
	if !strings.Contains(body, "Grok 5 Beta is unavailable through DroidProxy") {
		t.Errorf("body = %s", body)
	}
}

func TestShouldRewriteOnlyGrok5Beta(t *testing.T) {
	if !ShouldRewriteAccessError("grok-5-beta") {
		t.Error("expected grok-5-beta")
	}
	if ShouldRewriteAccessError("grok-4.7") {
		t.Error("did not expect grok-4.7")
	}
	if ShouldRewriteAccessError("") {
		t.Error("did not expect empty model")
	}
}

func httpResponse(status int, body string) []byte {
	phrase := "Error"
	if status == 200 {
		phrase = "OK"
	}
	header := fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", status, phrase, len(body))
	return append([]byte(header), body...)
}

func errorMessage(t *testing.T, status int, body string) string {
	t.Helper()
	rewritten := httpBody(RewriteAccessErrorHTTPResponse(httpResponse(status, body), "grok-5-beta"))
	errObj, _ := decodeJSONMap([]byte(rewritten))["error"].(map[string]any)
	message, ok := errObj["message"].(string)
	if !ok {
		t.Fatalf("no error.message in %q", rewritten)
	}
	return message
}

func httpBody(raw []byte) string {
	idx := bytes.Index(raw, []byte("\r\n\r\n"))
	if idx < 0 {
		return ""
	}
	return string(raw[idx+4:])
}
