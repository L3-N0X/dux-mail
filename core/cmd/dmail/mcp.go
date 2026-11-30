package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/arqueon/dux-mail/core/config"
	"github.com/arqueon/dux-mail/core/internal/gmailmcp"
	"github.com/arqueon/dux-mail/core/internal/mcp"
)

func envBoolDefault(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func mcpCmd() *cobra.Command {
	var (
		modeFlag         string
		socketFlag       string
		noAuto           bool
		noDaemon         bool
		gmailBackendFlag string
		gmailEndpoint    string
	)

	defaultMode := os.Getenv("DMAIL_MCP_MODE")
	if defaultMode == "" {
		defaultMode = string(mcp.ModeFull)
	}
	defaultBackend := os.Getenv("DMAIL_MCP_GMAIL_BACKEND")
	if defaultBackend == "" {
		defaultBackend = string(mcp.GmailBackendOfficial)
	}
	defaultEndpoint := os.Getenv("DMAIL_MCP_GMAIL_ENDPOINT")
	if defaultEndpoint == "" {
		defaultEndpoint = "auto"
	}
	defaultNoDaemon := envBoolDefault("DMAIL_MCP_NO_DAEMON", false)

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the Model Context Protocol (MCP) server over stdio for AI agents",
		Long: "Expose Dux Mail over MCP (stdio JSON-RPC 2.0) so AI agents can read, search,\n" +
			"draft, triage, and send mail. Gmail accounts route through Google's official\n" +
			"Workspace MCP server (gmailmcp.googleapis.com) with a dedicated AI-agent OAuth client.\n\n" +
			"Permission modes (--mode):\n" +
			"  full          All tools enabled, including send_email, reply_thread, forward_thread, and trash_threads (default)\n" +
			"  draft         Read, search, silent attachments (non-Google), drafts, and reversible triage\n" +
			"  draft-strict  Read, search, silent attachments (non-Google), and drafts only (no triage or sending)\n" +
			"  readonly      Read, search, sync, and silent attachment caching (non-Google) only",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Ensure slog never writes to stdout during an MCP stdio session.
			slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

			mode, err := mcp.ParseMode(modeFlag)
			if err != nil {
				return err
			}
			backend, err := mcp.ParseGmailBackend(gmailBackendFlag)
			if err != nil {
				return err
			}
			epClean := strings.TrimSpace(gmailEndpoint)
			if epClean != "" && !strings.EqualFold(epClean, "auto") {
				if _, err := gmailmcp.ResolveEndpoint(epClean); err != nil {
					return err
				}
			}

			ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer cancel()

			var invoker mcp.IPCInvoker
			if !noDaemon {
				dialer := &mcp.DaemonDialer{
					SocketPath: socketFlag,
					AutoStart:  !noAuto && socketFlag == "",
				}
				defer dialer.Close()
				invoker = dialer
			}

			var gateway *gmailmcp.Gateway
			if backend != mcp.GmailBackendLegacy {
				cfg, cfgErr := config.Load()
				if cfgErr != nil {
					return fmt.Errorf("load config: %w", cfgErr)
				}
				gateway = gmailmcp.NewGateway(gmailmcp.Options{
					DefaultEndpoint: epClean,
					EnvClientID:     cfg.GoogleAgentClientID,
					EnvClientSecret: cfg.GoogleAgentClientSecret,
					OAuthBindAddr:   cfg.OAuthBindAddr,
				})
			}

			srv := mcp.NewServer(mcp.Options{
				Invoker:       invoker,
				Mode:          mode,
				Version:       Version,
				GmailBackend:  backend,
				GmailEndpoint: epClean,
				GmailGateway:  gateway,
			})
			return srv.Serve(ctx, os.Stdin, os.Stdout)
		},
	}

	cmd.Flags().StringVar(&modeFlag, "mode", defaultMode, "permission mode: full|draft|draft-strict|readonly")
	cmd.Flags().StringVar(&socketFlag, "socket", "", "override daemon unix socket path")
	cmd.Flags().BoolVar(&noAuto, "no-autostart", false, "do not auto-start the dmail daemon when offline")
	cmd.Flags().BoolVar(&noDaemon, "no-daemon", defaultNoDaemon, "run standalone using only official Gmail MCP without connecting to the local daemon")
	cmd.Flags().StringVar(&gmailBackendFlag, "gmail-backend", defaultBackend, "Gmail MCP backend policy: official|auto|legacy")
	cmd.Flags().StringVar(&gmailEndpoint, "gmail-endpoint", defaultEndpoint, "Google Workspace Gmail MCP endpoint: auto|v1|v1self")

	cmd.AddCommand(mcpAuthCmd())
	return cmd
}
