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

func isValidShortCode(code string) bool {
	return shortCodeRe.MatchString(code)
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
	VideoID         string  `json:"video_id"`
	CreatedByUserID *string `json:"created_by_user_id,omitempty"`
}

// CreateShortLinkResponse is the JSON response.
type CreateShortLinkResponse struct {
	ShortCode string `json:"short_code"`
	ShortURL  string `json:"short_url"`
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
		if parts[0] == "well-known" && len(parts) == 2 {
			if parts[1] == "assetlinks.json" {
				h.serveAssetLinks(w)
				return
			}
			if parts[1] == "apple-app-site-association" {
				h.serveAppleAppSiteAssociation(w)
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
			h.serveVideoPreview(w, r, parts[1])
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
	videoID, err := uuid.Parse(strings.TrimSpace(req.VideoID))
	if err != nil {
		http.Error(w, "invalid video_id", http.StatusBadRequest)
		return
	}

	// Validate video is shareable via feed share-preview aggregation.
	if err := h.validateVideoShareable(r.Context(), videoID); err != nil {
		slog.Debug("create short link: video not public or not found", "video_id", videoID, "error", err)
		http.Error(w, "video not found or not public", http.StatusBadRequest)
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

	link, err := h.repo.Create(r.Context(), videoID, code, createdBy)
	if err != nil {
		if isUniqueViolation(err) {
			// Retry once with new code (collision)
			code, _ = codegen.GenerateShortCode(h.cfg.Share.ShortCodeLen)
			link, err = h.repo.Create(r.Context(), videoID, code, createdBy)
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
		if err := h.publisher.PublishShareCreated(r.Context(), link.VideoID.String(), link.Code); err != nil {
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

	// Record click (best-effort; don't block redirect)
	var referrer, uaHash, region *string
	if ref := sanitizeReferrer(r.Referer()); ref != "" {
		referrer = &ref
	}
	ua := r.UserAgent()
	if ua != "" {
		// Store hash to avoid storing full UA (privacy)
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
		if err := h.publisher.PublishShareClicked(r.Context(), link.VideoID.String(), link.Code); err != nil {
			slog.Warn("publish share clicked failed", "error", err)
		}
	}

	redirectURL := strings.TrimSuffix(h.cfg.Share.BaseURL, "/") + "/v/" + link.VideoID.String()
	w.Header().Set("Location", redirectURL)
	w.WriteHeader(http.StatusFound)
}

// validateVideoShareable returns nil if feed share preview exists for the video.
func (h *Handler) validateVideoShareable(ctx context.Context, videoID uuid.UUID) error {
	if h.feedClient == nil {
		return errors.New("feed client unavailable")
	}
	validateCtx, cancel := context.WithTimeout(ctx, h.cfg.Share.ValidateVideoTimeout)
	defer cancel()
	preview, err := h.feedClient.GetSharePreviewWithRetry(validateCtx, videoID.String(), 2)
	if err != nil {
		return err
	}
	if preview == nil {
		return errors.New("video not found or not shareable")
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

func (h *Handler) serveVideoPreview(w http.ResponseWriter, r *http.Request, videoIDStr string) {
	videoID, err := uuid.Parse(strings.TrimSpace(videoIDStr))
	if err != nil {
		http.Error(w, "invalid video id", http.StatusBadRequest)
		return
	}
	if h.feedClient == nil {
		slog.Warn("serveVideoPreview: feed client not configured")
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.Dependencies.FeedServiceTimeout)
	defer cancel()
	var preview *feedclient.FeedVideo
	if h.cache != nil {
		if cached, stale, found, cacheErr := h.cache.Get(ctx, videoID.String()); cacheErr == nil && found && !stale {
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
		p, err := h.feedClient.GetSharePreviewWithRetry(ctx, videoID.String(), 2)
		if err != nil {
			// Stale fallback when upstream fails.
			if h.cache != nil {
				if cached, stale, found, cacheErr := h.cache.Get(ctx, videoID.String()); cacheErr == nil && found && stale {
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
				slog.Error("share-preview request failed", "error", err, "video_id", videoID)
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}
		} else {
			preview = p
			if preview != nil && h.cache != nil {
				if cacheErr := h.cache.Set(ctx, videoID.String(), preview); cacheErr != nil {
					slog.Warn("preview cache set failed", "error", cacheErr)
				}
			}
		}
	}
	if preview == nil {
		http.NotFound(w, r)
		return
	}
	appLink := strings.TrimSuffix(h.cfg.Share.BaseURL, "/") + "/v/" + videoID.String()
	title := "ViHi"
	if preview.Creator != nil && preview.Creator.Username != "" {
		title = "ViHi – " + html.EscapeString(preview.Creator.Username)
	}
	caption := html.EscapeString(preview.Caption)
	thumb := html.EscapeString(preview.ThumbnailURL)
	avatar := ""
	creatorName := ""
	if preview.Creator != nil {
		avatar = html.EscapeString(preview.Creator.AvatarURL)
		creatorName = html.EscapeString(preview.Creator.Username)
	}
	// Format counts for display (e.g. "1.2K" or plain number)
	likeStr := formatCount(preview.LikeCount)
	commentStr := formatCount(preview.CommentCount)
	shareStr := formatCount(preview.ShareCount)
	statsHTML := `<p style="margin:0.5rem 0;color:#666;font-size:0.9rem;">` + likeStr + " likes · " + commentStr + " comments · " + shareStr + " shares</p>"
	jobHTML := ""
	if preview.Job != nil {
		jobTitle := html.EscapeString(preview.Job.Title)
		status := html.EscapeString(strings.TrimPrefix(preview.Job.JobStatus, "JOB_STATUS_"))
		currency := html.EscapeString(preview.Job.Currency)
		budget := formatBudget(preview.Job.BudgetMin, preview.Job.BudgetMax, currency)
		jobHTML = `<div style="margin:1rem 0;padding:0.75rem;border:1px solid #e5e7eb;border-radius:12px;text-align:left;">` +
			`<p style="margin:0 0 .25rem;font-weight:600;color:#111;">` + jobTitle + `</p>` +
			`<p style="margin:0;color:#4b5563;font-size:0.9rem;">Budget: ` + budget + `</p>` +
			`<p style="margin:.25rem 0 0;color:#4b5563;font-size:0.9rem;">Status: ` + status + ` · Bids: ` + fmt.Sprintf("%d", preview.Job.BidCount) + `</p>` +
			`</div>`
	}
	creatorBlock := ""
	if creatorName != "" || avatar != "" {
		avatarImg := ""
		if avatar != "" {
			avatarImg = `<img src="` + avatar + `" alt="" style="width:32px;height:32px;border-radius:50%;object-fit:cover;vertical-align:middle;margin-right:8px;">`
		}
		creatorBlock = `<p style="margin:0.5rem 0 1rem;text-align:left;display:flex;align-items:center;">` + avatarImg + `<span style="font-weight:500;">` + creatorName + `</span></p>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	setHTMLSecurityHeaders(w)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>` + title + `</title>
  <meta property="og:title" content="` + title + `">
  <meta property="og:description" content="` + caption + `">
  <meta property="og:image" content="` + thumb + `">
  <meta property="og:url" content="` + html.EscapeString(appLink) + `">
</head>
<body style="font-family:system-ui,sans-serif;max-width:480px;margin:2rem auto;padding:1rem;text-align:center;">
  <img src="` + thumb + `" alt="Video thumbnail" style="width:100%;border-radius:12px;display:block;">
  ` + creatorBlock + `
  <p style="margin:1rem 0;color:#333;">` + caption + `</p>
  ` + jobHTML + `
  ` + statsHTML + `
  <a href="` + html.EscapeString(appLink) + `" style="display:inline-block;margin-top:1rem;padding:12px 24px;background:#000;color:#fff;text-decoration:none;border-radius:8px;">Open in ViHi</a>
</body>
</html>`))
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

func formatBudget(min, max int64, currency string) string {
	c := strings.TrimSpace(currency)
	if c == "" {
		c = "INR"
	}
	if min <= 0 && max <= 0 {
		return "Negotiable"
	}
	if max > 0 && min > 0 && max >= min {
		return fmt.Sprintf("%s %d - %s %d", c, min, c, max)
	}
	if max > 0 {
		return fmt.Sprintf("Up to %s %d", c, max)
	}
	return fmt.Sprintf("From %s %d", c, min)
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
	AppLinks appleAppLinks `json:"applinks"`
}
type appleAppLinks struct {
	Apps    []interface{}        `json:"apps"`
	Details []appleAppLinkDetail `json:"details"`
}
type appleAppLinkDetail struct {
	AppID string   `json:"appID"`
	Paths []string `json:"paths"`
}

func (h *Handler) serveAppleAppSiteAssociation(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	payload := appleAppSiteAssociation{
		AppLinks: appleAppLinks{Apps: []interface{}{}},
	}
	if h.cfg.AppLinks.AppleTeamID != "" && h.cfg.AppLinks.AppleBundleID != "" {
		payload.AppLinks.Details = []appleAppLinkDetail{{
			AppID: h.cfg.AppLinks.AppleTeamID + "." + h.cfg.AppLinks.AppleBundleID,
			Paths: []string{"/v/*"},
		}}
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Warn("serve apple-app-site-association encode", "error", err)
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
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src https: data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'")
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
