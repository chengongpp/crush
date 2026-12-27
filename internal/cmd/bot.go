package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/bot"
	"github.com/charmbracelet/crush/internal/client"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/env"
	crushlog "github.com/charmbracelet/crush/internal/log"
	"github.com/charmbracelet/crush/internal/server"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
)

var (
	botHost         string
	botAllowedHost  []string
	botName         string
	botSelfURL      string
	botHomeDir      string
	botMemory       bool
	botHelperAgents bool
	botVerdictGate  bool
	botReviewChecks bool
	botMaxTasks     int
)

func init() {
	botCmd.PersistentFlags().StringVarP(&botHost, "host", "H", server.DefaultHost(), "Bot server host (HTTP, TCP or Unix socket)")
	botCmd.Flags().StringArrayVar(&botAllowedHost, "allow-host", nil, "Additional Host header value accepted over TCP (repeatable)")
	botCmd.Flags().StringVar(&botName, "name", "", "Display identity of this Bot when exchanging peer mail")
	botCmd.Flags().StringVar(&botSelfURL, "self-url", "", "Reachable HTTP/HTTPS base URL advertised as reply_to_url in peer mail")
	botCmd.Flags().StringVar(&botHomeDir, "bot-dir", "", "Directory for Bot data, spaces, memory, and backups (defaults to <globalDataDir>/bot)")
	botCmd.Flags().BoolVar(&botMemory, "memory", false, "Enable Bot isolated long-term MEMORY.md and remember tool")
	botCmd.Flags().BoolVar(&botHelperAgents, "helper-agents", true, "Enable read-only explore/verifier helper sub-agents")
	botCmd.Flags().BoolVar(&botVerdictGate, "verdict-gate", false, "Enable two-step async review verdict gate (review_of + assignment_claim_verdict)")
	botCmd.Flags().BoolVar(&botReviewChecks, "review-checks", true, "Enable typed done_when file checks on task reports")
	botCmd.Flags().IntVar(&botMaxTasks, "max-tasks", bot.DefaultMaxActiveAssignments, "Maximum concurrent delegated tasks")

	botCmd.AddCommand(
		botStatusCmd,
		botSendCmd,
		botCompactCmd,
		botResetCmd,
		botSpacesCmd,
		botTasksCmd,
		botLedgerCmd,
		botInboxCmd,
	)
	rootCmd.AddCommand(botCmd)
}

