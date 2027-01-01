package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/api"
	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	_ "github.com/TruongHoang2004/PostPilot/internal/database/pgdriver"
	"github.com/TruongHoang2004/PostPilot/internal/infra/ai"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/infra/storage"
	"github.com/TruongHoang2004/PostPilot/internal/platform"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := config.Load()
	if err := cfg.ValidateRuntime(); err != nil {
		logger.Error("Invalid runtime configuration", "error", err)
		os.Exit(1)
	}

	cipher, err := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	if err != nil {
		logger.Error("Invalid TOKEN_ENCRYPTION_KEY", "error", err)
		os.Exit(1)
	}

	db, err := sql.Open("postgres", cfg.DatabaseURL)
	if err != nil {
		logger.Error("Cannot open PostgreSQL", "error", err)
		os.Exit(1)
	}
	defer db.Close()
	if err = db.PingContext(context.Background()); err != nil {
		logger.Error("PostgreSQL required", "error", err)
		os.Exit(1)
	}
	if _, err = database.NewMigrator(db, logger).Up(context.Background()); err != nil {
		logger.Error("Migration failed", "error", err)
		os.Exit(1)
	}
	store := database.NewPostgresStore(db)
	redisClient := redis.NewClient(cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err = redisClient.Ping(context.Background()); err != nil {
		logger.Error("Redis required", "error", err)
		os.Exit(1)
	}

	registry, fbClient, err := platform.BuildFromConfig(cfg, logger)
	if err != nil {
		logger.Error("Cannot build publishing platforms", "error", err)
		os.Exit(1)
	}
	logger.Info("registered publishing platforms: " + platform.Names(registry))
	s3Service := storage.NewFromConfig(cfg)
	if s3Service.Configured() {
		logger.Info("Object storage ready", "provider", s3Service.Provider)
	} else {
		// Not fatal: uploads answer 503 until the operator completes the settings (e.g. R2_* for Cloudflare R2).
		logger.Warn("Object storage is not configured; media uploads are disabled", "provider", s3Service.Provider, "problems", s3Service.Problems())
	}
	aiGen := ai.NewGeminiGenerator(cfg.GeminiAPIKey, cfg.GeminiModel)
	notif := notifier.NewTelegramNotifier(cfg.TelegramBotToken, cfg.TelegramChatID, logger)
	creds := credentials.New(store, cipher, registry, platform.OAuthApps(cfg), logger)
	proc := worker.NewProcessor(cfg, store, redisClient, creds, registry, notif, logger).WithLimits(worker.APILimits())
	// Posts and library items may never reference bucket media that has no media asset (422), whether
	// cleanup is on or not. An empty public base URL (storage not set up) leaves the check off.
	store.SetOwnedMediaBaseURL(s3Service.PublicBaseURL)
	// Comment retries run in this process, so it cleans up after them too.
	if cleaner := worker.NewMediaCleanerFromConfig(cfg, store, s3Service, fbClient, logger); cleaner != nil {
		proc.WithMediaCleaner(cleaner)
	}

	apiServer := api.NewServer(cfg, store, redisClient, cipher, creds, registry, fbClient, s3Service, aiGen, notif, proc, logger)

	httpSrv := &http.Server{
		Addr:         ":" + cfg.HTTPPort,
		Handler:      apiServer.Handler(),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 90 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		logger.Info("FB Auto-Poster API & Dashboard listening", "url", "http://localhost:"+cfg.HTTPPort)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server failed", "error", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	logger.Info("Shutting down API server gracefully...")

	// A platform may already have replaced a refresh token whose answer is not stored yet.
	closeCtx, cancelClose := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelClose()
	credsClosed := make(chan error, 1)
	go func() { credsClosed <- creds.Close(closeCtx) }()
	runsEnded := make(chan struct{})
	go func() {
		defer close(runsEnded)
		proc.Stop()
	}()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	<-runsEnded
	if err := <-credsClosed; err != nil {
		logger.Error("Stopped before a refreshed credential was stored", "error", err)
	}
	_ = creds.Close(closeCtx) // a channel that was being deleted at the signal: its access is revoked only after that
}
