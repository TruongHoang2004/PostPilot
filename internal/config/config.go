package config

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Config holds the application configuration.
type Config struct {
	AppEnv   string
	HTTPPort string
	LogLevel string

	// Database & Redis
	DatabaseURL   string
	RedisAddr     string
	RedisPassword string
	RedisDB       int

	// Security & Encryption
	TokenEncryptionKey string
	APIAdminKey        string

	// Meta / Facebook Graph API
	FBGraphVersion       string
	FBGraphBaseURL       string
	FBAppID              string
	FBAppSecret          string
	FBRedirectURI        string
	FBWebhookVerifyToken string
	FrontendURL          string
	// PublicAPIURL is the public origin of this API (e.g. https://api-postpilot.hexta.org). When set, the remote
	// MCP connector (/mcp) and its OAuth authorization server are enabled with this URL as issuer.
	PublicAPIURL string

	// YouTube Data API. YouTube is offered once both parts of the application are set.
	YouTubeClientID            string
	YouTubeClientSecret        string
	YouTubeRedirectURI         string
	YouTubeUploadsPerWorkspace int // a day: all workspaces share the quota of PostPilot's Google project
	YouTubeMaxVideoMB          int
	YouTubeAPIBaseURL          string // only for tests: other addresses than Google's
	YouTubeOAuthBaseURL        string

	// TikTok's Content Posting API. TikTok is offered once both parts of the application are set.
	TikTokClientKey    string
	TikTokClientSecret string
	TikTokRedirectURI  string
	TikTokAPIBaseURL   string // only for tests: another address than TikTok's

	// Object storage provider: "s3" (default, MinIO/AWS/compatible via S3_*) or "r2" (Cloudflare R2 via R2_*)
	StorageProvider string

	// Cloudflare R2 (S3-compatible). Optional: nothing connects until STORAGE_PROVIDER=r2 and all values are set.
	R2AccountID       string
	R2AccessKeyID     string
	R2SecretAccessKey string
	R2Bucket          string
	R2PublicBaseURL   string // public bucket domain (r2.dev subdomain or custom domain) used for the media URLs sent to Meta
	R2Endpoint        string // optional override, e.g. a jurisdiction endpoint; default https://<account>.r2.cloudflarestorage.com

	// S3 / MinIO Media Storage
	S3Endpoint      string
	S3PublicBaseURL string
	S3Region        string
	S3Bucket        string
	S3AccessKey     string
	S3SecretKey     string

	// Worker & Scheduler
	SchedulerInterval         time.Duration
	TokenCheckInterval        time.Duration
	HealthCheckInterval       time.Duration // Page health collection (audience + post engagement)
	FastWorkerConcurrency     int
	HeavyWorkerConcurrency    int
	UploadWorkerConcurrency   int // for platforms whose files PostPilot sends itself
	RateLimitThresholdPercent int
	VideoChunkSizeBytes       int

	// Media cleanup after publishing (MEDIA_CLEANUP_ENABLED, off by default). When off, nothing is
	// deleted. The "media no longer exists" check (422) runs either way.
	MediaCleanupEnabled bool
	// MediaPlaceholderURL is the thumbnail used when none can be made (uploaded by the operator).
	// Empty: such a post keeps its media.
	MediaPlaceholderURL string

	// AI (Gemini) & Alerting (Telegram)
	GeminiAPIKey     string
	GeminiModel      string
	TelegramBotToken string
	TelegramChatID   string
}

