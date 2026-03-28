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
	"vihi-logo-280px.png":    {},
	"vihi-logo-280px-2x.png": {},
}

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
	ContentID       string  `json:"content_id"`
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
		if path == "favicon.ico" {
			h.serveFavicon(w, r)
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
	contentID, err := uuid.Parse(strings.TrimSpace(req.ContentID))
	if err != nil {
		http.Error(w, "invalid content_id", http.StatusBadRequest)
		return
	}

	// Validate content is shareable via feed share-preview aggregation.
	if err := h.validateContentShareable(r.Context(), contentID); err != nil {
		slog.Debug("create short link: content not public or not found", "content_id", contentID, "error", err)
		http.Error(w, "content not found or not public", http.StatusBadRequest)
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

	link, err := h.repo.Create(r.Context(), contentID, code, createdBy)
	if err != nil {
		if isUniqueViolation(err) {
			// Retry once with new code (collision)
			code, _ = codegen.GenerateShortCode(h.cfg.Share.ShortCodeLen)
			link, err = h.repo.Create(r.Context(), contentID, code, createdBy)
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
		if err := h.publisher.PublishShareCreated(r.Context(), link.ContentID.String(), link.Code); err != nil {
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
		if err := h.publisher.PublishShareClicked(r.Context(), link.ContentID.String(), link.Code); err != nil {
			slog.Warn("publish share clicked failed", "error", err)
		}
	}

	redirectURL := strings.TrimSuffix(h.cfg.Share.BaseURL, "/") + "/v/" + link.ContentID.String()
	w.Header().Set("Location", redirectURL)
	w.WriteHeader(http.StatusFound)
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
	storeFallbackURL := h.buildStoreFallbackURL(contentID, r.UserAgent())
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
	statsHTML := `<p class="stats">` + likeStr + " likes · " + commentStr + " comments · " + shareStr + " shares</p>"
	gigHTML := ""
	if preview.Gig != nil {
		gigTitle := html.EscapeString(preview.Gig.Title)
		status := html.EscapeString(strings.TrimPrefix(preview.Gig.GigStatus, "GIG_STATUS_"))
		currency := html.EscapeString(preview.Gig.Currency)
		price := formatGigPrice(preview.Gig.EstimatedPrice, preview.Gig.AcceptedPrice, currency)
		gigHTML = `<div style="margin:12px 0;padding:12px;border:1px solid #e5e7eb;border-radius:12px;text-align:left;background:#fafafa;">` +
			`<p style="margin:0 0 4px;font-weight:600;color:#111;">` + gigTitle + `</p>` +
			`<p style="margin:0;color:#4b5563;font-size:0.9rem;">Price: ` + price + `</p>` +
			`<p style="margin:4px 0 0;color:#4b5563;font-size:0.9rem;">Status: ` + status + ` · Quotes: ` + fmt.Sprintf("%d", preview.Gig.QuoteCount) + `</p>` +
			`</div>`
	}
	creatorBlock := ""
	if creatorName != "" || avatar != "" {
		avatarImg := ""
		if avatar != "" {
			avatarImg = `<img src="` + avatar + `" alt="" style="width:32px;height:32px;border-radius:50%;object-fit:cover;vertical-align:middle;margin-right:8px;">`
		}
		creatorBlock = `<p style="margin:10px 0 12px;text-align:left;display:flex;align-items:center;">` + avatarImg + `<span style="font-weight:500;">` + creatorName + `</span></p>`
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
      background: #f5f7fb;
      color: #111827;
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 20px 12px;
    }
    .card {
      width: 100%;
      max-width: 520px;
      background: #ffffff;
      border-radius: 18px;
      box-shadow: 0 16px 40px rgba(2, 6, 23, 0.12);
      overflow: hidden;
    }
    .thumb-link {
      position: relative;
      display: block;
      cursor: pointer;
      text-decoration: none;
    }
    .thumb {
      width: 100%;
      display: block;
      aspect-ratio: 9 / 16;
      object-fit: cover;
      background: #0f172a;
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
      padding: 14px 14px 18px;
    }
    .caption {
      margin: 0;
      color: #1f2937;
      font-size: 0.98rem;
      line-height: 1.42;
      text-align: left;
      word-break: break-word;
    }
    .stats {
      margin: 10px 0 0;
      color: #6b7280;
      font-size: 0.9rem;
      text-align: left;
    }
    .open-btn {
      display: block;
      width: 100%;
      margin-top: 12px;
      padding: 13px 16px;
      border-radius: 12px;
      text-decoration: none;
      text-align: center;
      font-weight: 700;
      background: #111827;
      color: #ffffff;
    }
    @media (max-width: 420px) {
      .content { padding: 12px; }
      .open-btn { padding: 12px 14px; }
    }
  </style>
</head>
<body>
  <main class="card">
    <a class="thumb-link" href="` + html.EscapeString(deepLink) + `" data-open-vihi="1">
      <img class="thumb" src="` + thumb + `" alt="Video thumbnail">
      <img class="logo-overlay" src="/public/vihi-logo-280px.png" srcset="/public/vihi-logo-280px.png 1x, /public/vihi-logo-280px-2x.png 2x" alt="">
    </a>
    <section class="content">
      ` + creatorBlock + `
      <p class="caption">` + caption + `</p>
      ` + gigHTML + `
      ` + statsHTML + `
      <a class="open-btn" href="` + html.EscapeString(deepLink) + `" data-open-vihi="1">Open in ViHi</a>
    </section>
  </main>
  <script>
    (function () {
      var deepLink = ` + fmt.Sprintf("%q", deepLink) + `;
      var fallbackURL = ` + fmt.Sprintf("%q", storeFallbackURL) + `;
      function openVihi(e) {
        if (e) e.preventDefault();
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
    })();
  </script>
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

func (h *Handler) buildWebPreviewURL(contentID uuid.UUID) string {
	return strings.TrimSuffix(h.cfg.Share.BaseURL, "/") + "/v/" + contentID.String()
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
	if pkg := strings.TrimSpace(h.cfg.AppLinks.AndroidPackageName); pkg != "" {
		return "https://play.google.com/store/apps/details?id=" + url.QueryEscape(pkg)
	}
	return ""
}

func (h *Handler) buildStoreFallbackURL(contentID uuid.UUID, ua string) string {
	if isIOSUserAgent(ua) {
		if appStore := strings.TrimSpace(h.cfg.AppLinks.AppleAppStoreURL); appStore != "" {
			return appStore
		}
	}
	if isAndroidUserAgent(ua) {
		if playStore := h.resolveAndroidPlayStoreURL(); playStore != "" {
			return playStore
		}
	}
	return h.buildWebPreviewURL(contentID)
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
