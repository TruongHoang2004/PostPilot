package main

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	_ "github.com/TruongHoang2004/PostPilot/internal/database/pgdriver"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/infra/storage"
	"github.com/TruongHoang2004/PostPilot/internal/platform"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := config.Load()
	if err := cfg.ValidateWorkerRuntime(); err != nil {
		logger.Error("Invalid runtime configuration", "error", err)
		os.Exit(1)
	}

	cipher, err := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	if err != nil {
		logger.Error("Invalid TOKEN_ENCRYPTION_KEY", "error", err)
		os.Exit(1)
	}

	var store database.Store
	db, err := sql.Open("postgres", cfg.DatabaseURL)
	if err != nil {
		logger.Error("Failed to open postgres connection", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	connectedPG := false
	for attempt := 1; attempt <= 10; attempt++ {
		if err := db.Ping(); err == nil {
			connectedPG = true
			break
		}
		logger.Info("Worker waiting for PostgreSQL...", "attempt", attempt)
		time.Sleep(2 * time.Second)
	}

	if connectedPG {
		logger.Info("Worker connected to PostgreSQL")
		store = database.NewPostgresStore(db)
	} else {
		logger.Error("PostgreSQL required; worker cannot start")
		os.Exit(1)
	}

	redisClient := redis.NewClient(cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err := redisClient.Ping(context.Background()); err != nil {
		logger.Error("Redis required", "error", err)
		os.Exit(1)
	}
	registry, fbClient, err := platform.BuildFromConfig(cfg, logger)
	if err != nil {
		logger.Error("Cannot build publishing platforms", "error", err)
		os.Exit(1)
	}
	logger.Info("registered publishing platforms: " + platform.Names(registry))
	notif := notifier.NewTelegramNotifier(cfg.TelegramBotToken, cfg.TelegramChatID, logger)

	creds := credentials.New(store, cipher, registry, platform.OAuthApps(cfg), logger)
	sched := worker.NewScheduler(cfg, store, redisClient, creds, registry, notif, logger)
	proc := worker.NewProcessor(cfg, store, redisClient, creds, registry, notif, logger)
	files := storage.NewFromConfig(cfg)
	logger.Info("uploaded files are read from the object storage", "provider", files.Provider, "host", files.Host(), "bucket", files.Bucket)
	if files.Configured() {
		proc.WithMedia(files)
		if cfg.AppEnv == "production" && files.IsLocal() {
			logger.Warn("Object storage is this machine; give the worker the storage settings of the API", "host", files.Host())
		}
	} else { // not fatal: only platforms that take nothing but uploaded files cannot publish
		logger.Warn("Object storage is not configured; uploaded files cannot be read", "provider", files.Provider, "problems", files.Problems())
	}
	if cleaner := worker.NewMediaCleanerFromConfig(cfg, store, files, fbClient, logger); cleaner != nil {
		proc.WithMediaCleaner(cleaner)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sched.Start(ctx)
	proc.Start(ctx)

	logger.Info("FB Auto-Poster Worker Service running",
		"fast_concurrency", cfg.FastWorkerConcurrency,
		"heavy_concurrency", cfg.HeavyWorkerConcurrency,
		"upload_concurrency", cfg.UploadWorkerConcurrency,
		"scheduler_interval", cfg.SchedulerInterval.String(),
	)

	<-ctx.Done()
	logger.Info("Shutting down Worker Service gracefully, waiting for active jobs...")
	proc.Stop()
	// A platform may already have replaced a refresh token whose answer is not stored yet.
	closeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := creds.Close(closeCtx); err != nil {
		logger.Error("Stopped before a refreshed credential was stored", "error", err)
	}
	logger.Info("All workers stopped cleanly")
}
