package config

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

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
	HomepageRedirectURL      string // Redirect target for GET / (e.g. https://neosenth.com)
	RateLimitCreatePerMin    int    // Max POST /api/short-links per IP per minute (0 = disabled)
	RateLimitRedirectPerMin  int    // Max GET /s/:code per IP per minute (0 = disabled)
	RateLimitPreviewPerMin   int    // Max GET /v/:id per IP per minute (0 = disabled)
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
		HomepageRedirectURL:       getEnv("HOMEPAGE_REDIRECT_URL", "https://neosenth.com"),
		RateLimitCreatePerMin:     getEnvInt("RATE_LIMIT_CREATE_PER_MIN", 10),
		RateLimitRedirectPerMin:   getEnvInt("RATE_LIMIT_REDIRECT_PER_MIN", 60),
		RateLimitPreviewPerMin:    getEnvInt("RATE_LIMIT_PREVIEW_PER_MIN", 30),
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
	user := getEnv("DB_USER", "vihi")
	password := getEnv("DB_PASSWORD", "vihi123")
	dbname := getEnv("DB_NAME", "vihi_share_link_db")
	sslmode := getEnv("DB_SSLMODE", "disable")
	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
		user, password, host, port, dbname, sslmode)
}
