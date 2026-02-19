package config

import (
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Config holds application configuration.
type Config struct {
	Port                     int
	Host                     string
	DatabaseURL              string
	BaseURL                  string // e.g. https://vihi.neosenth.com for redirect and short_url
	ShortCodeLen             int
	VideoServiceSharePreview string // Base URL for video-service (for create-short-link validation only)
	FeedServiceSharePreview  string // Base URL for feed-service internal share-preview (GET /v/:id aggregation)
	UserServiceBaseURL       string // Base URL for user-service internal token validation
	RequireCreateAuth        bool   // Require valid Bearer token on POST /api/short-links
	HomepageRedirectURL      string // Redirect target for GET / (e.g. https://neosenth.com)
	RateLimitCreatePerMin    int    // Max POST /api/short-links per IP per minute (0 = disabled)
	RateLimitRedirectPerMin  int    // Max GET /s/:code per IP per minute (0 = disabled)
	RateLimitPreviewPerMin   int    // Max GET /v/:id per IP per minute (0 = disabled)
	MaxCreateBodyBytes       int64  // Max request size for POST /api/short-links
	ValidateVideoTimeout     time.Duration
	FeedPreviewTimeout       time.Duration
	ServerReadTimeout        time.Duration
	ServerWriteTimeout       time.Duration
	ServerIdleTimeout        time.Duration
	ServerReadHeaderTimeout  time.Duration
	ServerMaxHeaderBytes     int
	DBMaxConns               int32
	DBMinConns               int32
	DBMaxConnLifetime        time.Duration
	DBMaxConnIdleTime        time.Duration
	// App Links verification (optional; leave empty to serve empty JSON until configured)
	AndroidPackageName        string   // e.g. com.neosenth.vihi
	AndroidSHA256Fingerprints []string // SHA-256 cert fingerprints for assetlinks.json
	AppleTeamID               string   // iOS team ID for apple-app-site-association
	AppleBundleID             string   // iOS bundle ID (e.g. com.neosenth.vihi)
}

// Load loads configuration from environment.
func Load() (*Config, error) {
	if err := loadEnv(); err != nil {
		log.Println("No .env file found, using environment variables")
	}
	cfg := &Config{
		Port:                      getEnvInt("PORT", 8010),
		Host:                      getEnv("HOST", "0.0.0.0"),
		DatabaseURL:               getDatabaseURL(),
		BaseURL:                   getEnv("BASE_URL", "https://vihi.neosenth.com"),
		ShortCodeLen:              getEnvInt("SHORT_CODE_LEN", 10),
		VideoServiceSharePreview:  getEnv("VIDEO_SERVICE_SHARE_PREVIEW", "http://localhost:8002"),
		FeedServiceSharePreview:   getEnv("FEED_SERVICE_SHARE_PREVIEW", "http://localhost:8080"),
		UserServiceBaseURL:        getEnv("USER_SERVICE_BASE_URL", "http://user-service:8001"),
		RequireCreateAuth:         getEnvBool("REQUIRE_CREATE_AUTH", true),
		HomepageRedirectURL:       getEnv("HOMEPAGE_REDIRECT_URL", "https://neosenth.com"),
		RateLimitCreatePerMin:     getEnvInt("RATE_LIMIT_CREATE_PER_MIN", 10),
		RateLimitRedirectPerMin:   getEnvInt("RATE_LIMIT_REDIRECT_PER_MIN", 60),
		RateLimitPreviewPerMin:    getEnvInt("RATE_LIMIT_PREVIEW_PER_MIN", 30),
		MaxCreateBodyBytes:        getEnvInt64("MAX_CREATE_BODY_BYTES", 1048576),
		ValidateVideoTimeout:      getEnvDuration("VALIDATE_VIDEO_TIMEOUT", 8*time.Second),
		FeedPreviewTimeout:        getEnvDuration("FEED_PREVIEW_TIMEOUT", 12*time.Second),
		ServerReadTimeout:         getEnvDuration("SERVER_READ_TIMEOUT", 10*time.Second),
		ServerWriteTimeout:        getEnvDuration("SERVER_WRITE_TIMEOUT", 15*time.Second),
		ServerIdleTimeout:         getEnvDuration("SERVER_IDLE_TIMEOUT", 60*time.Second),
		ServerReadHeaderTimeout:   getEnvDuration("SERVER_READ_HEADER_TIMEOUT", 10*time.Second),
		ServerMaxHeaderBytes:      getEnvInt("SERVER_MAX_HEADER_BYTES", 1<<20),
		DBMaxConns:                int32(getEnvInt("DB_MAX_CONNS", 20)),
		DBMinConns:                int32(getEnvInt("DB_MIN_CONNS", 2)),
		DBMaxConnLifetime:         getEnvDuration("DB_MAX_CONN_LIFETIME", 30*time.Minute),
		DBMaxConnIdleTime:         getEnvDuration("DB_MAX_CONN_IDLE_TIME", 10*time.Minute),
		AndroidPackageName:        getEnv("ANDROID_PACKAGE_NAME", ""),
		AndroidSHA256Fingerprints: getEnvSlice("ANDROID_SHA256_FINGERPRINTS", nil), // comma-separated in env
		AppleTeamID:               getEnv("APPLE_TEAM_ID", ""),
		AppleBundleID:             getEnv("APPLE_BUNDLE_ID", ""),
	}
	if cfg.ShortCodeLen < 8 {
		cfg.ShortCodeLen = 8
	}
	if cfg.ShortCodeLen > 24 {
		cfg.ShortCodeLen = 24
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if c.DatabaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("PORT must be 1-65535")
	}
	if err := mustBeValidURL("BASE_URL", c.BaseURL, false); err != nil {
		return err
	}
	if c.HomepageRedirectURL != "" {
		if err := mustBeValidURL("HOMEPAGE_REDIRECT_URL", c.HomepageRedirectURL, false); err != nil {
			return err
		}
	}
	if err := mustBeValidURL("VIDEO_SERVICE_SHARE_PREVIEW", c.VideoServiceSharePreview, false); err != nil {
		return err
	}
	if err := mustBeValidURL("FEED_SERVICE_SHARE_PREVIEW", c.FeedServiceSharePreview, false); err != nil {
		return err
	}
	if c.RequireCreateAuth {
		if err := mustBeValidURL("USER_SERVICE_BASE_URL", c.UserServiceBaseURL, false); err != nil {
			return err
		}
	}
	if c.MaxCreateBodyBytes < 1024 {
		return fmt.Errorf("MAX_CREATE_BODY_BYTES must be >= 1024")
	}
	if c.ServerMaxHeaderBytes < 1024 {
		return fmt.Errorf("SERVER_MAX_HEADER_BYTES must be >= 1024")
	}
	return nil
}

func loadEnv() error {
	return godotenv.Load()
}

func getEnv(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}

func getEnvInt(key string, defaultVal int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return defaultVal
}

func getEnvInt64(key string, defaultVal int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return defaultVal
}

func getEnvBool(key string, defaultVal bool) bool {
	if v := strings.TrimSpace(strings.ToLower(os.Getenv(key))); v != "" {
		switch v {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return defaultVal
}

func getEnvDuration(key string, defaultVal time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return defaultVal
}

func getEnvSlice(key string, defaultVal []string) []string {
	v := os.Getenv(key)
	if v == "" {
		return defaultVal
	}
	var out []string
	for _, s := range strings.Split(v, ",") {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func getDatabaseURL() string {
	if u := os.Getenv("DATABASE_URL"); u != "" {
		return u
	}
	host := getEnv("DB_HOST", "localhost")
	port := getEnv("DB_PORT", "5432")
	user := getEnv("DB_USER", "")
	password := getEnv("DB_PASSWORD", "")
	dbname := getEnv("DB_NAME", "vihi_share_link_db")
	sslmode := getEnv("DB_SSLMODE", "require")
	if user == "" || password == "" {
		return ""
	}
	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
		user, password, host, port, dbname, sslmode)
}

func mustBeValidURL(name, raw string, requireHTTPS bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s must be a valid absolute URL", name)
	}
	if requireHTTPS && u.Scheme != "https" {
		return fmt.Errorf("%s must use https", name)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s must use http or https", name)
	}
	return nil
}
