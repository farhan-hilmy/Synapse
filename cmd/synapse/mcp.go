package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"synapse/internal/client"
	"synapse/internal/mcpserver"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// runMCP serves the project API as MCP tools over stdin and stdout. It needs
// only a running Synapse and a project API key: no database, no workers.
// Logs go to stderr, because stdout carries the protocol.
func runMCP(ctx context.Context, logger *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	allowWrites := fs.Bool("allow-writes", false, "also offer the tools that change something (retry_delivery, poll_now, create_export)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	c, err := newMCPClient(ctx, os.Getenv)
	if err != nil {
		return err
	}
	logger.Info("synapse MCP server ready", "url", os.Getenv("SYNAPSE_URL"), "allow_writes", *allowWrites)
	s := mcpserver.New(c, mcpserver.Options{AllowWrites: *allowWrites, Version: version})
	return s.Run(ctx, &mcp.StdioTransport{})
}

// newMCPClient reads SYNAPSE_URL and SYNAPSE_API_KEY and checks them against
// the API, so a wrong URL or key fails at startup, not on the first tool call.
func newMCPClient(ctx context.Context, getenv func(string) string) (*client.Client, error) {
	base, key := getenv("SYNAPSE_URL"), getenv("SYNAPSE_API_KEY")
	if base == "" {
		return nil, errors.New("SYNAPSE_URL is required (e.g. http://localhost:8080)")
	}
	if key == "" {
		return nil, errors.New("SYNAPSE_API_KEY is required (a project API key, syn_...)")
	}
	c, err := client.New(base, key, &http.Client{Timeout: 60 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("SYNAPSE_URL: %w", err)
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := c.Project(checkCtx); err != nil {
		var apiErr *client.Error
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
			return nil, errors.New("SYNAPSE_API_KEY was rejected by Synapse: check that it is a project API key that hasn't been revoked")
		}
		return nil, fmt.Errorf("check SYNAPSE_URL and SYNAPSE_API_KEY: %w", err)
	}
	return c, nil
}
