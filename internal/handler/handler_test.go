package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"vihi-share-link-service/internal/config"
)

func newTestHandler() *Handler {
	return New(&config.Config{
		Share: config.ShareConfig{
			BaseURL:                 "https://vihi.neosenth.com",
			HomepageRedirectURL:     "https://neosenth.com",
			RateLimitCreatePerMin:   100,
			RateLimitRedirectPerMin: 100,
			RateLimitPreviewPerMin:  100,
			MaxCreateBodyBytes:      1024,
		},
		Dependencies: config.DependenciesConfig{
			ShareCreateAuthEnabled: true,
		},
	}, nil, nil, nil, nil, nil, nil)
}

func TestPostShortLinksRequiresAuth(t *testing.T) {
	h := newTestHandler()
	req := httptest.NewRequest(http.MethodPost, "/api/short-links", nil)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected status %d, got %d", http.StatusUnauthorized, rec.Code)
	}
}

func TestRedirectRejectsInvalidCode(t *testing.T) {
	h := newTestHandler()
	req := httptest.NewRequest(http.MethodGet, "/s/not-valid-code!", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, rec.Code)
	}
}

func TestClientIPPrefersForwarded(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.8:12345"
	req.Header.Set("X-Forwarded-For", "203.0.113.10, 10.0.0.1")

	got := clientIP(req)
	if got != "203.0.113.10" {
		t.Fatalf("expected forwarded IP, got %q", got)
	}
}

func TestIsJSONContentTypeAllowsCharset(t *testing.T) {
	if !isJSONContentType("application/json; charset=utf-8") {
		t.Fatal("expected content type with charset to be treated as json")
	}
	if isJSONContentType("text/plain") {
		t.Fatal("expected text/plain not to be treated as json")
	}
}

func TestSanitizePreviewAssetURL(t *testing.T) {
	fallback := "https://vihi.neosenth.com/public/vihi-logo-280px.png"
	tests := []struct {
		name     string
		raw      string
		expected string
	}{
		{
			name:     "allows https asset",
			raw:      "https://cdn.example.com/avatar.png",
			expected: "https://cdn.example.com/avatar.png",
		},
		{
			name:     "falls back on javascript url",
			raw:      "javascript:alert(1)",
			expected: fallback,
		},
		{
			name:     "falls back on relative url",
			raw:      "/avatar.png",
			expected: fallback,
		},
		{
			name:     "falls back on blank url",
			raw:      "",
			expected: fallback,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizePreviewAssetURL(tc.raw, fallback); got != tc.expected {
				t.Fatalf("expected %q, got %q", tc.expected, got)
			}
		})
	}
}
