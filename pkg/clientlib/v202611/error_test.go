package v202611

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestParseErrorResponseIncludesStatusAndRequestDetails(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header:     make(http.Header),
		Body: io.NopCloser(strings.NewReader(
			`{"error":{"code":"INVALID_TOKEN","message":"invalid token"},"requestId":"req-123","requestTime":"2026-12-07T23:01:45Z"}`,
		)),
	}

	got := ParseErrorResponse(resp)
	for _, want := range []string{
		"HTTP 401 Unauthorized",
		"code=INVALID_TOKEN",
		"message=invalid token",
		"requestId=req-123",
		"requestTime=2026-12-07T23:01:45Z",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ParseErrorResponse() = %q, want it to contain %q", got, want)
		}
	}
}

func TestParseErrorResponseReadsRequestDetailsFromHeaders(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusBadGateway,
		Header: http.Header{
			"X-Request-Id":   []string{"req-header"},
			"X-Request-Time": []string{"2026-12-07T23:01:45Z"},
		},
		Body: io.NopCloser(strings.NewReader("upstream unavailable")),
	}

	got := ParseErrorResponse(resp)
	for _, want := range []string{
		"HTTP 502 Bad Gateway",
		"message=upstream unavailable",
		"requestId=req-header",
		"requestTime=2026-12-07T23:01:45Z",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ParseErrorResponse() = %q, want it to contain %q", got, want)
		}
	}
}
