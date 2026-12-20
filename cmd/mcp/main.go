// Command mcp runs the PostPilot MCP server over stdio. stdout carries only protocol
// messages; all logs go to stderr.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/TruongHoang2004/PostPilot/internal/mcp"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	email := os.Getenv("POSTPILOT_EMAIL")
	password := os.Getenv("POSTPILOT_PASSWORD")
	if email == "" || password == "" {
		logger.Error("POSTPILOT_EMAIL and POSTPILOT_PASSWORD are required")
		os.Exit(2)
	}
	baseURL := os.Getenv("POSTPILOT_API_URL")
	if baseURL == "" {
		baseURL = "http://localhost:8080"
	}
	readOnly := false
	switch strings.ToLower(os.Getenv("POSTPILOT_MCP_READONLY")) {
	case "1", "true", "yes":
		readOnly = true
	}

	var mediaRoots mcp.MediaRoots
	if dirs := os.Getenv("POSTPILOT_MCP_MEDIA_DIRS"); dirs != "" {
		roots, err := mcp.NewMediaRoots(filepath.SplitList(dirs))
		if err != nil {
			logger.Error("invalid POSTPILOT_MCP_MEDIA_DIRS", "error", err)
			os.Exit(2)
		}
		mediaRoots = roots
	}

	client := mcp.NewClient(baseURL, email, password, os.Getenv("POSTPILOT_ORG_ID"))
	srv := mcp.NewServerWithOptions(client, mcp.Options{ReadOnly: readOnly, MediaRoots: mediaRoots}, logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger.Info("postpilot mcp server started", "api", baseURL, "readonly", readOnly, "media_upload", len(mediaRoots) > 0 && !readOnly)
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
