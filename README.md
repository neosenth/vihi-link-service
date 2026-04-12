# vihi-share-link-service

HTTP service for short share links, click stats, and web preview at the share domain (vihi.neosenth.com). Used by the content sharing feature.

## API

- **GET /** – 302 redirect to `SHARE_HOMEPAGE_REDIRECT_URL` (e.g. https://neosenth.com).
- **GET /v/:contentId** – Fetches share-preview from feed-service and serves HTML (thumbnail, caption, creator/stats, and gig metadata when available, plus “Open in ViHi” App Link). For web/social preview when opening a share link in a browser.
- **GET /u/:username** – Fetches profile share-preview from user-service and serves the public profile preview HTML.
- **GET /favicon.ico** – Serves the preview favicon from `public/favicon.ico`.
- **GET /public/:asset** – Serves whitelisted preview assets (e.g. logo overlays).
- **GET /s/:code** – 302 redirect to `{SHARE_BASE_URL}/v/{contentId}` and records a click (referrer, user_agent hash).
- **GET /api/short-links/:code/resolve** – Resolves a short code into its canonical web preview URL and in-app path (`/v/:id` or `/u/:username`) for installed-app deep-link handling.
- **POST /api/short-links** (JSON, authenticated by Bearer token when `SHARE_CREATE_AUTH_ENABLED=true`)
  - Body: `{"content_id": "uuid", "created_by_user_id": "uuid" (optional)}`
  - Response: `{"short_code": "abc12xyz", "short_url": "https://vihi.neosenth.com/s/abc12xyz"}`
- **GET /health** – 200 OK (liveness/readiness).
- **GET /.well-known/assetlinks.json** – Android App Links verification (served from `public/well-known/assetlinks.json`; falls back to config if file missing).
- **GET /.well-known/apple-app-site-association** – iOS App Links verification (JSON; empty details if not configured).

## Config

- Service: `SERVICE_NAME`, `SERVICE_HOST` (default `0.0.0.0`), `SERVICE_PORT` (default `8010`), `LOG_LEVEL`.
- HTTP server: `SERVICE_READ_TIMEOUT`, `SERVICE_WRITE_TIMEOUT`, `SERVICE_IDLE_TIMEOUT`, `SERVICE_READ_HEADER_TIMEOUT`, `SERVICE_MAX_HEADER_BYTES`.
- Share behavior: `SHARE_BASE_URL`, `SHARE_HOMEPAGE_REDIRECT_URL`, `SHARE_SHORT_CODE_LEN`, `SHARE_RATE_LIMIT_CREATE_PER_MIN`, `SHARE_RATE_LIMIT_REDIRECT_PER_MIN`, `SHARE_RATE_LIMIT_PREVIEW_PER_MIN`, `SHARE_MAX_CREATE_BODY_BYTES`, `SHARE_VALIDATE_CONTENT_TIMEOUT`.
- Preview cache windows: `SHARE_PREVIEW_CACHE_TTL` and `SHARE_PREVIEW_CACHE_STALE_TTL`.
- Dependencies: `FEED_SERVICE_URL`, `FEED_SERVICE_TIMEOUT`, `FEED_SERVICE_CB_FAILURE_THRESHOLD`, `FEED_SERVICE_CB_COOLDOWN`, `USER_SERVICE_URL`, `USER_SERVICE_TIMEOUT`, `SHARE_CREATE_AUTH_ENABLED`.
- Database: `DB_HOST`, `DB_PORT`, `DB_USER`, `DB_PASSWORD`, `DB_NAME`, `DB_SSLMODE`, `DB_MAX_OPEN_CONNS`, `DB_MAX_IDLE_CONNS`, `DB_CONN_MAX_LIFETIME`, `DB_CONN_MAX_IDLE_TIME`.
- Redis (supports standalone + sentinel): `REDIS_MODE`, `REDIS_ADDR`, `REDIS_MASTER_NAME`, `REDIS_SENTINEL_ADDRS`, `REDIS_PASSWORD`, `REDIS_SENTINEL_PASSWORD`, `REDIS_DB`, `REDIS_POOL_SIZE`, `REDIS_MIN_IDLE_CONNS`, `REDIS_KEY_PREFIX`.
- NATS: `NATS_SERVERS`, `NATS_AUTH_TOKEN`, `NATS_DURABLE`, `NATS_SUBJECT_EVENTS`.
- App Links (optional): `ANDROID_PACKAGE_NAME`, `ANDROID_SHA256_FINGERPRINTS`, `APPLE_TEAM_ID`, `APPLE_BUNDLE_ID`, `OPEN_APP_DEEPLINK_TEMPLATE`, `ANDROID_PLAY_STORE_URL`, `APPLE_APP_STORE_URL`.

## DB

Run migrations before first start (e.g. `migrations/000001_initial_schema.up.sql`). In K8s, an init container runs them from a ConfigMap.

## Deploy

- Build image and push to your registry (e.g. `vihi-share-link-service:v0.0.x`).
- Ensure ExternalSecret store has `vihi-share-link-service-secrets-source` with `DB_USER` and `DB_PASSWORD`.
- Optional App Links: `APPLINKS_ANDROID_PACKAGE_NAME`, `APPLINKS_ANDROID_SHA256_FINGERPRINTS`, `APPLINKS_APPLE_TEAM_ID`, `APPLINKS_APPLE_BUNDLE_ID` (for config fallback when `public/well-known/assetlinks.json` is missing).
- Route share domain(s) to this service via Envoy Gateway HTTPRoute. Keep GET routes public; protect POST `/api/short-links` with gateway auth plus bearer validation.

## Flutter

When the gateway (or this service) exposes CreateShortLink, the app can POST to get a short URL and use it in the share sheet instead of the canonical URL.
