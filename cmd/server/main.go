package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agent-runner/agent-runner/internal/api"
	"github.com/agent-runner/agent-runner/internal/clisetup"
	"github.com/agent-runner/agent-runner/internal/config"
	"github.com/agent-runner/agent-runner/internal/mcpsetup"
	"github.com/agent-runner/agent-runner/internal/scheduler"
	tmpl "github.com/agent-runner/agent-runner/internal/template"
	"github.com/agent-runner/agent-runner/internal/tracing"
	simpleworkflow "github.com/tendant/simple-workflow"
)

// Build-time variables — set via -ldflags "-X main.buildTime=..."
var buildTime = "unknown"

func main() {
	switch cmd, code := parseArgs(os.Args[1:], os.Stdout); cmd {
	case cmdRunSession:
		os.Exit(runSession(os.Args[2:]))
	case cmdExit:
		os.Exit(code)
	}
	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	slog.Info("agent-runner starting", versionAttrs()...)

	// Log configuration summary
	slog.Info("configuration loaded",
		"project_dir", cfg.ProjectDir,
		"repo_cache_root", cfg.RepoCacheRoot,
		"logs_root", cfg.LogsRoot,
		"tmp_root", cfg.TmpRoot,
		"memory_dir", cfg.MemoryDir,
		"max_runtime_seconds", cfg.MaxRuntimeSeconds,
		"max_concurrent_jobs", cfg.MaxConcurrentJobs,
	)
	if cfg.API.APIKey != "" {
		slog.Info("API key authentication enabled")
	}
	if cfg.Agent.Model != "" || cfg.Agent.FastModel != "" {
		// reasoning_model is what actually reaches the CLI invocation for both
		// real task iterations and the analyzer/planner fallback — logged
		// explicitly since it silently defaulted to the CLI's own built-in
		// model (not "model") whenever it wasn't set.
		slog.Info("agent configured", "cli", cfg.Agent.CLI, "model", cfg.Agent.Model, "fast_model", cfg.Agent.FastModel)
	}

	// Warn about strict sandbox mode limitations
	if cfg.Agent.SandboxMode == "strict" {
		slog.Warn("sandbox in strict mode",
			"limitation", "port 22 (SSH) is blocked; agents cannot SSH to servers",
			"suggestion", "use AGENT_SANDBOX=permissive for SSH access, or AGENT_SANDBOX=off to disable sandbox")
	}

	for _, w := range clisetup.BootstrapWarnings(cfg.Agent.CLI, cfg.Agent.Provider) {
		slog.Warn("startup warning", "msg", w)
	}

	// Who am I: one runner directory is one agent. Logged first so multiple
	// runners (and their chats) are distinguishable at a glance.
	slog.Info("agent identity",
		"dir", cfg.ProjectDir,
		"agent", filepath.Base(cfg.ProjectDir),
		"isolated", cfg.Agent.Isolated,
	)

	// Isolated runners provision agent-home when the executor is built
	// (applyIsolation); legacy runners reconcile mcp.json into the host CLI
	// config here.
	if !cfg.Agent.Isolated {
		if mcpCfg, err := mcpsetup.Load(mcpsetup.DefaultPath); err != nil {
			slog.Warn("mcp declaration invalid", "path", mcpsetup.DefaultPath, "error", err)
		} else if mcpCfg != nil {
			for _, res := range mcpsetup.Ensure(clisetup.ResolveCLI(cfg.Agent.CLI), mcpCfg) {
				if res.Err != nil {
					slog.Warn("mcp setup", "server", res.Name, "cli", res.CLI, "error", res.Err)
				} else {
					slog.Info("mcp setup", "server", res.Name, "cli", res.CLI, "action", res.Action)
				}
			}
		}
	}
	if cfg.Agent.PromptFile != "" {
		slog.Info("agent prompt file", "path", cfg.Agent.PromptFile)
	}
	if cfg.Telegram.BotToken != "" {
		slog.Info("telegram bot enabled")
	}

	// Log memory contents at startup. Sessions pull from git themselves
	// (MemoryPullOnStart=true by default), so no pull here to avoid double-pulling
	// on the first session after reboot.
	if cfg.MemoryDir != "" {
		retrieval := tmpl.Retrieve(cfg.MemoryDir)
		if len(retrieval.Files) > 0 {
			names := make([]string, len(retrieval.Files))
			for i, f := range retrieval.Files {
				names[i] = f.Name
			}
			slog.Info("memory loaded", "files", len(retrieval.Files), "sections", strings.Join(names, ", "))
		} else {
			slog.Info("memory loaded", "files", 0)
		}
	}

	// Tracing: no-op unless TRACING_ENABLED=true; spans go to the OTLP
	// collector named by OTEL_EXPORTER_OTLP_ENDPOINT.
	shutdownTracing, err := tracing.Init(context.Background(), tracing.Config{
		Enabled:     cfg.Tracing.Enabled,
		ServiceName: cfg.Tracing.ServiceName,
		Protocol:    cfg.Tracing.Protocol,
		Version:     versionTag(),
	})
	if err != nil {
		slog.Error("failed to initialize tracing", "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := shutdownTracing(context.Background()); err != nil {
			slog.Warn("tracing shutdown", "error", err)
		}
	}()

	// Create and start server
	server := api.NewServer(cfg)

	// Conditionally start hybrid scheduler
	if cfg.Scheduler.Enabled {
		slog.Info("scheduler enabled",
			"db", cfg.Scheduler.DatabaseURL, "prefix", cfg.Scheduler.TypePrefix,
			"lease_seconds", cfg.Scheduler.LeaseDuration, "poll_cap_seconds", cfg.Scheduler.PollCap)
		if cfg.Scheduler.DatabaseURL == "" {
			slog.Error("SCHEDULER_DATABASE_URL is required when SCHEDULER_ENABLED=true")
			os.Exit(1)
		}

		bridge := api.NewRunnerBridge(server.Handlers())
		r, err := scheduler.New(scheduler.Config{
			DatabaseURL:       cfg.Scheduler.DatabaseURL,
			AgentID:           cfg.Scheduler.AgentID,
			LeaseDuration:     time.Duration(cfg.Scheduler.LeaseDuration) * time.Second,
			PollCap:           time.Duration(cfg.Scheduler.PollCap) * time.Second,
			HeartbeatInterval: time.Duration(cfg.Scheduler.HeartbeatInterval) * time.Second,
			MaxAttempts:       cfg.Scheduler.MaxAttempts,
			TypePrefix:        cfg.Scheduler.TypePrefix,
			MemoryDir:         cfg.MemoryDir,
		}, bridge)
		if err != nil {
			slog.Error("failed to create scheduler", "error", err)
			os.Exit(1)
		}
		server.SetScheduler(r)

		// Create workflow client for agent scheduling
		swClient := simpleworkflow.NewClientWithDB(r.DB(), r.Dialect())
		server.Handlers().SetWorkflowClient(api.NewWorkflowScheduler(swClient, cfg.Scheduler.MaxAttempts))
		server.Handlers().SetRunnerDB(scheduler.NewDebugDB(r.DB(), r.Dialect().DriverName()))
		slog.Info("scheduler workflow client initialized")

		go func() {
			slog.Info("scheduler starting")
			if err := r.Start(context.Background()); err != nil {
				slog.Error("scheduler error", "error", err)
			}
		}()
	} else {
		slog.Info("scheduler disabled (set SCHEDULER_ENABLED=true and SCHEDULER_DATABASE_URL to enable)")
	}

	if err := server.Start(); err != nil {
		slog.Error("server error", "error", err)
		shutdownTracing(context.Background())
		os.Exit(1)
	}
}