var botCmd = &cobra.Command{
	Use:   "bot",
	Short: "Start Crush in Bunny-style Bot Coordinator mode (built on server mode)",
	Long: `Start the Crush server with the Bunny-style Bot Coordinator enabled.

Bot mode runs a persistent coordinator main conversation with faithful segment
context management (frozen prompt/tool prefixes, per-turn <wake> + <mcode-state>
delta injection, soft/hard-line segment compaction with 5-section handoff headers
and retention, zero-LLM emergency rebuilds, manual context reset, working-state
ledger, task spaces with context.md, and full-history recall search) while
delegating execution tasks to independent Crush workspaces and sessions.

Usage:

  # Start Bot Coordinator over HTTP
  crush bot --host http://127.0.0.1:8080

  # Interact with a running Bot Coordinator
  crush bot status --host http://127.0.0.1:8080
  crush bot send "Review the server auth flow" --host http://127.0.0.1:8080
  crush bot compact --host http://127.0.0.1:8080
  crush bot reset --host http://127.0.0.1:8080
`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		token, tokenSet := takeServerToken()

		dataDir, err := cmd.Flags().GetString("data-dir")
		if err != nil {
			return fmt.Errorf("failed to get data directory: %w", err)
		}
		debug, err := cmd.Flags().GetBool("debug")
		if err != nil {
			return fmt.Errorf("failed to get debug flag: %w", err)
		}

		cfg, err := config.Load(cmd.Context(), config.GlobalWorkspaceDir(), dataDir, debug)
		if err != nil {
			return fmt.Errorf("failed to load configuration: %w", err)
		}
		cfg.Config().Options.Experimental.ExportEnv()

		hostURL, err := server.ParseHostURL(botHost)
		if err != nil {
			return fmt.Errorf("invalid bot server host: %w", err)
		}

		logFile := serverLogFile(hostURL)
		if term.IsTerminal(os.Stderr.Fd()) {
			crushlog.Setup(logFile, debug, os.Stderr)
		} else {
			crushlog.Setup(logFile, debug)
		}

		opts := resolveBotOptions(cmd, cfg.Config())

		srv := server.NewServer(cfg, hostURL.Scheme, hostURL.Host)
		srv.AllowHosts(botAllowedHost...)
		srv.SetLogger(slog.Default())
		if server.IsTCP(hostURL) {
			_, inConfig := env.Lookup(cfg.Config().Env, config.ServerTokenEnv)
			switch {
			case tokenSet:
				if err := srv.RequireToken(token); err != nil {
					return fmt.Errorf("invalid %s: %w", config.ServerTokenEnv, err)
				}
			case inConfig:
				return fmt.Errorf("set %s in the environment, not in the Crush config", config.ServerTokenEnv)
			default:
				slog.Warn("Anyone who can connect can run commands as you; set " + config.ServerTokenEnv + " to require a token")
			}
		}
		srv.DisableIdleShutdown()
		srv.DisableWorkspaceAutoClose()

		botSvc, err := bot.NewService(cmd.Context(), srv.Backend(), opts)
		if err != nil {
			_ = srv.Close()
			return fmt.Errorf("failed to initialize bot coordinator: %w", err)
		}
		srv.SetBot(botSvc)

		slog.Info("Starting Crush Bot Coordinator server...",
			"addr", botHost,
			"bot_dir", opts.HomeDir,
			"main_session", botSvc.MainSessionID(),
			"memory", opts.MemoryEnabled,
			"helper_agents", opts.HelperAgents,
			"verdict_gate", opts.VerdictGate,
		)
		if server.IsTCP(hostURL) {
			slog.Info("Embedded Web UI available", "url", "http://"+hostURL.Host+"/")
		}

		errch := make(chan error, 1)
		go func() {
			errch <- srv.ListenAndServe()
		}()

		if err = awaitStop(cmd.Context(), srv, errch); err != nil {
			if !errors.Is(err, server.ErrServerClosed) {
				_ = srv.Close()
				slog.Error("Bot server error", "error", err)
				return fmt.Errorf("bot server error: %w", err)
			}
		}

		if errors.Is(err, server.ErrServerClosed) {
			return nil
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), 15*time.Second)
		defer cancel()

		slog.Info("Shutting down Bot Coordinator server...")
		if err := srv.Shutdown(ctx); err != nil {
			slog.Error("Failed to shutdown bot server", "error", err)
			return fmt.Errorf("failed to shutdown bot server: %w", err)
		}
		return nil
	},
}

