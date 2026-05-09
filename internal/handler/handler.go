package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/time/rate"

	"vihi-share-link-service/internal/codegen"
	"vihi-share-link-service/internal/config"
	"vihi-share-link-service/internal/events"
	"vihi-share-link-service/internal/feedclient"
	"vihi-share-link-service/internal/metrics"
	"vihi-share-link-service/internal/previewcache"
	"vihi-share-link-service/internal/repository"
	"vihi-share-link-service/internal/userclient"
)

// Handler serves HTTP endpoints for short links and redirect.
type Handler struct {
	cfg        *config.Config
	repo       *repository.Repository
	feedClient *feedclient.Client
	userClient *userclient.Client
	cache      *previewcache.Cache
	publisher  *events.Publisher
	metrics    *metrics.Metrics
	limit      *rateLimitStore

	appStoreLookupMu     sync.Mutex
	appStoreLookupURL    string
	appStoreLookupExpiry time.Time
}

// rateLimitStore holds per-IP per-route limiters (in-memory).
type rateLimitStore struct {
	mu          sync.Mutex
	m           map[string]*limitEntry
	create      int
	redirect    int
	preview     int
	cleanupTTL  time.Duration
	lastCleanup time.Time
	opCount     atomic.Uint64
}

type limitEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

func newRateLimitStore(cfg *config.Config) *rateLimitStore {
	return &rateLimitStore{
		m:           make(map[string]*limitEntry),
		create:      cfg.Share.RateLimitCreatePerMin,
		redirect:    cfg.Share.RateLimitRedirectPerMin,
		preview:     cfg.Share.RateLimitPreviewPerMin,
		cleanupTTL:  10 * time.Minute,
		lastCleanup: time.Now(),
	}
}

func (s *rateLimitStore) allow(route, clientIP string, perMin int) bool {
	if perMin <= 0 {
		return true
	}
	key := route + ":" + clientIP
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	lim, ok := s.m[key]
	if !ok {
		lim = &limitEntry{
			limiter:  rate.NewLimiter(rate.Every(time.Minute/time.Duration(perMin)), perMin),
			lastSeen: now,
		}
		s.m[key] = lim
	}
	lim.lastSeen = now
	allowed := lim.limiter.Allow()
	if s.opCount.Add(1)%200 == 0 {
		s.sweepExpiredLocked(now)
	}
	return allowed
}

func (s *rateLimitStore) sweepExpiredLocked(now time.Time) {
	if now.Sub(s.lastCleanup) < time.Minute {
		return
	}
	for k, v := range s.m {
		if now.Sub(v.lastSeen) > s.cleanupTTL {
			delete(s.m, k)
		}
	}
	s.lastCleanup = now
}

var shortCodeRe = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)

var publicAssetFiles = map[string]struct{}{
	"vihi-logo-280px.png":           {},
	"vihi-logo-280px-2x.png":        {},
	"get-it-on-google-play.svg":     {},
	"download-on-the-app-store.svg": {},
}

var errShareTargetNotFound = errors.New("share target not found")
var appleAppStoreLookupURL = "https://itunes.apple.com/lookup"

const defaultAppBundleID = "com.neosenth.vihi"

func isValidShortCode(code string) bool {
	return shortCodeRe.MatchString(code)
}

func normalizeCreateTarget(req CreateShortLinkRequest) (string, uuid.UUID, error) {
	contentID := strings.TrimSpace(req.ContentID)
	targetType := strings.TrimSpace(req.TargetType)
	targetID := strings.TrimSpace(req.TargetID)
	if contentID != "" {
		if targetType != "" && targetType != repository.TargetTypeContent {
			return "", uuid.Nil, errors.New("content_id conflicts with target_type")
		}
		if targetID != "" && targetID != contentID {
			return "", uuid.Nil, errors.New("content_id conflicts with target_id")
		}
		targetType = repository.TargetTypeContent
		targetID = contentID
	}
	if targetType == "" {
		return "", uuid.Nil, errors.New("target_type is required")
	}
	switch targetType {
	case repository.TargetTypeContent, repository.TargetTypeProfile:
	default:
		return "", uuid.Nil, errors.New("invalid target_type")
	}
	if targetID == "" {
		if targetType == repository.TargetTypeContent {
			return "", uuid.Nil, errors.New("content_id is required")
		}
		return "", uuid.Nil, errors.New("target_id is required")
	}
	parsedID, err := uuid.Parse(targetID)
	if err != nil {
		if targetType == repository.TargetTypeContent {
			return "", uuid.Nil, errors.New("invalid content_id")
		}
		return "", uuid.Nil, errors.New("invalid target_id")
	}
	return targetType, parsedID, nil
}

// clientIP returns the client IP from X-Forwarded-For or RemoteAddr.
func clientIP(r *http.Request) string {
	for _, h := range []string{"X-Client-IP", "X-Forwarded-For", "X-Real-IP", "X-Envoy-External-Address"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			if h == "X-Forwarded-For" {
				if i := strings.Index(v, ","); i > 0 {
					v = strings.TrimSpace(v[:i])
				}
			}
			if ip := net.ParseIP(v); ip != nil {
				return ip.String()
			}
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if host != "" && net.ParseIP(host) != nil {
		return host
	}
	return r.RemoteAddr
}

// New creates a new handler. feedClient may be nil when FEED_SERVICE_URL is unset; then GET /v/:id returns 503.
func New(cfg *config.Config, repo *repository.Repository, feedClient *feedclient.Client, userClient *userclient.Client, cache *previewcache.Cache, publisher *events.Publisher, m *metrics.Metrics) *Handler {
	return &Handler{
		cfg:        cfg,
		repo:       repo,
		feedClient: feedClient,
		userClient: userClient,
		cache:      cache,
		publisher:  publisher,
		metrics:    m,
		limit:      newRateLimitStore(cfg),
	}
}

// CreateShortLinkRequest is the JSON body for POST /api/short-links.
type CreateShortLinkRequest struct {
	TargetType      string  `json:"target_type,omitempty"`
	TargetID        string  `json:"target_id,omitempty"`
	ContentID       string  `json:"content_id"`
	CreatedByUserID *string `json:"created_by_user_id,omitempty"`
}

// CreateShortLinkResponse is the JSON response.
type CreateShortLinkResponse struct {
	ShortCode string `json:"short_code"`
	ShortURL  string `json:"short_url"`
}

// ResolveShortLinkResponse is the JSON response for resolving a short link
// into a concrete in-app and web target.
type ResolveShortLinkResponse struct {
	ShortCode   string `json:"short_code"`
	TargetType  string `json:"target_type"`
	TargetID    string `json:"target_id,omitempty"`
	ContentID   string `json:"content_id,omitempty"`
	Username    string `json:"username,omitempty"`
	RedirectURL string `json:"redirect_url"`
	AppPath     string `json:"app_path"`
}

// ServeHTTP routes requests.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.metrics != nil {
		h.metrics.IncRequests()
	}
	path := strings.Trim(r.URL.Path, "/")
	parts := strings.SplitN(path, "/", 2)

	switch r.Method {
	case http.MethodGet:
		if path == "favicon.ico" {
			h.serveFavicon(w, r)
			return
		}
		if path == "stores/android" {
			h.serveAndroidStoreRedirect(w, r)
			return
		}
		if path == "stores/ios" {
			h.serveAppleStoreRedirect(w, r)
			return
		}
		if parts[0] == "public" && len(parts) == 2 {
			h.servePublicAsset(w, r, parts[1])
			return
		}
		if path == "metrics" && h.metrics != nil {
			h.metrics.ServeHTTP(w, r)
			return
		}
		if path == "health" {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("ok"))
			return
		}
		if path == "" {
			h.homepageRedirect(w, r)
			return
		}
		// .well-known paths: segment can be ".well-known" or "well-known" depending on normalization
		wellKnown := parts[0] == "well-known" || parts[0] == ".well-known"
		if wellKnown && len(parts) == 2 {
			if parts[1] == "assetlinks.json" {
				h.serveAssetLinks(w)
				return
			}
			if parts[1] == "apple-app-site-association" {
				h.serveAppleAppSiteAssociation(w)
				return
			}
		}
		if strings.HasPrefix(path, "api/short-links/") && strings.HasSuffix(path, "/resolve") {
			apiParts := strings.Split(path, "/")
			if len(apiParts) == 4 && apiParts[1] == "short-links" && apiParts[2] != "" && apiParts[3] == "resolve" {
				if !h.limit.allow("redirect", clientIP(r), h.cfg.Share.RateLimitRedirectPerMin) {
					http.Error(w, "too many requests", http.StatusTooManyRequests)
					return
				}
				h.resolveShortLink(w, r, apiParts[2])
				return
			}
		}
		if parts[0] == "s" && len(parts) == 2 && parts[1] != "" {
			if !h.limit.allow("redirect", clientIP(r), h.cfg.Share.RateLimitRedirectPerMin) {
				http.Error(w, "too many requests", http.StatusTooManyRequests)
				return
			}
			h.redirect(w, r, parts[1])
			return
		}
		if parts[0] == "v" && len(parts) == 2 && parts[1] != "" {
			if !h.limit.allow("preview", clientIP(r), h.cfg.Share.RateLimitPreviewPerMin) {
				http.Error(w, "too many requests", http.StatusTooManyRequests)
				return
			}
			h.serveContentPreview(w, r, parts[1])
			return
		}
		if parts[0] == "u" && len(parts) == 2 && parts[1] != "" {
			if !h.limit.allow("preview", clientIP(r), h.cfg.Share.RateLimitPreviewPerMin) {
				http.Error(w, "too many requests", http.StatusTooManyRequests)
				return
			}
			h.serveProfilePreview(w, r, parts[1])
			return
		}
	case http.MethodPost:
		if path == "api/short-links" {
			if !h.limit.allow("create", clientIP(r), h.cfg.Share.RateLimitCreatePerMin) {
				http.Error(w, "too many requests", http.StatusTooManyRequests)
				return
			}
			h.createShortLink(w, r)
			return
		}
	}

	http.NotFound(w, r)
}