// Load loads configuration from .env file (if present) and environment variables with safe defaults.
func Load() *Config {
	loadDotEnv(".env")

	return &Config{
		AppEnv:   getEnv("APP_ENV", "development"),
		HTTPPort: getEnv("HTTP_PORT", "8080"),
		LogLevel: getEnv("LOG_LEVEL", "info"),

		DatabaseURL:   getEnv("DATABASE_URL", "postgres://fbposter:fbposter_secret@localhost:5432/fb_autoposter?sslmode=disable"),
		RedisAddr:     getEnv("REDIS_ADDR", "localhost:6379"),
		RedisPassword: getEnv("REDIS_PASSWORD", ""),
		RedisDB:       getEnvInt("REDIS_DB", 0),

		TokenEncryptionKey: getEnv("TOKEN_ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
		APIAdminKey:        getEnv("API_ADMIN_KEY", "dev-admin-secret-key-change-me"),

		FBGraphVersion:       getEnv("FB_GRAPH_VERSION", "v20.0"),
		FBGraphBaseURL:       strings.TrimRight(getEnv("FB_GRAPH_BASE_URL", "https://graph.facebook.com"), "/"),
		FBAppID:              getEnv("FB_APP_ID", ""),
		FBAppSecret:          getEnv("FB_APP_SECRET", ""),
		FBRedirectURI:        getEnv("FB_REDIRECT_URI", "http://localhost:8080/api/v1/auth/facebook/callback"),
		FBWebhookVerifyToken: getEnv("FB_WEBHOOK_VERIFY_TOKEN", "my_secure_webhook_verify_token"),
		FrontendURL:          strings.TrimRight(getEnv("FRONTEND_URL", "http://localhost:3000"), "/"),
		PublicAPIURL:         strings.TrimRight(strings.TrimSpace(getEnv("PUBLIC_API_URL", "")), "/"),

		YouTubeClientID:            strings.TrimSpace(getEnv("YOUTUBE_CLIENT_ID", "")),
		YouTubeClientSecret:        strings.TrimSpace(getEnv("YOUTUBE_CLIENT_SECRET", "")),
		YouTubeRedirectURI:         getEnv("YOUTUBE_REDIRECT_URI", "http://localhost:8080/api/v1/auth/youtube/callback"),
		YouTubeUploadsPerWorkspace: getEnvInt("YOUTUBE_UPLOADS_PER_WORKSPACE", 20),
		YouTubeMaxVideoMB:          getEnvInt("YOUTUBE_MAX_VIDEO_MB", 2048),
		YouTubeAPIBaseURL:          getEnv("YOUTUBE_API_BASE_URL", ""),
		YouTubeOAuthBaseURL:        getEnv("YOUTUBE_OAUTH_BASE_URL", ""),

		TikTokClientKey:    strings.TrimSpace(getEnv("TIKTOK_CLIENT_KEY", "")),
		TikTokClientSecret: strings.TrimSpace(getEnv("TIKTOK_CLIENT_SECRET", "")),
		TikTokRedirectURI:  getEnv("TIKTOK_REDIRECT_URI", "http://localhost:8080/api/v1/auth/tiktok/callback"),
		TikTokAPIBaseURL:   getEnv("TIKTOK_API_BASE_URL", ""),

		MediaCleanupEnabled: getEnvBool("MEDIA_CLEANUP_ENABLED", false),
		MediaPlaceholderURL: strings.TrimSpace(getEnv("MEDIA_PLACEHOLDER_URL", "")),

		StorageProvider:   strings.ToLower(strings.TrimSpace(getEnv("STORAGE_PROVIDER", "s3"))),
		R2AccountID:       strings.TrimSpace(getEnv("R2_ACCOUNT_ID", "")),
		R2AccessKeyID:     strings.TrimSpace(getEnv("R2_ACCESS_KEY_ID", "")),
		R2SecretAccessKey: strings.TrimSpace(getEnv("R2_SECRET_ACCESS_KEY", "")),
		R2Bucket:          strings.TrimSpace(getEnv("R2_BUCKET", "")),
		R2PublicBaseURL:   strings.TrimRight(strings.TrimSpace(getEnv("R2_PUBLIC_BASE_URL", "")), "/"),
		R2Endpoint:        strings.TrimRight(strings.TrimSpace(getEnv("R2_ENDPOINT", "")), "/"),

		S3Endpoint:      strings.TrimRight(getEnv("S3_ENDPOINT", "http://localhost:9000"), "/"),
		S3PublicBaseURL: strings.TrimRight(getEnv("S3_PUBLIC_BASE_URL", "http://localhost:9000/fb-media"), "/"),
		S3Region:        getEnv("S3_REGION", "us-east-1"),
		S3Bucket:        getEnv("S3_BUCKET", "fb-media"),
		S3AccessKey:     getEnv("S3_ACCESS_KEY", "minioadmin"),
		S3SecretKey:     getEnv("S3_SECRET_KEY", "minioadmin123"),

		SchedulerInterval:         time.Duration(getEnvInt("SCHEDULER_INTERVAL_SEC", 15)) * time.Second,
		TokenCheckInterval:        time.Duration(getEnvInt("TOKEN_CHECK_INTERVAL_HOURS", 12)) * time.Hour,
		HealthCheckInterval:       time.Duration(getEnvInt("HEALTH_CHECK_INTERVAL_HOURS", 6)) * time.Hour,
		FastWorkerConcurrency:     getEnvInt("FAST_WORKER_CONCURRENCY", 4),
		HeavyWorkerConcurrency:    getEnvInt("HEAVY_WORKER_CONCURRENCY", 2),
		UploadWorkerConcurrency:   getEnvInt("UPLOAD_WORKER_CONCURRENCY", 2),
		RateLimitThresholdPercent: getEnvInt("RATE_LIMIT_THRESHOLD_PERCENT", 80),
		VideoChunkSizeBytes:       getEnvInt("VIDEO_CHUNK_SIZE_BYTES", 4*1024*1024),

		GeminiAPIKey:     getEnv("GEMINI_API_KEY", ""),
		GeminiModel:      getEnv("GEMINI_MODEL", "gemini-2.5-flash"),
		TelegramBotToken: getEnv("TELEGRAM_BOT_TOKEN", ""),
		TelegramChatID:   getEnv("TELEGRAM_CHAT_ID", ""),
	}
}

func loadDotEnv(filename string) {
	file, err := os.Open(filename)
	if err != nil {
		return
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		val = strings.Trim(val, `"'`)
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	if err := scanner.Err(); err != nil {
		return
	}
}

func getEnv(key, fallback string) string {
	if val, ok := os.LookupEnv(key); ok && val != "" {
		return val
	}
	return fallback
}

// getEnvBool reads true/false (1/0, t/f); anything unparsable keeps the fallback.
func getEnvBool(key string, fallback bool) bool {
	if val, ok := os.LookupEnv(key); ok && val != "" {
		if parsed, err := strconv.ParseBool(strings.TrimSpace(val)); err == nil {
			return parsed
		}
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if val, ok := os.LookupEnv(key); ok && val != "" {
		if parsed, err := strconv.Atoi(val); err == nil {
			return parsed
		}
	}
	return fallback
}

// ValidateRuntime rejects published development credentials before starting a service.
func (c *Config) ValidateRuntime() error {
	if len(c.APIAdminKey) < 32 || c.APIAdminKey == "dev-admin-secret-key-change-me" {
		return fmt.Errorf("API_ADMIN_KEY must be a private random secret of at least 32 characters")
	}
	if c.PublicAPIURL != "" {
		u, err := url.Parse(c.PublicAPIURL)
		local := err == nil && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1")
		if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || (u.Scheme != "https" && !(local && u.Scheme == "http")) {
			return fmt.Errorf("PUBLIC_API_URL must be an https origin without a path, e.g. https://api.example.com")
		}
	}
	return c.ValidateWorkerRuntime()
}
func (c *Config) ValidateWorkerRuntime() error {
	if c.TokenEncryptionKey == "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		return fmt.Errorf("set a private TOKEN_ENCRYPTION_KEY before starting")
	}
	if c.SchedulerInterval <= 0 || c.TokenCheckInterval <= 0 || c.HealthCheckInterval <= 0 || c.FastWorkerConcurrency < 1 || c.HeavyWorkerConcurrency < 1 || c.UploadWorkerConcurrency < 1 {
		return fmt.Errorf("invalid worker intervals or concurrency")
	}
	return nil
}

// OAuthAppConfig is a platform's application plus the names of the variables it comes from, for operator messages.
type OAuthAppConfig struct {
	domain.OAuthApp
	ClientIDEnv string
	SecretEnv   string
	RedirectEnv string
}

// OAuthApp returns the application accounts of a platform are connected with. ok is false when the platform has no
// application settings; a known but unconfigured application has an empty ClientID.
func (c *Config) OAuthApp(platform domain.PlatformType) (app OAuthAppConfig, ok bool) {
	switch platform {
	case domain.PlatformFacebook:
		app = OAuthAppConfig{
			OAuthApp:    domain.OAuthApp{ClientID: c.FBAppID, ClientSecret: c.FBAppSecret, RedirectURI: c.FBRedirectURI},
			ClientIDEnv: "FB_APP_ID", SecretEnv: "FB_APP_SECRET", RedirectEnv: "FB_REDIRECT_URI",
		}
		if c.FBAppID == "your_facebook_app_id" { // .env.example placeholder
			app.ClientID, app.ClientSecret = "", ""
		}
		return app, true
	case domain.PlatformYouTube:
		return OAuthAppConfig{
			OAuthApp:    domain.OAuthApp{ClientID: c.YouTubeClientID, ClientSecret: c.YouTubeClientSecret, RedirectURI: c.YouTubeRedirectURI},
			ClientIDEnv: "YOUTUBE_CLIENT_ID", SecretEnv: "YOUTUBE_CLIENT_SECRET", RedirectEnv: "YOUTUBE_REDIRECT_URI",
		}, true
	case domain.PlatformTikTok:
		return OAuthAppConfig{
			OAuthApp:    domain.OAuthApp{ClientID: c.TikTokClientKey, ClientSecret: c.TikTokClientSecret, RedirectURI: c.TikTokRedirectURI},
			ClientIDEnv: "TIKTOK_CLIENT_KEY", SecretEnv: "TIKTOK_CLIENT_SECRET", RedirectEnv: "TIKTOK_REDIRECT_URI",
		}, true
	}
	return OAuthAppConfig{}, false
}
