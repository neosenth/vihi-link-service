package handler

import (
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func (h *Handler) previewAssetURL(raw, fallback string) string {
	assetURL := sanitizePreviewAssetURL(raw, fallback)
	if assetURL == "" {
		return ""
	}
	return h.appendMediaTokenIfNeeded(assetURL)
}

func (h *Handler) appendMediaTokenIfNeeded(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" || !isSafeHTTPURL(clean) {
		return clean
	}

	parsed, err := url.Parse(clean)
	if err != nil || parsed == nil {
		return clean
	}
	if !h.shouldTokenizeMediaHost(parsed.Hostname()) {
		return clean
	}
	if parsed.Query().Get("token") != "" {
		return clean
	}

	token, err := h.generateMediaToken()
	if err != nil || token == "" {
		return clean
	}

	q := parsed.Query()
	q.Set("token", token)
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

func (h *Handler) shouldTokenizeMediaHost(host string) bool {
	normalizedHost := normalizeHost(host)
	if normalizedHost == "" {
		return false
	}

	configuredHost := normalizeHost(h.cfg.Media.CDNDomain)
	if configuredHost != "" {
		return normalizedHost == configuredHost
	}

	return strings.HasPrefix(normalizedHost, "media.")
}

func (h *Handler) generateMediaToken() (string, error) {
	secret := strings.TrimSpace(h.cfg.Media.AuthSecret)
	if secret == "" {
		return "", nil
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"exp": time.Now().Add(6 * time.Hour).Unix(),
		"iat": time.Now().Unix(),
	})
	return token.SignedString([]byte(secret))
}

func normalizeHost(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		if parsed, err := url.Parse(trimmed); err == nil && parsed != nil {
			trimmed = parsed.Hostname()
		}
	}
	return strings.ToLower(strings.TrimSpace(trimmed))
}