func (h *Handler) createShortLink(w http.ResponseWriter, r *http.Request) {
	authUser, err := h.authenticateCreateRequest(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}

	if !isJSONContentType(r.Header.Get("Content-Type")) {
		if h.metrics != nil {
			h.metrics.IncErrors()
		}
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, h.cfg.Share.MaxCreateBodyBytes)
	var req CreateShortLinkRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	targetType, targetID, err := normalizeCreateTarget(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	switch targetType {
	case repository.TargetTypeContent:
		if err := h.validateContentShareable(r.Context(), targetID); err != nil {
			slog.Debug("create short link: content not public or not found", "content_id", targetID, "error", err)
			http.Error(w, "content not found or not public", http.StatusBadRequest)
			return
		}
	case repository.TargetTypeProfile:
		if err := h.validateProfileShareable(r.Context(), targetID); err != nil {
			slog.Debug("create short link: profile not public or not found", "user_id", targetID, "error", err)
			http.Error(w, "profile not found", http.StatusBadRequest)
			return
		}
	default:
		http.Error(w, "invalid target_type", http.StatusBadRequest)
		return
	}

	var createdBy *uuid.UUID
	if authUser != nil {
		id, parseErr := uuid.Parse(authUser.UserID)
		if parseErr == nil {
			createdBy = &id
		}
	}
	if req.CreatedByUserID != nil {
		id, err := uuid.Parse(strings.TrimSpace(*req.CreatedByUserID))
		if err != nil {
			http.Error(w, "invalid created_by_user_id", http.StatusBadRequest)
			return
		}
		if createdBy != nil && id != *createdBy {
			http.Error(w, "created_by_user_id does not match authenticated user", http.StatusForbidden)
			return
		}
		createdBy = &id
	}

	code, err := codegen.GenerateShortCode(h.cfg.Share.ShortCodeLen)
	if err != nil {
		slog.Error("failed to generate short code", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	link, err := h.repo.Create(r.Context(), targetType, targetID, code, createdBy)
	if err != nil {
		if isUniqueViolation(err) {
			// Retry once with new code (collision)
			code, _ = codegen.GenerateShortCode(h.cfg.Share.ShortCodeLen)
			link, err = h.repo.Create(r.Context(), targetType, targetID, code, createdBy)
		}
		if err != nil {
			if h.metrics != nil {
				h.metrics.IncErrors()
			}
			slog.Error("failed to create share link", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	base := strings.TrimSuffix(h.cfg.Share.BaseURL, "/")
	resp := CreateShortLinkResponse{
		ShortCode: link.Code,
		ShortURL:  base + "/s/" + link.Code,
	}
	if h.publisher != nil {
		if err := h.publisher.PublishShareCreated(r.Context(), link.TargetType, link.TargetID, link.Code); err != nil {
			slog.Warn("publish share created failed", "error", err)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *Handler) redirect(w http.ResponseWriter, r *http.Request, code string) {
	if !isValidShortCode(strings.TrimSpace(code)) {
		http.Error(w, "invalid code", http.StatusBadRequest)
		return
	}
	link, err := h.repo.GetByCode(r.Context(), code)
	if err != nil {
		if h.metrics != nil {
			h.metrics.IncErrors()
		}
		slog.Error("get by code failed", "code", code, "error", err)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if link == nil {
		http.NotFound(w, r)
		return
	}

	h.recordShareClick(r, link)

	redirectURL, err := h.buildRedirectURL(r.Context(), link)
	if err != nil {
		if errors.Is(err, errShareTargetNotFound) {
			http.NotFound(w, r)
			return
		}
		if h.metrics != nil {
			h.metrics.IncErrors()
		}
		slog.Error("build redirect url failed", "code", code, "target_type", link.TargetType, "target_id", link.TargetID, "error", err)
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Location", redirectURL)
	w.WriteHeader(http.StatusFound)
}

func (h *Handler) resolveShortLink(w http.ResponseWriter, r *http.Request, code string) {
	if !isValidShortCode(strings.TrimSpace(code)) {
		http.Error(w, "invalid code", http.StatusBadRequest)
		return
	}
	if h.repo == nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	link, err := h.repo.GetByCode(r.Context(), code)
	if err != nil {
		if h.metrics != nil {
			h.metrics.IncErrors()
		}
		slog.Error("resolve short link get by code failed", "code", code, "error", err)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if link == nil {
		http.NotFound(w, r)
		return
	}

	h.recordShareClick(r, link)

	resolved, err := h.resolveShortLinkTarget(r.Context(), link)
	if err != nil {
		if errors.Is(err, errShareTargetNotFound) {
			http.NotFound(w, r)
			return
		}
		if h.metrics != nil {
			h.metrics.IncErrors()
		}
		slog.Error("resolve short link target failed", "code", code, "target_type", link.TargetType, "target_id", link.TargetID, "error", err)
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(ResolveShortLinkResponse{
		ShortCode:   link.Code,
		TargetType:  resolved.TargetType,
		TargetID:    resolved.TargetID,
		ContentID:   resolved.ContentID,
		Username:    resolved.Username,
		RedirectURL: resolved.RedirectURL,
		AppPath:     resolved.AppPath,
	})
}

// validateContentShareable returns nil if feed share preview exists for the content item.
func (h *Handler) validateContentShareable(ctx context.Context, contentID uuid.UUID) error {
	if h.feedClient == nil {
		return errors.New("feed client unavailable")
	}
	validateCtx, cancel := context.WithTimeout(ctx, h.cfg.Share.ValidateContentTimeout)
	defer cancel()
	preview, err := h.feedClient.GetSharePreviewWithRetry(validateCtx, contentID.String(), 2)
	if err != nil {
		return err
	}
	if preview == nil {
		return errors.New("content not found or not shareable")
	}
	return nil
}

func (h *Handler) validateProfileShareable(ctx context.Context, userID uuid.UUID) error {
	profile, err := h.getProfilePreviewByUserID(ctx, userID.String())
	if err != nil {
		return err
	}
	if profile == nil {
		return errors.New("profile not found or not shareable")
	}
	return nil
}

func (h *Handler) homepageRedirect(w http.ResponseWriter, _ *http.Request) {
	url := strings.TrimSpace(h.cfg.Share.HomepageRedirectURL)
	if url == "" {
		url = "https://neosenth.com"
	}
	if !isSafeHTTPURL(url) {
		url = "https://neosenth.com"
	}
	w.Header().Set("Location", url)
	w.WriteHeader(http.StatusFound)
}

func (h *Handler) serveContentPreview(w http.ResponseWriter, r *http.Request, contentIDStr string) {
	contentID, err := uuid.Parse(strings.TrimSpace(contentIDStr))
	if err != nil {
		http.Error(w, "invalid content id", http.StatusBadRequest)
		return
	}
	if h.feedClient == nil {
		slog.Warn("serveContentPreview: feed client not configured")
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.Dependencies.FeedServiceTimeout)
	defer cancel()
	var preview *feedclient.FeedItem
	if h.cache != nil {
		if cached, stale, found, cacheErr := h.cache.Get(ctx, contentID.String()); cacheErr == nil && found && !stale {
			preview = cached
			if h.metrics != nil {
				h.metrics.IncCacheHit()
			}
		} else if found && stale {
			if h.metrics != nil {
				h.metrics.IncCacheStale()
			}
		}
	}
	if preview == nil {
		if h.metrics != nil {
			h.metrics.IncCacheMiss()
		}
		p, err := h.feedClient.GetSharePreviewWithRetry(ctx, contentID.String(), 2)
		if err != nil {
			// Stale fallback when upstream fails.
			if h.cache != nil {
				if cached, stale, found, cacheErr := h.cache.Get(ctx, contentID.String()); cacheErr == nil && found && stale {
					preview = cached
					if h.metrics != nil {
						h.metrics.IncFeedFallbackServed()
					}
				}
			}
			if preview == nil {
				if h.metrics != nil {
					h.metrics.IncErrors()
				}
				slog.Error("share-preview request failed", "error", err, "content_id", contentID)
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}
		} else {
			preview = p
			if preview != nil && h.cache != nil {
				if cacheErr := h.cache.Set(ctx, contentID.String(), preview); cacheErr != nil {
					slog.Warn("preview cache set failed", "error", cacheErr)
				}
			}
		}
	}
	if preview == nil {
		http.NotFound(w, r)
		return
	}
	webURL := h.buildWebPreviewURL(contentID)
	deepLink := h.buildOpenAppDeepLink(contentID)
	storeFallbackURL := h.buildStoreFallbackURL(webURL, r.UserAgent())
	openTargetURL := html.EscapeString(h.buildPreviewOpenTargetURL(deepLink, storeFallbackURL, r.UserAgent()))
	shouldAttemptDeepLink := h.shouldAttemptPreviewDeepLink(r.UserAgent())
	desktopInstallModalHTML := h.buildDesktopInstallModalHTML()
	fallbackThumbURL := h.buildPublicAssetURL("vihi-logo-280px.png")
	creatorDisplayName := ""
	creatorHandle := ""
	title := "ViHi"
	if preview.Creator != nil {
		creatorDisplayName = strings.TrimSpace(preview.Creator.DisplayName)
		if creatorDisplayName == "" {
			creatorDisplayName = strings.TrimSpace(preview.Creator.Username)
		}
		if preview.Creator.Username != "" {
			creatorHandle = "@" + html.EscapeString(preview.Creator.Username)
		}
		if creatorDisplayName != "" {
			title = "ViHi – " + html.EscapeString(creatorDisplayName)
		}
	}
	if creatorHandle == "" {
		creatorHandle = "Shared on ViHi"
	}
	captionText := strings.TrimSpace(preview.Body)
	if captionText == "" {
		captionText = "Open this post in ViHi."
	}
	caption := html.EscapeString(captionText)
	thumb := html.EscapeString(h.previewAssetURL(preview.ThumbnailURL, fallbackThumbURL))
	avatar := ""
	if preview.Creator != nil {
		avatar = html.EscapeString(h.previewAssetURL(preview.Creator.AvatarURL, ""))
	}
	// Format counts for display (e.g. "1.2K" or plain number)
	likeStr := formatCount(preview.LikeCount)
	commentStr := formatCount(preview.CommentCount)
	shareStr := formatCount(preview.ShareCount)
	statsHTML := `<div class="stats-row">` +
		`<span class="stat-pill">` + likeStr + ` likes</span>` +
		`<span class="stat-pill">` + commentStr + ` comments</span>` +
		`<span class="stat-pill">` + shareStr + ` shares</span>` +
		`</div>`
	gigHTML := ""
	if preview.Gig != nil {
		gigTitle := html.EscapeString(preview.Gig.Title)
		status := html.EscapeString(strings.TrimPrefix(preview.Gig.GigStatus, "GIG_STATUS_"))
		currency := html.EscapeString(preview.Gig.Currency)
		price := formatGigPrice(preview.Gig.EstimatedPrice, preview.Gig.AcceptedPrice, currency)
		gigHTML = `<section class="gig-panel">` +
			`<div class="gig-eyebrow">Service request</div>` +
			`<p class="gig-title">` + gigTitle + `</p>` +
			`<div class="gig-meta">` +
			`<span>` + price + `</span>` +
			`<span>` + status + `</span>` +
			`<span>` + fmt.Sprintf("%d quotes", preview.Gig.QuoteCount) + `</span>` +
			`</div>` +
			`</div>`
	}
	creatorBlock := ""
	if creatorDisplayName != "" || creatorHandle != "" || avatar != "" {
		avatarImg := ""
		if avatar != "" {
			avatarImg = `<img src="` + avatar + `" alt="" class="creator-avatar">`
		}
		creatorBlock = `<div class="creator-row">` +
			avatarImg +
			`<div class="creator-copy">` +
			`<div class="creator-label">Posted by</div>` +
			`<div class="creator-name">` + html.EscapeString(creatorDisplayName) + `</div>` +
			`<div class="creator-handle">` + creatorHandle + `</div>` +
			`</div>` +
			`</div>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	setHTMLSecurityHeaders(w)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <link rel="icon" type="image/x-icon" href="/favicon.ico">
  <meta name="theme-color" content="#f26f33">
  <title>` + title + `</title>
  <meta property="og:title" content="` + title + `">
  <meta property="og:description" content="` + caption + `">
  <meta property="og:image" content="` + thumb + `">
  <meta property="og:url" content="` + html.EscapeString(webURL) + `">
  <style>
    :root { color-scheme: light; }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      min-height: 100vh;
      font-family: Inter, system-ui, -apple-system, Segoe UI, Roboto, Arial, sans-serif;
      background:
        linear-gradient(180deg, #fff7f1 0%, #f7f8fc 54%, #eef2f9 100%);
      color: #111827;
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 18px 12px;
    }
    .card {
      width: 100%;
      max-width: 540px;
      background: rgba(255, 255, 255, 0.92);
      border: 1px solid rgba(255, 255, 255, 0.78);
      border-radius: 28px;
      box-shadow: 0 18px 48px rgba(15, 23, 42, 0.14);
      overflow: hidden;
      backdrop-filter: blur(12px);
    }
    .hero {
      padding: 18px 18px 0;
      background:
        linear-gradient(180deg, #15203b 0%, #0f172a 100%);
    }
    .hero-top {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 12px;
      margin-bottom: 14px;
    }
    .hero-badge {
      display: inline-flex;
      align-items: center;
      padding: 7px 12px;
      border-radius: 999px;
      background: rgba(242, 111, 51, 0.18);
      color: #ff9b66;
      font-size: 0.84rem;
      font-weight: 700;
      letter-spacing: 0.01em;
    }
    .hero-handle {
      color: rgba(255, 255, 255, 0.68);
      font-size: 0.88rem;
      font-weight: 600;
    }
    .thumb-link {
      position: relative;
      display: flex;
      justify-content: center;
      cursor: pointer;
      text-decoration: none;
      margin: 0 auto;
      width: 100%;
    }
    .media-shell {
      position: relative;
      width: min(100%, 420px, calc(clamp(320px, calc(100vh - 290px), 700px) * 9 / 16));
      aspect-ratio: 9 / 16;
      border-radius: 26px;
      overflow: hidden;
      background: #0f172a;
      box-shadow: 0 18px 40px rgba(2, 6, 23, 0.34);
    }
    .thumb {
      width: 100%;
      height: 100%;
      display: block;
      object-fit: cover;
      background: #0f172a;
    }
    .thumb-sheen {
      position: absolute;
      inset: 0;
      background:
        linear-gradient(180deg, rgba(15, 23, 42, 0.12) 0%, rgba(15, 23, 42, 0.42) 100%);
    }
    .logo-overlay {
      position: absolute;
      left: 50%;
      top: 50%;
      transform: translate(-50%, -50%);
      width: clamp(82px, 22vw, 124px);
      pointer-events: none;
      filter: drop-shadow(0 6px 14px rgba(0, 0, 0, 0.35));
      opacity: 0.96;
    }
    .content {
      padding: 18px 18px 20px;
    }
    .creator-row {
      display: flex;
      align-items: center;
      gap: 12px;
      padding: 12px 14px;
      border-radius: 18px;
      background: #fff5ef;
      border: 1px solid #ffe1d2;
    }
    .creator-avatar {
      width: 42px;
      height: 42px;
      border-radius: 50%;
      object-fit: cover;
      flex-shrink: 0;
      box-shadow: 0 8px 18px rgba(242, 111, 51, 0.2);
    }
    .creator-copy {
      min-width: 0;
    }
    .creator-label {
      color: #f26f33;
      font-size: 0.74rem;
      font-weight: 700;
      letter-spacing: 0.04em;
      text-transform: uppercase;
    }
    .creator-name {
      margin-top: 2px;
      color: #111827;
      font-size: 1rem;
      font-weight: 800;
      line-height: 1.2;
    }
    .creator-handle {
      margin-top: 2px;
      color: #64748b;
      font-size: 0.88rem;
      line-height: 1.2;
    }
    .headline {
      margin: 16px 0 0;
      color: #111827;
      font-size: clamp(1.5rem, 2vw, 1.85rem);
      line-height: 1.12;
      font-weight: 900;
      letter-spacing: -0.02em;
    }
    .caption {
      margin: 12px 0 0;
      color: #475569;
      font-size: 1rem;
      line-height: 1.55;
      word-break: break-word;
    }
    .gig-panel {
      margin-top: 16px;
      padding: 14px 16px;
      border-radius: 20px;
      background: #f8fafc;
      border: 1px solid #e5e7eb;
    }
    .gig-eyebrow {
      color: #f26f33;
      font-size: 0.76rem;
      font-weight: 800;
      letter-spacing: 0.05em;
      text-transform: uppercase;
    }
    .gig-title {
      margin: 8px 0 0;
      color: #111827;
      font-size: 1rem;
      line-height: 1.35;
      font-weight: 800;
    }
    .gig-meta {
      display: flex;
      flex-wrap: wrap;
      gap: 8px;
      margin-top: 12px;
    }
    .gig-meta span,
    .stat-pill {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-height: 34px;
      padding: 0 12px;
      border-radius: 999px;
      background: #ffffff;
      border: 1px solid #e5e7eb;
      color: #334155;
      font-size: 0.84rem;
      font-weight: 700;
    }
    .stats-row {
      display: flex;
      flex-wrap: wrap;
      gap: 8px;
      margin-top: 14px;
    }
	    .open-btn {
	      display: block;
	      width: 100%;
      margin-top: 18px;
      padding: 15px 16px;
      border-radius: 16px;
      text-decoration: none;
      text-align: center;
      font-weight: 700;
	      background: #f26f33;
	      color: #ffffff;
	      box-shadow: 0 14px 28px rgba(242, 111, 51, 0.28);
	    }
	    body.modal-open { overflow: hidden; }
	    .store-modal[hidden] { display: none; }
	    .store-modal {
	      position: fixed;
	      inset: 0;
	      z-index: 30;
	      display: grid;
	      place-items: center;
	      padding: 20px 14px;
	    }
	    .store-modal-backdrop {
	      position: absolute;
	      inset: 0;
	      background: rgba(15, 23, 42, 0.62);
	      backdrop-filter: blur(6px);
	    }
	    .store-modal-card {
	      position: relative;
	      width: min(100%, 420px);
	      border-radius: 24px;
	      background: #ffffff;
	      border: 1px solid rgba(226, 232, 240, 0.9);
	      box-shadow: 0 24px 64px rgba(15, 23, 42, 0.28);
	      padding: 22px 20px 20px;
	      text-align: center;
	    }
	    .store-modal-close {
	      position: absolute;
	      top: 12px;
	      right: 12px;
	      width: 36px;
	      height: 36px;
	      border-radius: 999px;
	      border: 1px solid #e5e7eb;
	      background: #ffffff;
	      color: #111827;
	      font-size: 1.5rem;
	      line-height: 1;
	      cursor: pointer;
	    }
	    .store-modal-eyebrow {
	      margin: 0;
	      color: #f26f33;
	      font-size: 0.82rem;
	      font-weight: 800;
	      letter-spacing: 0.04em;
	      text-transform: uppercase;
	    }
	    .store-modal-title {
	      margin: 8px 0 0;
	      color: #111827;
	      font-size: 1.8rem;
	      font-weight: 900;
	      letter-spacing: -0.03em;
	    }
	    .store-modal-copy {
	      margin: 10px auto 0;
	      max-width: 30ch;
	      color: #475569;
	      font-size: 0.98rem;
	      line-height: 1.5;
	    }
	    .store-modal-actions {
	      display: grid;
	      gap: 12px;
	      margin-top: 18px;
	    }
	    .store-badge-link {
	      display: inline-flex;
	      justify-content: center;
	      align-items: center;
	      text-decoration: none;
	    }
	    .store-badge-image {
	      display: block;
	      width: min(100%, 220px);
	      height: auto;
	    }
	    @media (max-width: 420px) {
	      body { padding: 12px 10px; }
      .hero { padding: 14px 14px 0; }
      .content { padding: 16px 14px 18px; }
      .headline { font-size: 1.35rem; }
      .open-btn { padding: 14px; }
      .media-shell {
        width: min(100%, calc(clamp(280px, calc(100vh - 260px), 620px) * 9 / 16));
      }
    }
  </style>
</head>
<body>
	  <main class="card">
    <section class="hero">
      <div class="hero-top">
        <span class="hero-badge">Video post</span>
        <span class="hero-handle">` + creatorHandle + `</span>
      </div>
	      <a class="thumb-link" href="` + openTargetURL + `" data-open-vihi="1">
        <div class="media-shell">
          <img class="thumb" src="` + thumb + `" alt="Video thumbnail">
          <div class="thumb-sheen"></div>
          <img class="logo-overlay" src="/public/vihi-logo-280px.png" srcset="/public/vihi-logo-280px.png 1x, /public/vihi-logo-280px-2x.png 2x" alt="">
        </div>
      </a>
    </section>
    <section class="content">
      ` + creatorBlock + `
      <h1 class="headline">Watch this post in ViHi</h1>
      <p class="caption">` + caption + `</p>
      ` + gigHTML + `
      ` + statsHTML + `
	      <a class="open-btn" href="` + openTargetURL + `" data-open-vihi="1">Open in ViHi</a>
	    </section>
	  </main>
	  ` + desktopInstallModalHTML + `
	  <script>
		    (function () {
		      var deepLink = ` + fmt.Sprintf("%q", deepLink) + `;
		      var fallbackURL = ` + fmt.Sprintf("%q", storeFallbackURL) + `;
		      var shouldAttemptDeepLink = ` + fmt.Sprintf("%t", shouldAttemptDeepLink) + `;
		      var installModal = document.getElementById("store-modal");
		      function showInstallModal() {
		        if (!installModal) {
		          window.location.href = fallbackURL;
		          return;
		        }
		        installModal.hidden = false;
		        document.body.classList.add("modal-open");
		      }
		      function hideInstallModal() {
		        if (!installModal) return;
		        installModal.hidden = true;
		        document.body.classList.remove("modal-open");
		      }
		      function openVihi(e) {
		        if (e) e.preventDefault();
		        if (!shouldAttemptDeepLink) {
		          showInstallModal();
		          return;
		        }
		        var opened = false;
        var onHidden = function () {
          if (document.hidden) opened = true;
        };
        document.addEventListener("visibilitychange", onHidden, { once: true });
        window.location.href = deepLink;
        window.setTimeout(function () {
          if (!opened && !document.hidden) {
            window.location.href = fallbackURL;
          }
        }, 1200);
      }
	      var links = document.querySelectorAll("[data-open-vihi='1']");
	      for (var i = 0; i < links.length; i++) {
	        links[i].addEventListener("click", openVihi);
	      }
	      if (installModal) {
	        installModal.addEventListener("click", function (event) {
	          if (event.target && event.target.getAttribute("data-dismiss-modal") === "1") {
	            hideInstallModal();
	          }
	        });
	        document.addEventListener("keydown", function (event) {
	          if (event.key === "Escape") {
	            hideInstallModal();
	          }
	        });
	      }
	    })();
	  </script>
</body>
</html>`))
}

func (h *Handler) serveProfilePreview(w http.ResponseWriter, r *http.Request, usernamePath string) {
	username, err := url.PathUnescape(strings.TrimSpace(usernamePath))
	if err != nil || strings.TrimSpace(username) == "" {
		http.Error(w, "invalid username", http.StatusBadRequest)
		return
	}
	profile, err := h.getProfilePreviewByUsername(r.Context(), username)
	if err != nil {
		if h.metrics != nil {
			h.metrics.IncErrors()
		}
		slog.Error("profile share-preview request failed", "username", username, "error", err)
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	if profile == nil {
		http.NotFound(w, r)
		return
	}

	webURL := h.buildProfilePreviewURL(profile.Username)
	deepLink := h.buildOpenProfileAppDeepLink(profile.Username)
	storeFallbackURL := h.buildStoreFallbackURL(webURL, r.UserAgent())
	displayName := strings.TrimSpace(profile.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(profile.Username)
	}
	if displayName == "" {
		displayName = "ViHi"
	}
	bio := strings.TrimSpace(profile.Bio)
	summaryText := fmt.Sprintf(
		"%s followers · %.1f rating · %d gigs",
		formatCount(profile.FollowerCount),
		profile.AvgRating,
		profile.GigsCount,
	)
	metaDescription := bio
	if metaDescription == "" {
		metaDescription = summaryText
	}
	avatarURL := strings.TrimSpace(profile.AvatarURL)
	avatarURL = h.previewAssetURL(avatarURL, h.buildPublicAssetURL("vihi-logo-280px.png"))
	visibleBioHTML := ""
	if bio != "" && bio != summaryText {
		visibleBioHTML = `<p class="bio">` + html.EscapeString(bio) + `</p>`
	}

	title := "ViHi – " + html.EscapeString(displayName)
	description := html.EscapeString(metaDescription)
	usernameText := html.EscapeString(profile.Username)
	avatar := html.EscapeString(avatarURL)
	followers := html.EscapeString(formatCount(profile.FollowerCount))
	rating := html.EscapeString(fmt.Sprintf("%.1f", profile.AvgRating))
	totalRatings := html.EscapeString(fmt.Sprintf("%d ratings", profile.TotalRatings))
	gigsCountLabel := html.EscapeString(fmt.Sprintf("%d gigs", profile.GigsCount))
	openTargetURL := html.EscapeString(h.buildPreviewOpenTargetURL(deepLink, storeFallbackURL, r.UserAgent()))
	shouldAttemptDeepLink := h.shouldAttemptPreviewDeepLink(r.UserAgent())
	desktopInstallModalHTML := h.buildDesktopInstallModalHTML()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	setHTMLSecurityHeaders(w)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <link rel="icon" type="image/x-icon" href="/favicon.ico">
  <meta name="theme-color" content="#f26f33">
	<title>` + title + `</title>
  <meta property="og:title" content="` + title + `">
  <meta property="og:description" content="` + description + `">
  <meta property="og:image" content="` + avatar + `">
  <meta property="og:url" content="` + html.EscapeString(webURL) + `">
  <style>
    :root { color-scheme: light; }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      min-height: 100vh;
      font-family: Inter, system-ui, -apple-system, Segoe UI, Roboto, Arial, sans-serif;
      background:
        linear-gradient(180deg, #fff7f1 0%, #f7f8fc 54%, #eef2f9 100%);
      color: #111827;
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 20px 12px;
    }
    .card {
      width: 100%;
      max-width: 540px;
      background: rgba(255, 255, 255, 0.94);
      border: 1px solid rgba(255, 255, 255, 0.82);
      border-radius: 28px;
      box-shadow: 0 18px 48px rgba(15, 23, 42, 0.14);
      padding: 22px 20px 20px;
      text-align: center;
      backdrop-filter: blur(12px);
    }
    .hero {
      border-radius: 24px;
      padding: 22px 18px 18px;
      background:
        linear-gradient(180deg, #15203b 0%, #0f172a 100%);
      color: #ffffff;
      box-shadow: inset 0 0 0 1px rgba(255,255,255,0.04);
    }
    .avatar {
      width: 110px;
      height: 110px;
      border-radius: 999px;
      object-fit: cover;
      border: 4px solid rgba(255,255,255,0.9);
      box-shadow: 0 16px 30px rgba(242, 111, 51, 0.24);
    }
    .username {
      margin: 12px 0 0;
      color: #ff9b66;
      font-weight: 800;
      font-size: 0.96rem;
    }
    .name {
      margin: 10px 0 0;
      font-size: clamp(1.8rem, 3vw, 2.25rem);
      font-weight: 800;
      color: #ffffff;
      letter-spacing: -0.03em;
    }
    .bio {
      margin: 12px auto 0;
      max-width: 34ch;
      color: rgba(255,255,255,0.78);
      line-height: 1.5;
      word-break: break-word;
      font-size: 0.98rem;
    }
    .summary-line {
      margin: 16px 0 0;
      color: rgba(255,255,255,0.84);
      font-size: 1rem;
      font-weight: 600;
    }
    .stats {
      display: grid;
      grid-template-columns: repeat(3, minmax(0, 1fr));
      gap: 10px;
      margin-top: 18px;
    }
    .stat {
      padding: 14px 10px;
      border-radius: 16px;
      background: #f8fafc;
      border: 1px solid #e5e7eb;
    }
    .stat strong {
      display: block;
      font-size: 1.6rem;
      color: #111827;
      line-height: 1;
    }
    .stat span {
      display: block;
      margin-top: 8px;
      font-size: 0.84rem;
      color: #6b7280;
    }
	    .open-btn {
	      display: block;
	      width: 100%;
      margin-top: 18px;
      padding: 15px 16px;
      border-radius: 16px;
      text-decoration: none;
      text-align: center;
      font-weight: 700;
	      background: #f26f33;
	      color: #ffffff;
	      box-shadow: 0 14px 28px rgba(242, 111, 51, 0.28);
	    }
	    body.modal-open { overflow: hidden; }
	    .store-modal[hidden] { display: none; }
	    .store-modal {
	      position: fixed;
	      inset: 0;
	      z-index: 30;
	      display: grid;
	      place-items: center;
	      padding: 20px 14px;
	    }
	    .store-modal-backdrop {
	      position: absolute;
	      inset: 0;
	      background: rgba(15, 23, 42, 0.62);
	      backdrop-filter: blur(6px);
	    }
	    .store-modal-card {
	      position: relative;
	      width: min(100%, 420px);
	      border-radius: 24px;
	      background: #ffffff;
	      border: 1px solid rgba(226, 232, 240, 0.9);
	      box-shadow: 0 24px 64px rgba(15, 23, 42, 0.28);
	      padding: 22px 20px 20px;
	      text-align: center;
	    }
	    .store-modal-close {
	      position: absolute;
	      top: 12px;
	      right: 12px;
	      width: 36px;
	      height: 36px;
	      border-radius: 999px;
	      border: 1px solid #e5e7eb;
	      background: #ffffff;
	      color: #111827;
	      font-size: 1.5rem;
	      line-height: 1;
	      cursor: pointer;
	    }
	    .store-modal-eyebrow {
	      margin: 0;
	      color: #f26f33;
	      font-size: 0.82rem;
	      font-weight: 800;
	      letter-spacing: 0.04em;
	      text-transform: uppercase;
	    }
	    .store-modal-title {
	      margin: 8px 0 0;
	      color: #111827;
	      font-size: 1.8rem;
	      font-weight: 900;
	      letter-spacing: -0.03em;
	    }
	    .store-modal-copy {
	      margin: 10px auto 0;
	      max-width: 30ch;
	      color: #475569;
	      font-size: 0.98rem;
	      line-height: 1.5;
	    }
	    .store-modal-actions {
	      display: grid;
	      gap: 12px;
	      margin-top: 18px;
	    }
	    .store-badge-link {
	      display: inline-flex;
	      justify-content: center;
	      align-items: center;
	      text-decoration: none;
	    }
	    .store-badge-image {
	      display: block;
	      width: min(100%, 220px);
	      height: auto;
	    }
	    @media (max-width: 460px) {
	      body { padding: 14px 10px; }
      .card { padding: 14px 14px 16px; }
      .hero { padding: 18px 14px 16px; border-radius: 20px; }
      .avatar { width: 92px; height: 92px; }
      .name { font-size: 1.65rem; }
      .stats { gap: 8px; }
      .stat strong { font-size: 1.35rem; }
    }
  </style>
</head>
<body>
  <main class="card">
    <section class="hero">
      <img class="avatar" src="` + avatar + `" alt="">
      <p class="username">@` + usernameText + `</p>
      <p class="name">` + html.EscapeString(displayName) + `</p>
	      ` + visibleBioHTML + `
	      <p class="summary-line">` + html.EscapeString(summaryText) + `</p>
	    </section>
	    <section class="stats">
	      <div class="stat"><strong>` + followers + `</strong><span>Followers</span></div>
	      <div class="stat"><strong>` + rating + `</strong><span>` + totalRatings + `</span></div>
	      <div class="stat"><strong>` + html.EscapeString(fmt.Sprintf("%d", profile.GigsCount)) + `</strong><span>` + gigsCountLabel + `</span></div>
	    </section>
	    <a class="open-btn" href="` + openTargetURL + `" data-open-vihi="1">Open in ViHi</a>
	  </main>
	  ` + desktopInstallModalHTML + `
	  <script>
	    (function () {
	      var deepLink = ` + fmt.Sprintf("%q", deepLink) + `;
	      var fallbackURL = ` + fmt.Sprintf("%q", storeFallbackURL) + `;
	      var shouldAttemptDeepLink = ` + fmt.Sprintf("%t", shouldAttemptDeepLink) + `;
	      var installModal = document.getElementById("store-modal");
	      function showInstallModal() {
	        if (!installModal) {
	          window.location.href = fallbackURL;
	          return;
	        }
	        installModal.hidden = false;
	        document.body.classList.add("modal-open");
	      }
	      function hideInstallModal() {
	        if (!installModal) return;
	        installModal.hidden = true;
	        document.body.classList.remove("modal-open");
	      }
	      function openVihi(e) {
	        if (e) e.preventDefault();
	        if (!shouldAttemptDeepLink) {
	          showInstallModal();
	          return;
	        }
	        var opened = false;
	        var onHidden = function () {
	          if (document.hidden) opened = true;
	        };
        document.addEventListener("visibilitychange", onHidden, { once: true });
        window.location.href = deepLink;
        window.setTimeout(function () {
          if (!opened && !document.hidden) {
            window.location.href = fallbackURL;
          }
        }, 1200);
      }
	      var links = document.querySelectorAll("[data-open-vihi='1']");
	      for (var i = 0; i < links.length; i++) {
	        links[i].addEventListener("click", openVihi);
	      }
	      if (installModal) {
	        installModal.addEventListener("click", function (event) {
	          if (event.target && event.target.getAttribute("data-dismiss-modal") === "1") {
	            hideInstallModal();
	          }
	        });
	        document.addEventListener("keydown", function (event) {
	          if (event.key === "Escape") {
	            hideInstallModal();
	          }
	        });
	      }
	    })();
	  </script>
</body>
</html>`))
}

func (h *Handler) getProfilePreviewByUserID(ctx context.Context, userID string) (*userclient.ProfileSharePreview, error) {
	return h.getProfilePreview(ctx, userID, "")
}

func (h *Handler) getProfilePreviewByUsername(ctx context.Context, username string) (*userclient.ProfileSharePreview, error) {
	return h.getProfilePreview(ctx, "", username)
}

func (h *Handler) getProfilePreview(ctx context.Context, userID, username string) (*userclient.ProfileSharePreview, error) {
	if h.userClient == nil {
		return nil, errors.New("user client unavailable")
	}

	userID = strings.TrimSpace(userID)
	if userID != "" && h.cache != nil {
		if cached, stale, found, cacheErr := h.cache.GetProfile(ctx, userID); cacheErr == nil && found && !stale {
			if h.metrics != nil {
				h.metrics.IncCacheHit()
			}
			return cached, nil
		} else if found && stale {
			if h.metrics != nil {
				h.metrics.IncCacheStale()
			}
		}
	}

	if h.metrics != nil {
		h.metrics.IncCacheMiss()
	}
	requestCtx, cancel := context.WithTimeout(ctx, h.cfg.Dependencies.UserServiceTimeout)
	defer cancel()
	profile, err := h.userClient.GetProfileSharePreview(requestCtx, userID, username)
	if err != nil {
		if userID != "" && h.cache != nil {
			if cached, stale, found, cacheErr := h.cache.GetProfile(ctx, userID); cacheErr == nil && found && stale {
				if h.metrics != nil {
					h.metrics.IncFeedFallbackServed()
				}
				return cached, nil
			}
		}
		return nil, err
	}
	if profile != nil && h.cache != nil && strings.TrimSpace(profile.UserID) != "" {
		if cacheErr := h.cache.SetProfile(ctx, profile.UserID, profile); cacheErr != nil {
			slog.Warn("profile preview cache set failed", "error", cacheErr)
		}
	}
	return profile, nil
}

func formatCount(n int64) string {
	if n <= 0 {
		return "0"
	}
	if n >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	}
	if n >= 1_000 {
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	}
	return fmt.Sprintf("%d", n)
}

func formatGigPrice(estimated, accepted int64, currency string) string {
	c := strings.TrimSpace(currency)
	if c == "" {
		c = "INR"
	}
	if estimated <= 0 && accepted <= 0 {
		return "Negotiable"
	}
	if accepted > 0 {
		return fmt.Sprintf("%s %d", c, accepted)
	}
	return fmt.Sprintf("%s %d", c, estimated)
}

type resolvedShortLinkTarget struct {
	TargetType  string
	TargetID    string
	ContentID   string
	Username    string
	RedirectURL string
	AppPath     string
}

func (h *Handler) buildRedirectURL(ctx context.Context, link *repository.ShareLink) (string, error) {
	resolved, err := h.resolveShortLinkTarget(ctx, link)
	if err != nil {
		return "", err
	}
	return resolved.RedirectURL, nil
}

func (h *Handler) resolveShortLinkTarget(ctx context.Context, link *repository.ShareLink) (*resolvedShortLinkTarget, error) {
	if link == nil {
		return nil, errShareTargetNotFound
	}
	switch link.TargetType {
	case repository.TargetTypeProfile:
		profile, err := h.getProfilePreviewByUserID(ctx, link.TargetID)
		if err != nil {
			return nil, err
		}
		if profile == nil || strings.TrimSpace(profile.Username) == "" {
			return nil, errShareTargetNotFound
		}
		username := strings.TrimSpace(profile.Username)
		return &resolvedShortLinkTarget{
			TargetType:  repository.TargetTypeProfile,
			TargetID:    strings.TrimSpace(link.TargetID),
			Username:    username,
			RedirectURL: h.buildProfilePreviewURL(username),
			AppPath:     buildSharedProfilePath(username),
		}, nil
	case repository.TargetTypeContent:
		contentID := strings.TrimSpace(link.TargetID)
		if link.ContentID != nil {
			contentID = link.ContentID.String()
		}
		if contentID == "" {
			return nil, errShareTargetNotFound
		}
		redirectURL := strings.TrimSuffix(h.cfg.Share.BaseURL, "/") + "/v/" + contentID
		if link.ContentID != nil {
			redirectURL = h.buildWebPreviewURL(*link.ContentID)
		}
		return &resolvedShortLinkTarget{
			TargetType:  repository.TargetTypeContent,
			TargetID:    strings.TrimSpace(link.TargetID),
			ContentID:   contentID,
			RedirectURL: redirectURL,
			AppPath:     buildSharedVideoPath(contentID),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported target type %q", link.TargetType)
	}
}

func (h *Handler) buildWebPreviewURL(contentID uuid.UUID) string {
	return strings.TrimSuffix(h.cfg.Share.BaseURL, "/") + "/v/" + contentID.String()
}

func (h *Handler) buildProfilePreviewURL(username string) string {
	return strings.TrimSuffix(h.cfg.Share.BaseURL, "/") + "/u/" + url.PathEscape(strings.TrimSpace(username))
}

func (h *Handler) buildPublicAssetURL(filename string) string {
	return strings.TrimSuffix(h.cfg.Share.BaseURL, "/") + "/public/" + url.PathEscape(strings.TrimSpace(filename))
}

func (h *Handler) buildDesktopInstallModalHTML() string {
	googleBadgeURL := html.EscapeString(h.buildPublicAssetURL("get-it-on-google-play.svg"))
	appStoreBadgeURL := html.EscapeString(h.buildPublicAssetURL("download-on-the-app-store.svg"))
	return `<div class="store-modal" id="store-modal" hidden>
	  <div class="store-modal-backdrop" data-dismiss-modal="1"></div>
	  <section class="store-modal-card" role="dialog" aria-modal="true" aria-labelledby="store-modal-title">
	    <button class="store-modal-close" type="button" aria-label="Close" data-dismiss-modal="1">&times;</button>
	    <p class="store-modal-eyebrow">Open in ViHi</p>
	    <h2 class="store-modal-title" id="store-modal-title">Get the app</h2>
	    <p class="store-modal-copy">Install ViHi to keep watching, sharing, and opening links right in the app.</p>
	    <div class="store-modal-actions">
	      <a class="store-badge-link" href="/stores/android" rel="noopener noreferrer">
	        <img src="` + googleBadgeURL + `" alt="Get it on Google Play" class="store-badge-image">
	      </a>
	      <a class="store-badge-link" href="/stores/ios" rel="noopener noreferrer">
	        <img src="` + appStoreBadgeURL + `" alt="Download on the App Store" class="store-badge-image">
	      </a>
	    </div>
	  </section>
	</div>`
}

func (h *Handler) buildOpenAppDeepLink(contentID uuid.UUID) string {
	tmpl := strings.TrimSpace(h.cfg.AppLinks.OpenAppDeepLinkTemplate)
	if tmpl == "" {
		tmpl = "vihi://vihi.neosenth.com/v/%s"
	}
	if strings.Contains(tmpl, "%s") {
		return fmt.Sprintf(tmpl, contentID.String())
	}
	return strings.TrimSuffix(tmpl, "/") + "/" + contentID.String()
}

func (h *Handler) buildOpenProfileAppDeepLink(username string) string {
	parsed, err := url.Parse(strings.TrimSpace(h.cfg.Share.BaseURL))
	host := "vihi.neosenth.com"
	if err == nil && parsed != nil && strings.TrimSpace(parsed.Host) != "" {
		host = strings.TrimSpace(parsed.Host)
	}
	return "vihi://" + host + buildSharedProfilePath(username)
}

func buildViewProfilePath(userID string) string {
	return "/viewProfile/" + url.PathEscape(strings.TrimSpace(userID))
}

func buildSharedProfilePath(username string) string {
	return "/u/" + url.PathEscape(strings.TrimSpace(username))
}

func buildSharedVideoPath(contentID string) string {
	return "/v/" + url.PathEscape(strings.TrimSpace(contentID))
}

func isIOSUserAgent(ua string) bool {
	u := strings.ToLower(ua)
	return strings.Contains(u, "iphone") || strings.Contains(u, "ipad") || strings.Contains(u, "ipod")
}

func isAndroidUserAgent(ua string) bool {
	return strings.Contains(strings.ToLower(ua), "android")
}

func (h *Handler) resolveAndroidPlayStoreURL() string {
	if u := strings.TrimSpace(h.cfg.AppLinks.AndroidPlayStoreURL); u != "" {
		return u
	}
	pkg := strings.TrimSpace(h.cfg.AppLinks.AndroidPackageName)
	if pkg == "" {
		pkg = defaultAppBundleID
	}
	if pkg != "" {
		return "https://play.google.com/store/apps/details?id=" + url.QueryEscape(pkg)
	}
	return ""
}

func (h *Handler) buildStoreFallbackURL(webURL, ua string) string {
	if isIOSUserAgent(ua) {
		return h.buildStoreRouteURL("ios")
	}
	if isAndroidUserAgent(ua) {
		return h.buildStoreRouteURL("android")
	}
	if homepage := strings.TrimSpace(h.cfg.Share.HomepageRedirectURL); homepage != "" {
		return homepage
	}
	return webURL
}

func (h *Handler) buildStoreRouteURL(platform string) string {
	base := strings.TrimSuffix(h.cfg.Share.BaseURL, "/")
	if base == "" {
		return "/stores/" + platform
	}
	return base + "/stores/" + platform
}

func (h *Handler) serveAndroidStoreRedirect(w http.ResponseWriter, r *http.Request) {
	target := h.resolveAndroidPlayStoreURL()
	if target == "" {
		target = h.buildStoreFallbackURL(strings.TrimSuffix(h.cfg.Share.BaseURL, "/"), "")
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (h *Handler) serveAppleStoreRedirect(w http.ResponseWriter, r *http.Request) {
	target := h.resolveAppleAppStoreURL(r.Context())
	if target == "" {
		target = h.buildStoreFallbackURL(strings.TrimSuffix(h.cfg.Share.BaseURL, "/"), "")
	}
	http.Redirect(w, r, target, http.StatusFound)
}

type appleAppStoreLookupResponse struct {
	ResultCount int `json:"resultCount"`
	Results     []struct {
		TrackViewURL string `json:"trackViewUrl"`
	} `json:"results"`
}

func (h *Handler) resolveAppleAppStoreURL(ctx context.Context) string {
	if u := strings.TrimSpace(h.cfg.AppLinks.AppleAppStoreURL); u != "" {
		return u
	}

	now := time.Now()
	h.appStoreLookupMu.Lock()
	if h.appStoreLookupExpiry.After(now) {
		cached := h.appStoreLookupURL
		h.appStoreLookupMu.Unlock()
		return cached
	}
	h.appStoreLookupMu.Unlock()

	bundleID := strings.TrimSpace(h.cfg.AppLinks.AppleBundleID)
	if bundleID == "" {
		bundleID = defaultAppBundleID
	}
	if bundleID == "" {
		return ""
	}

	lookupURL := appleAppStoreLookupURL + "?bundleId=" + url.QueryEscape(bundleID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, lookupURL, nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.cacheAppleStoreLookup("", 30*time.Minute)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.cacheAppleStoreLookup("", 30*time.Minute)
		return ""
	}

	var payload appleAppStoreLookupResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		h.cacheAppleStoreLookup("", 30*time.Minute)
		return ""
	}
	for _, result := range payload.Results {
		resolved := strings.TrimSpace(result.TrackViewURL)
		if isSafeHTTPURL(resolved) {
			h.cacheAppleStoreLookup(resolved, 24*time.Hour)
			return resolved
		}
	}

	h.cacheAppleStoreLookup("", 30*time.Minute)
	return ""
}

func (h *Handler) cacheAppleStoreLookup(resolved string, ttl time.Duration) {
	h.appStoreLookupMu.Lock()
	defer h.appStoreLookupMu.Unlock()
	h.appStoreLookupURL = resolved
	h.appStoreLookupExpiry = time.Now().Add(ttl)
}

func (h *Handler) shouldAttemptPreviewDeepLink(ua string) bool {
	return isIOSUserAgent(ua) || isAndroidUserAgent(ua)
}

func (h *Handler) buildPreviewOpenTargetURL(deepLink, fallbackURL, ua string) string {
	if h.shouldAttemptPreviewDeepLink(ua) {
		return deepLink
	}
	return fallbackURL
}

// Android App Links: https://developer.android.com/training/app-links/verify-android-applinks
type assetLinksTarget struct {
	Namespace              string   `json:"namespace"`
	PackageName            string   `json:"package_name"`
	SHA256CertFingerprints []string `json:"sha256_cert_fingerprints"`
}
type assetLinksEntry struct {
	Relation []string         `json:"relation"`
	Target   assetLinksTarget `json:"target"`
}

func (h *Handler) serveAssetLinks(w http.ResponseWriter) {
	// Prefer static file when present; fall back to config-based generation
	p, err := h.publicFilePath(filepath.Join("well-known", "assetlinks.json"))
	if err == nil {
		if data, readErr := os.ReadFile(p); readErr == nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
	}
	// Fallback: build from config
	w.Header().Set("Content-Type", "application/json")
	var payload []assetLinksEntry
	if h.cfg.AppLinks.AndroidPackageName != "" && len(h.cfg.AppLinks.AndroidSHA256Fingerprints) > 0 {
		payload = []assetLinksEntry{{
			Relation: []string{"delegate_permission/common.handle_all_urls"},
			Target: assetLinksTarget{
				Namespace:              "android_app",
				PackageName:            h.cfg.AppLinks.AndroidPackageName,
				SHA256CertFingerprints: h.cfg.AppLinks.AndroidSHA256Fingerprints,
			},
		}}
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Warn("serve assetlinks.json encode", "error", err)
	}
}

// iOS App Links: https://developer.apple.com/documentation/xcode/supporting-associated-domains
type appleAppSiteAssociation struct {
	AppLinks       appleAppLinks       `json:"applinks"`
	WebCredentials appleWebCredentials `json:"webcredentials"`
}
type appleAppLinks struct {
	Apps    []interface{}        `json:"apps"`
	Details []appleAppLinkDetail `json:"details"`
}
type appleAppLinkDetail struct {
	AppID string   `json:"appID"`
	Paths []string `json:"paths"`
}
type appleWebCredentials struct {
	Apps []string `json:"apps"`
}

func (h *Handler) serveAppleAppSiteAssociation(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	payload := appleAppSiteAssociation{
		AppLinks:       appleAppLinks{Apps: []interface{}{}},
		WebCredentials: appleWebCredentials{Apps: []string{}},
	}
	if h.cfg.AppLinks.AppleTeamID != "" && h.cfg.AppLinks.AppleBundleID != "" {
		appID := h.cfg.AppLinks.AppleTeamID + "." + h.cfg.AppLinks.AppleBundleID
		payload.AppLinks.Details = []appleAppLinkDetail{{
			AppID: appID,
			Paths: []string{"/v/*", "/u/*", "/s/*"},
		}}
		payload.WebCredentials.Apps = []string{appID}
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Warn("serve apple-app-site-association encode", "error", err)
	}
}

func (h *Handler) recordShareClick(r *http.Request, link *repository.ShareLink) {
	if link == nil || h.repo == nil {
		return
	}

	var referrer, uaHash, region *string
	if ref := sanitizeReferrer(r.Referer()); ref != "" {
		referrer = &ref
	}
	if ua := r.UserAgent(); ua != "" {
		hash := hashString(ua)
		uaHash = &hash
	}

	go func(linkID uuid.UUID, referrer, uaHash, region *string) {
		clickCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := h.repo.RecordClick(clickCtx, linkID, referrer, uaHash, region); err != nil {
			slog.Warn("record click failed", "error", err)
		}
	}(link.ID, referrer, uaHash, region)

	if h.publisher != nil {
		if err := h.publisher.PublishShareClicked(r.Context(), link.TargetType, link.TargetID, link.Code); err != nil {
			slog.Warn("publish share clicked failed", "error", err)
		}
	}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if ok := errors.As(err, &pgErr); ok {
		return pgErr.Code == "23505"
	}
	return false
}

func hashString(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func setHTMLSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' https: data:; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'none'; base-uri 'none'; form-action 'none'")
}

func (h *Handler) publicFilePath(filename string) (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return filepath.Join(wd, "public", filename), nil
}

func (h *Handler) serveFavicon(w http.ResponseWriter, r *http.Request) {
	p, err := h.publicFilePath("favicon.ico")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeFile(w, r, p)
}

func (h *Handler) servePublicAsset(w http.ResponseWriter, r *http.Request, filename string) {
	if _, ok := publicAssetFiles[filename]; !ok {
		http.NotFound(w, r)
		return
	}
	p, err := h.publicFilePath(filename)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeFile(w, r, p)
}

func isJSONContentType(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	return mt == "application/json"
}

func isSafeHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func sanitizePreviewAssetURL(raw, fallback string) string {
	if isSafeHTTPURL(raw) {
		return strings.TrimSpace(raw)
	}
	if isSafeHTTPURL(fallback) {
		return strings.TrimSpace(fallback)
	}
	return ""
}

func sanitizeReferrer(raw string) string {
	ref := strings.TrimSpace(raw)
	if ref == "" || len(ref) > 2048 {
		return ""
	}
	if !isSafeHTTPURL(ref) {
		return ""
	}
	return ref
}

func (h *Handler) authenticateCreateRequest(ctx context.Context, authHeader string) (*userclient.ValidateTokenResult, error) {
	if !h.cfg.Dependencies.ShareCreateAuthEnabled {
		return nil, nil
	}
	if h.userClient == nil {
		return nil, errors.New("user client not configured")
	}
	token, err := parseBearerToken(authHeader)
	if err != nil {
		return nil, err
	}
	validateCtx, cancel := context.WithTimeout(ctx, h.cfg.Dependencies.UserServiceTimeout)
	defer cancel()
	res, err := h.userClient.ValidateToken(validateCtx, token)
	if err != nil {
		return nil, err
	}
	if res == nil || res.UserID == "" {
		return nil, errors.New("invalid token")
	}
	return res, nil
}

func parseBearerToken(value string) (string, error) {
	const prefix = "bearer "
	v := strings.TrimSpace(value)
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return "", errors.New("missing bearer token")
	}
	token := strings.TrimSpace(v[len(prefix):])
	if token == "" {
		return "", errors.New("missing bearer token")
	}
	return token, nil
}
