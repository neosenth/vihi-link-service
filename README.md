# vihi-share-link-service

HTTP service for short share links, click stats, and web preview at the share domain (vihi.neosenth.com). Used by the video sharing feature (Phases 4–5).

## API

- **GET /** – 302 redirect to `HOMEPAGE_REDIRECT_URL` (e.g. https://neosenth.com).
- **GET /v/:videoId** – Fetches share-preview from feed-service and serves minimal HTML (thumbnail, caption, “Open in ViHi” button with App Link). For web/social preview when opening a share link in a browser.
- **GET /s/:code** – 302 redirect to `{BASE_URL}/v/{videoId}` and records a click (referrer, user_agent hash).
- **POST /api/short-links** (JSON, authenticated by Bearer token when `REQUIRE_CREATE_AUTH=true`)
  - Body: `{"video_id": "uuid", "created_by_user_id": "uuid" (optional)}`
  - Response: `{"short_code": "abc12xyz", "short_url": "https://vihi.neosenth.com/s/abc12xyz"}`
- **GET /health** – 200 OK (liveness/readiness).
- **GET /.well-known/assetlinks.json** – Android App Links verification (JSON; empty array if not configured).
- **GET /.well-known/apple-app-site-association** – iOS App Links verification (JSON; empty details if not configured).

## Config

- `PORT` (default 8010)
- `HOST` (default 0.0.0.0)
- `DATABASE_URL` or `DB_HOST`, `DB_PORT`, `DB_USER`, `DB_PASSWORD`, `DB_NAME`, `DB_SSLMODE`
- `BASE_URL` (default https://vihi.neosenth.com) – used for redirect and short_url in responses.
- `SHORT_CODE_LEN` (default 10) – length of alphanumeric short code.
- `VIDEO_SERVICE_SHARE_PREVIEW` (default http://localhost:8002) – base URL of video-service for GET /share-preview/:id (used by POST /api/short-links validation).
- `FEED_SERVICE_SHARE_PREVIEW` (default http://localhost:8080) – base URL of feed-service internal share-preview RPC (used by GET /v/:videoId).
- `USER_SERVICE_BASE_URL` (default http://user-service:8001) – base URL of internal user-service for token validation.
- `REQUIRE_CREATE_AUTH` (default true) – require valid Bearer token on POST /api/short-links.
- `HOMEPAGE_REDIRECT_URL` (default https://neosenth.com) – redirect target for GET /.
- `RATE_LIMIT_CREATE_PER_MIN` (default 10) – max POST /api/short-links per IP per minute; 0 = disabled.
- `RATE_LIMIT_REDIRECT_PER_MIN` (default 60) – max GET /s/:code per IP per minute; 0 = disabled.
- `RATE_LIMIT_PREVIEW_PER_MIN` (default 30) – max GET /v/:id per IP per minute; 0 = disabled.
- `MAX_CREATE_BODY_BYTES` (default 1048576) – max request body size for POST /api/short-links.
- `SERVER_READ_TIMEOUT`, `SERVER_WRITE_TIMEOUT`, `SERVER_IDLE_TIMEOUT`, `SERVER_READ_HEADER_TIMEOUT`
- `DB_MAX_CONNS`, `DB_MIN_CONNS`, `DB_MAX_CONN_LIFETIME`, `DB_MAX_CONN_IDLE_TIME`
- App Links verification (optional; leave unset to serve empty/minimal JSON until configured):
  - `ANDROID_PACKAGE_NAME` – e.g. `com.neosenth.vihi`.
  - `ANDROID_SHA256_FINGERPRINTS` – comma-separated SHA-256 cert fingerprints for assetlinks.json.
  - `APPLE_TEAM_ID` – iOS team ID for apple-app-site-association.
  - `APPLE_BUNDLE_ID` – iOS bundle ID (e.g. `com.neosenth.vihi`).

## DB

Run migrations before first start (e.g. `migrations/000001_initial_schema.up.sql`). In K8s, an init container runs them from a ConfigMap.

## Deploy

- Build image and push to your registry (e.g. `vihi-share-link-service:v0.0.1`).
- Ensure ExternalSecret store has `vihi-share-link-service-secrets-source` with `db.user` and `db.password`.
- Route `vihi.neosenth.com` to this service through Envoy Gateway HTTPRoute. Keep GET routes public and protect POST `/api/short-links` with gateway auth policy plus service-side bearer validation.

## Flutter

When the gateway (or this service) exposes CreateShortLink, the app can POST to get a short URL and use it in the share sheet instead of the canonical URL.