func resolveBotOptions(cmd *cobra.Command, cfg *config.Config) bot.Options {
	name := botName
	selfURL := botSelfURL
	homeDir := botHomeDir
	memEnabled := botMemory
	helperAgents := botHelperAgents
	verdictGate := botVerdictGate
	reviewChecks := botReviewChecks
	maxTasks := botMaxTasks
	var peers map[string]bot.PeerConfig
	var trustedPGP map[string]string

	if cfg != nil && cfg.Bot != nil {
		if !cmd.Flags().Changed("name") && cfg.Bot.Name != "" {
			name = cfg.Bot.Name
		}
		if !cmd.Flags().Changed("self-url") && cfg.Bot.SelfURL != "" {
			selfURL = cfg.Bot.SelfURL
		}
		if !cmd.Flags().Changed("bot-dir") && cfg.Bot.HomeDir != "" {
			homeDir = cfg.Bot.HomeDir
		}
		if !cmd.Flags().Changed("memory") {
			memEnabled = cfg.Bot.MemoryEnabled
		}
		if !cmd.Flags().Changed("helper-agents") {
			helperAgents = cfg.Bot.HelperAgentsEnabled()
		}
		if !cmd.Flags().Changed("verdict-gate") {
			verdictGate = cfg.Bot.VerdictGate
		}
		if !cmd.Flags().Changed("review-checks") {
			reviewChecks = cfg.Bot.ReviewChecksEnabled()
		}
		if !cmd.Flags().Changed("max-tasks") && cfg.Bot.MaxActiveAssignments > 0 {
			maxTasks = cfg.Bot.MaxActiveAssignments
		}
		if len(cfg.Bot.Peers) > 0 {
			peers = make(map[string]bot.PeerConfig, len(cfg.Bot.Peers))
			for k, p := range cfg.Bot.Peers {
				peers[k] = bot.PeerConfig{
					URL:     p.URL,
					Token:   p.Token,
					Headers: p.Headers,
				}
			}
		}
		if len(cfg.Bot.TrustedPGPKeys) > 0 {
			trustedPGP = make(map[string]string, len(cfg.Bot.TrustedPGPKeys))
			for k, v := range cfg.Bot.TrustedPGPKeys {
				trustedPGP[k] = v
			}
		}
	}
	if selfURL == "" && (strings.HasPrefix(botHost, "http://") || strings.HasPrefix(botHost, "https://")) {
		selfURL = strings.TrimRight(botHost, "/")
	}
	if homeDir == "" {
		homeDir = filepath.Join(config.GlobalWorkspaceDir(), "bot")
	}
	return bot.Options{
		Name:                 name,
		SelfURL:              selfURL,
		HomeDir:              homeDir,
		MemoryEnabled:        memEnabled,
		HelperAgents:         helperAgents,
		VerdictGate:          verdictGate,
		ReviewChecks:         reviewChecks,
		MaxActiveAssignments: maxTasks,
		Peers:                peers,
		TrustedPGPKeys:       trustedPGP,
	}
}

// --- Bot CLI Client Subcommands ---

var botStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show Bot Coordinator status and context budget layers",
	RunE: func(cmd *cobra.Command, _ []string) error {
		return botHTTPGetAndPrint(cmd.Context(), "/v1/bot/status")
	},
}

var botCompactCmd = &cobra.Command{
	Use:   "compact",
	Short: "Run manual synchronous segment compaction on the Bot main conversation",
	RunE: func(cmd *cobra.Command, _ []string) error {
		return botHTTPPostAndPrint(cmd.Context(), "/v1/bot/compact", nil)
	},
}

var botResetCmd = &cobra.Command{
	Use:   "reset",
	Short: "Perform a zero-LLM manual context reset (/new-bot) preserving history for search",
	RunE: func(cmd *cobra.Command, _ []string) error {
		return botHTTPPostAndPrint(cmd.Context(), "/v1/bot/reset", nil)
	},
}

var botSpacesCmd = &cobra.Command{
	Use:   "spaces",
	Short: "List Bot task spaces",
	RunE: func(cmd *cobra.Command, _ []string) error {
		return botHTTPGetAndPrint(cmd.Context(), "/v1/bot/spaces")
	},
}

var botTasksCmd = &cobra.Command{
	Use:   "tasks",
	Short: "List Bot delegated assignment tasks",
	RunE: func(cmd *cobra.Command, _ []string) error {
		return botHTTPGetAndPrint(cmd.Context(), "/v1/bot/tasks")
	},
}

var botLedgerCmd = &cobra.Command{
	Use:   "ledger",
	Short: "List Bot working-state ledger entries",
	RunE: func(cmd *cobra.Command, _ []string) error {
		return botHTTPGetAndPrint(cmd.Context(), "/v1/bot/ledger")
	},
}

