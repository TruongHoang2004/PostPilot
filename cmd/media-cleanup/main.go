// Command fb-media-cleanup cleans up the media of published posts that still have some (posts published
// before the after-publish job existed, or whose job gave up). It is a dry-run unless --apply is given,
// and --apply is refused while MEDIA_CLEANUP_ENABLED is off.
//
//	kubectl -n postpilot exec deploy/worker -c worker -- sh -c \
//	  'DATABASE_URL=$(printf "%s" "$DATABASE_URL" | sed -E "s#@[^/@]+/#@127.0.0.1:5432/#"); export DATABASE_URL; exec /app/fb-media-cleanup'
//
// Add --apply after fb-media-cleanup to delete. The driver has no TLS, so in the cluster DATABASE_URL must
// point at the pod's db-tls sidecar on 127.0.0.1:5432, as the worker's own command does before it starts;
// a plain `exec ... /app/fb-media-cleanup` reaches the database directly and is refused (no encryption).
//
// The report goes to stdout, logs to stderr. Exit codes: 0 ok, 1 a post failed, 2 --apply refused.
package main

import (
	"context"
	"database/sql"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/app/mediacleanup"
	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	_ "github.com/TruongHoang2004/PostPilot/internal/database/pgdriver"
	"github.com/TruongHoang2004/PostPilot/internal/infra/storage"
	"github.com/TruongHoang2004/PostPilot/internal/platform"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

func main() {
	apply := flag.Bool("apply", false, "delete the media (default: dry-run, nothing changes)")
	flag.Parse()
	os.Exit(run(*apply))
}

func run(apply bool) int {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := config.Load()
	if apply && !cfg.MediaCleanupEnabled {
		os.Stdout.WriteString(mediacleanup.RefusedMessage + "\n")
		return mediacleanup.ExitRefused
	}

	db, err := sql.Open("postgres", cfg.DatabaseURL)
	if err != nil {
		logger.Error("cannot open PostgreSQL", "error", err)
		return mediacleanup.ExitFailures
	}
	defer db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := db.PingContext(ctx); err != nil {
		logger.Error("PostgreSQL is not reachable", "error", err)
		return mediacleanup.ExitFailures
	}
	store := database.NewPostgresStore(db)

	objects := storage.NewFromConfig(cfg)
	if apply && !objects.Configured() {
		logger.Error("object storage is not configured; --apply cannot delete anything", "problems", objects.Problems())
		return mediacleanup.ExitFailures
	}
	cipher, err := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	if err != nil {
		logger.Error("invalid TOKEN_ENCRYPTION_KEY", "error", err)
		return mediacleanup.ExitFailures
	}
	registry, fbClient, err := platform.BuildFromConfig(cfg, logger)
	if err != nil {
		logger.Error("cannot build publishing platforms", "error", err)
		return mediacleanup.ExitFailures
	}
	creds := credentials.New(store, cipher, registry, platform.OAuthApps(cfg), logger)

	cleaner := mediacleanup.New(store, objects, fbClient, cfg.MediaPlaceholderURL, logger)
	return mediacleanup.Backfill(ctx, store, cleaner, mediacleanup.BackfillOptions{
		Apply:   apply,
		Enabled: cfg.MediaCleanupEnabled,
		Workers: mediacleanup.DefaultBackfillWorkers,
		Pause:   mediacleanup.DefaultBackfillPause,
		Out:     os.Stdout,
		PictureFor: func(postID string) mediacleanup.PictureSource {
			return worker.PictureSourceForPost(store, registry, creds, postID)
		},
	})
}
