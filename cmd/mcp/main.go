// Command mcp runs the PostPilot MCP server over stdio. stdout carries only protocol
// messages; all logs go to stderr.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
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

	client := mcp.NewClient(baseURL, email, password, os.Getenv("POSTPILOT_ORG_ID"))
	srv := mcp.NewServer(client, readOnly, logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger.Info("postpilot mcp server started", "api", baseURL, "readonly", readOnly)
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