var botInboxCmd = &cobra.Command{
	Use:   "inbox",
	Short: "List Bot inbox messages",
	RunE: func(cmd *cobra.Command, _ []string) error {
		return botHTTPGetAndPrint(cmd.Context(), "/v1/bot/inbox")
	},
}

var botSendCmd = &cobra.Command{
	Use:   "send <message>",
	Short: "Send a message to the Bot Coordinator and stream its reply bubbles",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		prompt := strings.Join(args, " ")
		httpClient, baseURL, err := newBotHTTPClient(botHost)
		if err != nil {
			return err
		}

		// Subscribe to SSE events before sending so no early bubbles are missed.
		sseCtx, cancelSSE := context.WithCancel(cmd.Context())
		defer cancelSSE()

		sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL+"/v1/bot/events", nil)
		if err != nil {
			return err
		}
		applyBotAuthHeader(sseReq)
		sseResp, err := httpClient.Do(sseReq)
		if err != nil {
			return fmt.Errorf("failed to connect to bot events: %w", err)
		}
		defer sseResp.Body.Close()
		if sseResp.StatusCode >= 300 {
			body, _ := io.ReadAll(sseResp.Body)
			return fmt.Errorf("bot events failed (%d): %s", sseResp.StatusCode, strings.TrimSpace(string(body)))
		}

		// Post the user message.
		payload, _ := json.Marshal(map[string]any{"prompt": prompt})
		postReq, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, baseURL+"/v1/bot/messages", bytes.NewReader(payload))
		if err != nil {
			return err
		}
		postReq.Header.Set("Content-Type", "application/json")
		applyBotAuthHeader(postReq)
		postResp, err := httpClient.Do(postReq)
		if err != nil {
			return fmt.Errorf("failed to send bot message: %w", err)
		}
		postBody, _ := io.ReadAll(postResp.Body)
		postResp.Body.Close()
		if postResp.StatusCode >= 300 {
			return fmt.Errorf("bot send failed (%d): %s", postResp.StatusCode, strings.TrimSpace(string(postBody)))
		}

		// Stream bubbles until turn_finish.
		scanner := bufio.NewScanner(sseResp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ev bot.Event
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
				continue
			}
			switch ev.Type {
			case bot.EventUserBubble:
				for _, b := range ev.Bubbles {
					fmt.Println(b)
				}
			case bot.EventTurnFinish:
				if ev.Error != "" {
					return errors.New(ev.Error)
				}
				return nil
			}
		}
		return scanner.Err()
	},
}

func newBotHTTPClient(host string) (*http.Client, string, error) {
	hostURL, err := server.ParseHostURL(host)
	if err != nil {
		return nil, "", fmt.Errorf("invalid bot server host: %w", err)
	}
	c, err := client.NewClient(config.GlobalWorkspaceDir(), hostURL.Scheme, hostURL.Host)
	if err != nil {
		return nil, "", err
	}
	return c.HTTPClient(), c.BaseURL(), nil
}

func applyBotAuthHeader(req *http.Request) {
	if token := strings.TrimSpace(os.Getenv(config.ServerTokenEnv)); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func botHTTPGetAndPrint(ctx context.Context, path string) error {
	httpClient, baseURL, err := newBotHTTPClient(botHost)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		return err
	}
	applyBotAuthHeader(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("request failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return printPrettyJSON(body)
}

func botHTTPPostAndPrint(ctx context.Context, path string, payload any) error {
	httpClient, baseURL, err := newBotHTTPClient(botHost)
	if err != nil {
		return err
	}
	var reader io.Reader
	if payload != nil {
		raw, _ := json.Marshal(payload)
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	applyBotAuthHeader(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("request failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return printPrettyJSON(body)
}

func printPrettyJSON(raw []byte) error {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		fmt.Println(string(raw))
		return nil
	}
	fmt.Println(buf.String())
	return nil
}
