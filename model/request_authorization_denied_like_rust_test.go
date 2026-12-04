package model

import (
	"encoding/base64"
	"errors"
	"net/http"
	"testing"

	"codex_go/codexapi"
)

// TestRequestAuthorizationDeniedSubreasonLikeRust ports Rust #65570's
// `map_api_error_attributes_only_coded_request_authorization_denials`: only a
// 403 whose provider body carries `request_authorization_denied` gains the
// subreason, and the ordinary unexpected-status error is otherwise untouched.
func TestRequestAuthorizationDeniedSubreasonLikeRust(t *testing.T) {
	const detail = "The request could not be authorized"
	providerError := `{"type":"invalid_request_error","code":"request_authorization_denied","message":"` + detail + `"}`
	cases := []struct {
		name   string
		status int
		body   string
		header string
		want   codexapi.CodexErrorSubreason
	}{
		{name: "coded detail", status: http.StatusForbidden, body: `{"detail":"` + detail + `","error":` + providerError + `}`, want: codexapi.SubreasonRequestAuthorizationDenied},
		{name: "coded error object", status: http.StatusForbidden, body: `{"type":"error","status":403,"error":` + providerError + `}`, want: codexapi.SubreasonRequestAuthorizationDenied},
		// Rust requires the provider body's own code: an identity header alone
		// never attributes the denial.
		{name: "identity header only", status: http.StatusForbidden, body: `{"error":{"message":"denied"}}`, header: providerError},
		{name: "identity header over another body code", status: http.StatusForbidden, body: `{"error":{"code":"other_code","message":"denied"}}`, header: providerError},
		{name: "uncoded detail", status: http.StatusForbidden, body: `{"detail":"Forbidden"}`},
		{name: "uncoded empty error", status: http.StatusForbidden, body: `{"detail":"` + detail + `"}`},
		{name: "coded unauthorized", status: http.StatusUnauthorized, body: `{"detail":"` + detail + `","error":` + providerError + `}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			if tc.header != "" {
				headers.Set("x-error-json", base64.StdEncoding.EncodeToString([]byte(tc.header)))
			}
			err := responsesHTTPError(OpenAIProviderName, tc.status, headers, []byte(tc.body))
			var responsesErr *ResponsesAPIError
			if !errors.As(err, &responsesErr) {
				t.Fatalf("error = %T, want the unexpected-status error", err)
			}
			if responsesErr.StatusCode != tc.status || responsesErr.Body != tc.body {
				t.Fatalf("unexpected-status error = %+v", responsesErr)
			}
			if got := responsesErr.ErrorSubreason(); got != tc.want {
				t.Fatalf("subreason = %q, want %q", got, tc.want)
			}
		})
	}
}
