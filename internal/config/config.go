package config

import (
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// defaultDataDir returns the default base directory for all mutable
// agent-runner data: the process working directory. One runner directory is
// one agent — its identity (mcp.json, prompts, .env) and its state (logs,
// memory, workspaces, agent-home) belong together, so two agents never share
// state. Set DATA_DIR to override.
func defaultDataDir() string {
	return "."
}

// Config represents the application configuration
type Config struct {
	// Directory paths
	ProjectDir    string // Resolved CWD at startup — the project root
	DataDir       string // DATA_DIR: base of the roots below; holds .env.local
	RepoCacheRoot string
	LogsRoot      string
	TmpRoot       string
	StateRoot     string // durable runner state (session journal); survives restarts unlike TmpRoot
	OutputsRoot   string // persistent storage for _send/ files across sessions
	UploadsRoot   string // persistent storage for files uploaded by users via bots
	ChatsRoot     string // CHATS_ROOT (DATA_DIR/chats): every chat's messages, for runs to look back on (internal/chatlog)
	// RescueRoot (AGENT_RESCUE_ROOT, DATA_DIR/rescued) keeps a workspace's
	// unsaved work before the workspace is removed, for RescueRetention
	// (AGENT_RESCUE_RETENTION, default 30 days).
	RescueRoot      string
	RescueRetention time.Duration
	MemoryDir       string // Convention: ./memory (seeded defaults + daily logs + curated memory)
	SecretsFile     string // DATA_DIR/secrets.json: the agent's secrets (/env secret), apart from the runner's .env
	// RunnerSecretsFile (STATE_ROOT/runner-secrets.json) holds agent-runner's
	// own secrets (/config secret): credentials the runner uses for the agent
	// and never hands it, such as the ones the sandbox's gateway adds to
	// requests (AGENT_SANDBOX_INJECT).
	RunnerSecretsFile string
	EnvFile           string // DATA_DIR/env.json: the agent's plain settings (/env set)
	ReposFile         string // DATA_DIR/repos.json: the repos agents work on (/repo; REPOS_DESIGN.md)

	// Execution limits
	MaxRuntimeSeconds int
	MaxConcurrentJobs int

	// Git settings
	GitPushRetries           int
	GitPushRetryDelaySeconds int

	// Validation settings
	Validation ValidationConfig

	// API settings
	API APIConfig

	// Agent mode settings
	Agent AgentConfig

	// Telegram bot settings
	Telegram TelegramConfig

	// Stream bot settings
	Stream StreamConfig

	// WeChat bot settings
	WeChat WeChatConfig

	// Shared fast-LLM slot (analyzer, planner, curator)
	FastLLM FastLLMConfig

	// Workflow scheduler settings
	Scheduler SchedulerConfig

	// Cleanup settings
	JobRetentionSeconds     int
	StartupCleanupStaleJobs bool
	LogRetentionDays        int // Delete log files older than this many days (0 = keep forever)

	// Tracing settings
	Tracing TracingConfig

	// WelcomeEnabled sends a one-time intro message on a conversation's first
	// contact with any bot (WELCOME_ENABLED, default: true). Text overridable
	// via MEMORY_DIR/WELCOME.md.
	WelcomeEnabled bool
}

// AgentConfig contains agent mode settings
type AgentConfig struct {
	MaxIterations        int
	MaxTotalSeconds      int
	MaxIterationSeconds  int
	SystemPrompt         string   // Path to base agent prompt (agent.md) — always loaded
	PromptFile           string   // Path to workflow prompt template (prompt.md) — optional overlay
	Paths                []string // Comma-separated allowed paths
	Author               string
	CommitPrefix         string
	Provider             string   // provider for the work model (AGENT_PROVIDER, or first segment of AGENT_MODEL)
	Model                string   // AGENT_MODEL — the model doing real work at the agent CLI
	FastProvider         string   // provider for the fast tier (AGENT_FAST_PROVIDER, or first segment of AGENT_FAST_MODEL)
	FastModel            string   // AGENT_FAST_MODEL — optional cheap tier feeding the fast-LLM slot; defaults to Model
	MaxTurns             int      // Optional: --max-turns flag for agentic turns per CLI invocation
	CLI                  string   // CLI backend: "pi" (default), "claude", "codex", or "opencode"
	SandboxMode          string   // AGENT_SANDBOX — off (default) | permissive | strict
	SandboxBackend       string   // AGENT_SANDBOX_BACKEND — "" or agentbox (the only one: gVisor on Linux, Seatbelt on macOS)
	SandboxPolicyFile    string   // AGENT_SANDBOX_POLICY — optional JSON SandboxSpec for the system layer
	SandboxMemory        string   // AGENT_SANDBOX_MEMORY — memory cap for every sandbox run ("4g"); overrides the policy's memory_bytes
	SandboxPIDs          string   // AGENT_SANDBOX_PIDS — process/thread cap for every sandbox run; overrides the policy's pids
	SandboxCPUs          string   // AGENT_SANDBOX_CPUS — CPU cap for every sandbox run, in cores ("2", "1.5"); overrides the policy's cpus
	SandboxDisk          string   // AGENT_SANDBOX_DISK — disk cap on what a sandbox run's workspace, home and tmp hold ("20g"); overrides the policy's disk_bytes
	SandboxEvidence      string   // AGENT_SANDBOX_EVIDENCE — conformance report; only proven capabilities are claimed
	Name                 string   // AGENT_NAME — this agent's name, on every sandboxed run's audit record (default: INSTANCE)
	SandboxAuditDir      string   // AGENT_SANDBOX_AUDIT_DIR — security record of every run (for agent-gate), as JSONL segments; unset: DATA_DIR/audit; "off": none
	SandboxAuditSegment  string   // AGENT_SANDBOX_AUDIT_SEGMENT — size of one audit segment ("10m", the default)
	SandboxAuditKeep     string   // AGENT_SANDBOX_AUDIT_KEEP — audit segments kept, the newest ("10", the default; "0": all)
	SandboxLedgerURL     string   // AGENT_SANDBOX_LEDGER_URL — ledger-gate's base URL: model channels to it carry the run id (Agentbox-Run-Id)
	SandboxDowngrade     []string // AGENT_SANDBOX_MODEL_DOWNGRADE — providers whose calls a ledger-gate upstream may serve with a cheaper fallback model (X-Allow-Model-Fallback); default none, and the proxy strips the header the sandbox sends
	SandboxMetering      []string // AGENT_SANDBOX_METERING — provider=ledger|broker|none, how a channel's calls are metered on the audit record (default: ledger for a ledger-gate upstream, else broker)
	SandboxModelBudget   float64  // AGENT_SANDBOX_MODEL_BUDGET_USD — per run, what broker-metered model calls may use at list price; the proxy refuses calls once it is spent (0: no budget)
	SandboxEnvAllow      []string // AGENT_SANDBOX_ENV_ALLOW — host env var names passed into the sandbox
	SandboxRead          string   // AGENT_SANDBOX_READ — "scoped" (the default and only value; "host" is rejected)
	SandboxReadAllow     []string // AGENT_SANDBOX_READ_ALLOW — extra host paths readable with scoped reads
	SandboxWriteAllow    []string // AGENT_SANDBOX_WRITE_ALLOW — host paths a sandboxed run may read and write (a mail store, a shared data dir)
	SandboxHide          []string // AGENT_SANDBOX_HIDE — host paths hidden from the sandbox even inside a readable or writable path (credentials beside data)
	SandboxInject        string   // AGENT_SANDBOX_INJECT — host:Header=value;... credentials the egress gateway adds to a sandboxed run's HTTPS requests, from the agent's /env secrets ($NAME), which the sandbox then does not get
	SandboxServices      string   // AGENT_SANDBOX_SERVICES — name=host:port,... fixed upstreams (a database, a cache) a sandboxed run reaches by name, outside the egress gateway
	SandboxEgressAllow   []string // AGENT_SANDBOX_EGRESS_ALLOW — agentbox: hosts egress may reach (default any public host)
	SandboxEgressEnforce string   // AGENT_SANDBOX_EGRESS_ENFORCE — enforce (default): refuse hosts the allowlist does not grant | report: reach them and record them as outside it
	SandboxEgressInspect string   // AGENT_SANDBOX_EGRESS_INSPECT — off (default) | on: the egress gateway reads and records every HTTP(S) request (api-visibility-design.md in agent-gate)
	SandboxInspectExcept []string // AGENT_SANDBOX_EGRESS_INSPECT_EXCEPT — hosts never inspected (allowlist patterns): tools that refuse the run's certificate
	SandboxEgressMode    string   // AGENT_SANDBOX_EGRESS_MODE — agentbox: auto (default) | transparent | proxy
	SandboxEgressPorts   []int    // AGENT_SANDBOX_EGRESS_PORTS — allowed destination ports (default: 443,80 for strict; 443,80,22 for permissive)
	SandboxModelProxy    bool     // AGENT_SANDBOX_MODEL_PROXY — claude reaches the model through a per-run proxy holding the credential (default true)
	SandboxCodexLogin    string   // AGENT_SANDBOX_CODEX_LOGIN — a codex ChatGPT login (auth.json) for sandboxed codex, through the proxy; unset: codex's own when AGENT_CLI=codex without OPENAI_API_KEY; "off": none
	Isolated             bool     // AGENT_ISOLATED — spawn executors inside agent-home/ (own MCP/skills/credentials)
	SkillsDir            string   // AGENT_SKILLS_DIR — directory of skills pre-populated in every workspace
	PlannerEnabled       bool     // Enable planner sub-agent before iteration loop
	ReviewerEnabled      bool     // Enable reviewer sub-agent after iteration loop (phase 2)
	MaxQueueSize         int      // Maximum number of queued agent sessions
	MaxConcurrent        int      // AGENT_MAX_CONCURRENT — agent sessions allowed to run at once (1 = serial, the default)

	// Multi-turn tasks (TASKS_DESIGN.md). Off by default: each chat message
	// then starts an independent run, as before.
	TasksEnabled      bool          // AGENT_TASKS_ENABLED (default true; false = one-shot runs)
	JobReportRetry    time.Duration // AGENT_JOB_REPORT_RETRY — how long a runner keeps retrying the dispatcher (JOBS_DESIGN.md §7.2; default 15m)
	JobMaxOutputBytes int           // AGENT_JOB_MAX_OUTPUT_BYTES — cap on the _send/ files a runner sends in its result (default 24 MiB)
	ExecutionBackend  string        // AGENT_EXECUTION_BACKEND — where sessions run: "local" (in process, the default) or "subprocess" (JOBS_DESIGN.md §6)
	JobDispatcherURL  string        // AGENT_JOB_DISPATCHER_URL — the URL runners reach this server at (default http://<BIND>, loopback for 0.0.0.0)
	JobRunnerBin      string        // AGENT_JOB_RUNNER_BIN — the agent-runner binary the subprocess backend starts (default: this one)
	JobHeartbeat      time.Duration // AGENT_JOB_HEARTBEAT — a runner not heard from this long is checked, and failed if gone (default 2m)
	JobStopGrace      time.Duration // AGENT_JOB_STOP_GRACE — how long a stopped session's runner gets before it is ended (default 2m)
	TaskRetention     time.Duration // AGENT_TASK_RETENTION — keep a done task's workspace this long for feedback (default 24h)
	TaskMaxTurns      int           // AGENT_TASK_MAX_TURNS — turns before a task pauses for a go-ahead (default 10; 0 = no limit)
	TaskMaxSeconds    time.Duration // AGENT_TASK_MAX_SECONDS — working time before a task pauses (default 4h; 0 = no limit)
	TaskMaxCostUSD    float64       // AGENT_TASK_MAX_COST_USD — spend before a task pauses (default 0 = no limit)
	TaskResumeBackend bool          // AGENT_TASK_RESUME_BACKEND: continue pi/claude/codex conversations across task turns
	ThreadRetention   time.Duration // AGENT_THREAD_RETENTION: how long an idle chat thread's history is kept (default 7 days)
	ChatRetention     time.Duration // AGENT_CHAT_RETENTION: how long each day of a chat's messages is kept under ChatsRoot (default 90 days)
	// Proactive checks (PROACTIVE_DESIGN.md): the agent wakes on its own to
	// look at its agenda and recent failures, and proposes work in a chat.
	Proactive          bool          // AGENT_PROACTIVE — on|off (default off): the kill switch
	ProactiveChat      string        // AGENT_PROACTIVE_CHAT — where proactive threads open: an agent-stream channel id, or "telegram"
	ProactiveInterval  time.Duration // AGENT_PROACTIVE_INTERVAL — time between checks (default 30m, at least 5m)
	ProactiveMaxPosts  int           // AGENT_PROACTIVE_MAX_POSTS — proactive messages per day (default 10)
	ProactiveMaxChecks int           // AGENT_PROACTIVE_MAX_TRIAGES — model calls for proactive triage per day (default 24)
	ProactiveMaxRuns   int           // AGENT_PROACTIVE_MAX_SESSIONS — proactive runs (work started without asking) per day (default 6)
	ProactiveBudgetUSD float64       // AGENT_PROACTIVE_BUDGET_USD — what proactive runs may spend per day (default 5)
	Proposals          bool          // AGENT_PROPOSALS — on|off (default on): sessions may propose changes to their instructions in _proposals/
	Retrospective      bool          // AGENT_RETROSPECTIVE — on|off (default off): a weekly session that reviews the week and proposes changes
	TaskIdleTTL        time.Duration // AGENT_TASK_IDLE_TTL — expire a task waiting for input or paused this long (default 7d)
	MemoryDays         int           // Number of daily memory logs to include (default: 7)
	MemoryPullOnStart  bool          // Pull memory from git before each session
	MemoryCharCap      int           // Max characters in composed memory section (0 = no limit)

	// Post-session memory curation: a cheap LLM pass (uses the fast-LLM
	// config) that distills each session's outcome into lessons.md and
	// compacts over-budget memory files. Opt-in — costs one small LLM call
	// per session.
	MemoryCurationEnabled        bool // AGENT_MEMORY_CURATION_ENABLED (default: false)
	MemoryCurationTimeoutSeconds int  // AGENT_MEMORY_CURATION_TIMEOUT_SECONDS (default: 60)
}

// TelegramConfig contains Telegram bot settings
type TelegramConfig struct {
	BotToken string
	ChatID   int64
}

// StreamConfig contains agent-stream bot settings
type StreamConfig struct {
	ServerURL         string        // STREAM_SERVER_URL
	BotToken          string        // STREAM_BOT_TOKEN (pre-registered bot JWT)
	ChannelIDs        []string      // STREAM_CHANNEL_IDS (STREAM_CONVERSATION_IDS still read); empty = follow every channel the bot is a member of
	DiscoveryInterval time.Duration // STREAM_CHANNEL_DISCOVERY_INTERVAL — how often to re-list the bot's channels when following them (default 30s)
	PollInterval      time.Duration // STREAM_POLL_INTERVAL — if set, use polling instead of SSE (e.g. "3s")
	StateDir          string        // STREAM_STATE_DIR — directory for the per-conversation event-seq cursor; defaults to TmpRoot
	MaxCatchUpBacklog int           // STREAM_MAX_CATCHUP_BACKLOG — cap on messages reacted to after a reconnect gap; older ones in the burst are skipped, not replayed (default: 100)
	// AdminUsers (STREAM_ADMIN_USERS) are the agent-stream user IDs that may
	// run chat commands (/config, /env, /repo, ...), besides the bot's owner.
	AdminUsers []string
}

// WeChatConfig contains WeChat bot settings (iLink API).
type WeChatConfig struct {
	Token      string // WECHAT_TOKEN — bearer token obtained via QR login
	BaseURL    string // WECHAT_BASE_URL — default: https://ilinkai.weixin.qq.com
	CDNBaseURL string // WECHAT_CDN_BASE_URL — media CDN; default: https://novac2c.cdn.weixin.qq.com/c2c
	StateDir   string // WECHAT_STATE_DIR — directory for sync buf cursor; defaults to TmpRoot
	// AllowedUsers (WECHAT_ALLOWED_USERS) are the WeChat user ids that may
	// control the agent; empty: the first user to message the bot, saved.
	AllowedUsers []string
}

// FastLLMConfig configures the shared cheap/fast LLM slot used by the
// conversation analyzer, the planner, and the memory curator. If no
// provider/key is set, the agent's fast tier is used, then key auto-detect,
// then the executor CLI as a last resort.
type FastLLMConfig struct {
	Provider       string // "anthropic" | "openai" | "deepseek" | "" (auto-detect from env)
	Model          string // model ID; provider default used if empty
	APIKey         string // FAST_LLM_API_KEY; falls back to the provider's own env key
	BaseURL        string // override API base URL (e.g. http://localhost:11434 for Ollama)
	TimeoutSeconds int    // per-call timeout; default 30s
}

// SchedulerConfig contains workflow scheduler settings (SCHEDULER_* env vars)
type SchedulerConfig struct {
	Enabled           bool   // SCHEDULER_ENABLED
	DatabaseURL       string // SCHEDULER_DATABASE_URL (postgres:// or sqlite://)
	AgentID           string // SCHEDULER_AGENT_ID (default: hostname-pid)
	LeaseDuration     int    // SCHEDULER_LEASE_DURATION (seconds, default: 60)
	PollCap           int    // SCHEDULER_POLL_CAP (seconds, default: 30)
	HeartbeatInterval int    // SCHEDULER_HEARTBEAT_INTERVAL (seconds, default: 300)
	MaxAttempts       int    // SCHEDULER_MAX_ATTEMPTS (default: 10)
	TypePrefix        string // SCHEDULER_TYPE_PREFIX (default: "agent.")
}

// ValidationConfig contains diff validation settings
type ValidationConfig struct {
	BlockBinaryFiles bool
	BlockedPaths     []string
}

// APIConfig contains HTTP API settings
type APIConfig struct {
	Bind   string
	APIKey string
	// AllowNoKey (API_ALLOW_NO_KEY) lets the API listen beyond loopback
	// without API_KEY: for when something in front of it (a proxy, a
	// firewall) does the authentication.
	AllowNoKey bool
}

// ExposedWithoutKey reports whether the API listens beyond this machine
// with no API_KEY: anyone who reaches it could start agents, read their
// logs and change repos.
func (a APIConfig) ExposedWithoutKey() bool {
	return a.APIKey == "" && !a.AllowNoKey && !loopbackBind(a.Bind)
}

// loopbackBind reports whether a listen address only accepts connections
// from this machine (an empty host listens on every interface).
func loopbackBind(bind string) bool {
	host, _, err := net.SplitHostPort(bind)
	if err != nil {
		host = bind
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// DefaultConfig returns a configuration with default values
func DefaultConfig() *Config {
	return defaultConfigForDataDir(defaultDataDir())
}

// defaultConfigForDataDir builds the default config with all data-directory
// fields (RepoCacheRoot, LogsRoot, etc.) rooted under data. LoadFromEnv calls
// this with the resolved DATA_DIR so an explicit DATA_DIR actually relocates
// state instead of only affecting where .env.local is read from.
func defaultConfigForDataDir(data string) *Config {
	return &Config{
		DataDir:                  data,
		RepoCacheRoot:            filepath.Join(data, "repo-cache"),
		StateRoot:                filepath.Join(data, "state"),
		LogsRoot:                 filepath.Join(data, "logs"),
		TmpRoot:                  filepath.Join(data, "tmp"),
		OutputsRoot:              filepath.Join(data, "outputs"),
		UploadsRoot:              filepath.Join(data, "uploads"),
		ChatsRoot:                filepath.Join(data, "chats"),
		RescueRoot:               filepath.Join(data, "rescued"),
		RescueRetention:          30 * 24 * time.Hour,
		MemoryDir:                filepath.Join(data, "memory"),
		SecretsFile:              filepath.Join(data, "secrets.json"),
		RunnerSecretsFile:        filepath.Join(data, "state", "runner-secrets.json"),
		EnvFile:                  filepath.Join(data, "env.json"),
		ReposFile:                filepath.Join(data, "repos.json"),
		MaxRuntimeSeconds:        300,
		MaxConcurrentJobs:        5,
		GitPushRetries:           3,
		GitPushRetryDelaySeconds: 5,
		Validation: ValidationConfig{
			BlockBinaryFiles: false,
			BlockedPaths: []string{
				".git/",
				".github/",
				".gitlab-ci.yml",
				"secrets/",
				"*.env",
			},
		},
		API: APIConfig{
			Bind:   "127.0.0.1:23400",
			APIKey: "",
		},
		Agent: AgentConfig{
			MaxIterations:       20,
			MaxTotalSeconds:     3600,
			MaxIterationSeconds: 600,
			Author:              "claude-agent",
			CommitPrefix:        "[agent]",
			MaxTurns:            50,
			CLI:                 "pi",
			PlannerEnabled:      true,
			SandboxMode:         "permissive", // default: allow SSH and flexible network access
			SandboxModelProxy:   true,
			MaxQueueSize:        10,
			MaxConcurrent:       1,
			TasksEnabled:        true,
			TaskRetention:       24 * time.Hour,
			JobReportRetry:      15 * time.Minute,
			JobMaxOutputBytes:   24 << 20,
			ExecutionBackend:    "local",
			JobHeartbeat:        2 * time.Minute,
			JobStopGrace:        2 * time.Minute,
			TaskIdleTTL:         7 * 24 * time.Hour,
			ProactiveInterval:   30 * time.Minute,
			ProactiveMaxPosts:   10,
			ProactiveMaxChecks:  24,
			Proposals:           true,
			ProactiveMaxRuns:    6,
			ProactiveBudgetUSD:  5,
			ChatRetention:       90 * 24 * time.Hour,
			TaskResumeBackend:   true,
			TaskMaxTurns:        10,
			TaskMaxSeconds:      4 * time.Hour,
			MemoryDays:          7,
			MemoryCharCap:       12000,
			MemoryPullOnStart:   true,

			MemoryCurationEnabled:        false,
			MemoryCurationTimeoutSeconds: 60,
		},
		Scheduler: SchedulerConfig{
			LeaseDuration:     60,
			PollCap:           30,
			HeartbeatInterval: 300,
			MaxAttempts:       10,
			TypePrefix:        "agent.",
		},
		JobRetentionSeconds:     3600,
		StartupCleanupStaleJobs: true,
		LogRetentionDays:        30,
		Tracing:                 TracingConfig{ServiceName: "agent-runner"},
		WelcomeEnabled:          true,
	}
}

// LoadFromEnv loads configuration from environment variables and optional env
// files. Priority order (highest to lowest):
//
//  1. OS environment      — always wins
//  2. DATA_DIR/.env.local — written by /config set; survives image updates
//  3. AGENT_SECRETS_CMD   — the output of a command, e.g. a secrets manager's (secretscmd.go)
//  4. .env.<instance>     — instance-specific overrides (when INSTANCE is set)
//  5. .env                — base config; committed as a template
//
// When INSTANCE is set (e.g. INSTANCE=prod), the app loads .env.prod.
// DATA_DIR defaults to the process working directory — one runner directory
// is one agent, and its state lives with it.
func LoadFromEnv() (*Config, error) {
	// Determine instance name. Drives the default data dir and instance env file.
	instance := os.Getenv("INSTANCE")

	// Read files lowest-priority first; each layer overwrites keys from the one below.
	// Priority: .env < .env.<instance> < DATA_DIR/.env.local < OS env
	merged, _ := godotenv.Read(".env")
	if instance != "" {
		inst, _ := godotenv.Read(".env." + instance)
		maps.Copy(merged, inst)
	}
	// AGENT_SECRETS_CMD's output sits above the files and below .env.local.
	secrets, err := loadSecretsCmd(merged)
	if err != nil {
		return nil, err
	}
	maps.Copy(merged, secrets)

	// Determine data dir: explicit DATA_DIR wins (checking real OS env first,
	// then .env/.env.<instance> — must happen after those are read, since DATA_DIR
	// itself is commonly set inside .env rather than exported), else the
	// working directory.
	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = merged["DATA_DIR"]
	}
	if dataDir == "" {
		dataDir = defaultDataDir()
	}

	// Wire SetEnvLocal to write to the data dir's .env.local.
	envLocalPath = filepath.Join(dataDir, ".env.local")

	local, _ := godotenv.Read(envLocalPath)
	delete(local, SecretsCmdVar) // only the OS environment and .env name the command
	maps.Copy(merged, local)
	for k, v := range merged {
		if os.Getenv(k) == "" {
			if err := os.Setenv(k, v); err != nil {
				slog.Warn("config: failed to set env var from .env", "key", k, "error", err)
			}
		}
	}

	cfg := defaultConfigForDataDir(dataDir)

	// Capture CWD as the project directory — must happen before any chdir
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("failed to get working directory: %w", err)
	}
	cfg.ProjectDir = cwd

	cfg.RepoCacheRoot = envOrDefault("REPO_CACHE_ROOT", cfg.RepoCacheRoot)
	cfg.StateRoot = envOrDefault("STATE_ROOT", cfg.StateRoot)
	cfg.RunnerSecretsFile = filepath.Join(cfg.StateRoot, "runner-secrets.json")
	cfg.LogsRoot = envOrDefault("LOGS_ROOT", cfg.LogsRoot)
	cfg.TmpRoot = envOrDefault("TMP_ROOT", cfg.TmpRoot)
	cfg.OutputsRoot = envOrDefault("OUTPUTS_ROOT", cfg.OutputsRoot)
	cfg.UploadsRoot = envOrDefault("UPLOADS_ROOT", cfg.UploadsRoot)
	cfg.ChatsRoot = envOrDefault("CHATS_ROOT", cfg.ChatsRoot)
	cfg.RescueRoot = envOrDefault("AGENT_RESCUE_ROOT", cfg.RescueRoot)
	cfg.RescueRetention = envDurationOrDefault("AGENT_RESCUE_RETENTION", cfg.RescueRetention)
	cfg.MemoryDir = envOrDefault("MEMORY_DIR", cfg.MemoryDir)
	cfg.MaxRuntimeSeconds = envIntOrDefault("JOB_MAX_RUNTIME", cfg.MaxRuntimeSeconds)
	cfg.MaxConcurrentJobs = envIntOrDefault("JOB_MAX_CONCURRENT", cfg.MaxConcurrentJobs)
	cfg.GitPushRetries = envIntOrDefault("GIT_PUSH_RETRIES", cfg.GitPushRetries)
	cfg.GitPushRetryDelaySeconds = envIntOrDefault("GIT_PUSH_RETRY_DELAY_SECONDS", cfg.GitPushRetryDelaySeconds)

	cfg.Validation.BlockBinaryFiles = envBoolOrDefault("VALIDATION_BLOCK_BINARY_FILES", cfg.Validation.BlockBinaryFiles)
	cfg.Validation.BlockedPaths = envSliceOrDefault("VALIDATION_BLOCKED_PATHS", cfg.Validation.BlockedPaths)

	// BIND, the API's listen address. Unset, it is "auto": a free port from
	// 23400, so a second agent on the host starts instead of colliding.
	cfg.API.Bind = os.Getenv("BIND")
	if cfg.API.Bind == "" {
		cfg.API.Bind = "auto"
	}
	if isAutoBind(cfg.API.Bind) {
		addr, err := resolveAutoBind(cfg.API.Bind, cfg.StateRoot)
		if err != nil {
			return nil, err
		}
		cfg.API.Bind = addr
	}
	cfg.API.APIKey = envOrDefault("API_KEY", cfg.API.APIKey)
	cfg.API.AllowNoKey = envBoolOrDefault("API_ALLOW_NO_KEY", cfg.API.AllowNoKey)

	cfg.Agent.SystemPrompt = envOrDefault("AGENT_SYSTEM_PROMPT", cfg.Agent.SystemPrompt)
	cfg.Agent.PromptFile = envOrDefault("AGENT_PROMPT_FILE", cfg.Agent.PromptFile)
	cfg.Agent.Paths = envSliceOrDefault("AGENT_PATHS", cfg.Agent.Paths)
	cfg.Agent.Author = envOrDefault("AGENT_AUTHOR", cfg.Agent.Author)
	cfg.Agent.CommitPrefix = envOrDefault("AGENT_COMMIT_PREFIX", cfg.Agent.CommitPrefix)
	cfg.Agent.MaxIterations = envIntOrDefault("AGENT_MAX_ITERATIONS", cfg.Agent.MaxIterations)
	cfg.Agent.MaxTotalSeconds = envIntOrDefault("AGENT_MAX_TOTAL_SECONDS", cfg.Agent.MaxTotalSeconds)
	cfg.Agent.MaxIterationSeconds = envIntOrDefault("AGENT_MAX_ITERATION_SECONDS", cfg.Agent.MaxIterationSeconds)
	cfg.Agent.CLI = envOrDefault("AGENT_CLI", cfg.Agent.CLI)
	cfg.Agent.Isolated = envOrDefault("AGENT_ISOLATED", "") == "true"
	cfg.Agent.SandboxMode = envOrDefault("AGENT_SANDBOX", cfg.Agent.SandboxMode)
	cfg.Agent.SandboxBackend = envOrDefault("AGENT_SANDBOX_BACKEND", cfg.Agent.SandboxBackend)
	cfg.Agent.SandboxPolicyFile = envOrDefault("AGENT_SANDBOX_POLICY", cfg.Agent.SandboxPolicyFile)
	cfg.Agent.SandboxMemory = envOrDefault("AGENT_SANDBOX_MEMORY", cfg.Agent.SandboxMemory)
	cfg.Agent.SandboxPIDs = envOrDefault("AGENT_SANDBOX_PIDS", cfg.Agent.SandboxPIDs)
	cfg.Agent.SandboxCPUs = envOrDefault("AGENT_SANDBOX_CPUS", cfg.Agent.SandboxCPUs)
	cfg.Agent.SandboxDisk = envOrDefault("AGENT_SANDBOX_DISK", cfg.Agent.SandboxDisk)
	cfg.Agent.SandboxEvidence = envOrDefault("AGENT_SANDBOX_EVIDENCE", cfg.Agent.SandboxEvidence)
	cfg.Agent.Name = envOrDefault("AGENT_NAME", envOrDefault("INSTANCE", cfg.Agent.Name))
	// The audit record is kept by default, beside the agent's other state:
	// a run without one is invisible to agent-gate. "off" keeps none.
	cfg.Agent.SandboxAuditDir = envOrDefault("AGENT_SANDBOX_AUDIT_DIR", filepath.Join(dataDir, "audit"))
	if strings.EqualFold(cfg.Agent.SandboxAuditDir, "off") {
		cfg.Agent.SandboxAuditDir = ""
	}
	cfg.Agent.SandboxAuditSegment = envOrDefault("AGENT_SANDBOX_AUDIT_SEGMENT", cfg.Agent.SandboxAuditSegment)
	cfg.Agent.SandboxAuditKeep = envOrDefault("AGENT_SANDBOX_AUDIT_KEEP", cfg.Agent.SandboxAuditKeep)
	cfg.Agent.SandboxLedgerURL = envOrDefault("AGENT_SANDBOX_LEDGER_URL", cfg.Agent.SandboxLedgerURL)
	cfg.Agent.SandboxMetering = envSliceOrDefault("AGENT_SANDBOX_METERING", cfg.Agent.SandboxMetering)
	cfg.Agent.SandboxDowngrade = envSliceOrDefault("AGENT_SANDBOX_MODEL_DOWNGRADE", cfg.Agent.SandboxDowngrade)
	cfg.Agent.SandboxModelBudget = envFloatOrDefault("AGENT_SANDBOX_MODEL_BUDGET_USD", cfg.Agent.SandboxModelBudget)
	cfg.Agent.SandboxEnvAllow = envSliceOrDefault("AGENT_SANDBOX_ENV_ALLOW", cfg.Agent.SandboxEnvAllow)
	cfg.Agent.SandboxRead = envOrDefault("AGENT_SANDBOX_READ", cfg.Agent.SandboxRead)
	cfg.Agent.SandboxReadAllow = envSliceOrDefault("AGENT_SANDBOX_READ_ALLOW", cfg.Agent.SandboxReadAllow)
	cfg.Agent.SandboxWriteAllow = envSliceOrDefault("AGENT_SANDBOX_WRITE_ALLOW", cfg.Agent.SandboxWriteAllow)
	cfg.Agent.SandboxHide = envSliceOrDefault("AGENT_SANDBOX_HIDE", cfg.Agent.SandboxHide)
	cfg.Agent.SandboxEgressAllow = envSliceOrDefault("AGENT_SANDBOX_EGRESS_ALLOW", cfg.Agent.SandboxEgressAllow)
	cfg.Agent.SandboxServices = envOrDefault("AGENT_SANDBOX_SERVICES", cfg.Agent.SandboxServices)
	cfg.Agent.SandboxInject = envOrDefault("AGENT_SANDBOX_INJECT", cfg.Agent.SandboxInject)
	cfg.Agent.SandboxEgressEnforce = strings.ToLower(strings.TrimSpace(envOrDefault("AGENT_SANDBOX_EGRESS_ENFORCE", cfg.Agent.SandboxEgressEnforce)))
	cfg.Agent.SandboxEgressInspect = strings.ToLower(strings.TrimSpace(envOrDefault("AGENT_SANDBOX_EGRESS_INSPECT", cfg.Agent.SandboxEgressInspect)))
	cfg.Agent.SandboxInspectExcept = envSliceOrDefault("AGENT_SANDBOX_EGRESS_INSPECT_EXCEPT", cfg.Agent.SandboxInspectExcept)
	cfg.Agent.SandboxEgressMode = envOrDefault("AGENT_SANDBOX_EGRESS_MODE", cfg.Agent.SandboxEgressMode)
	if ports := os.Getenv("AGENT_SANDBOX_EGRESS_PORTS"); ports != "" {
		for _, p := range strings.Split(ports, ",") {
			if port, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && port > 0 && port < 65536 {
				cfg.Agent.SandboxEgressPorts = append(cfg.Agent.SandboxEgressPorts, port)
			}
		}
	}
	cfg.Agent.SandboxModelProxy = envBoolOrDefault("AGENT_SANDBOX_MODEL_PROXY", cfg.Agent.SandboxModelProxy)
	cfg.Agent.SandboxCodexLogin = envOrDefault("AGENT_SANDBOX_CODEX_LOGIN", cfg.Agent.SandboxCodexLogin)
	// opencode requires an explicit model; ship a two-tier default pair
	// (pro for real work, flash for the fast tier). pi needs no forced pair:
	// it selects a default model from its own provider catalog.
	if cfg.Agent.CLI == "opencode" {
		cfg.Agent.Provider = "deepseek"
		cfg.Agent.Model = "deepseek-v4-pro"
		cfg.Agent.FastProvider = "deepseek"
		cfg.Agent.FastModel = "deepseek-v4-flash"
	}

	// Model tiers: AGENT_MODEL is the model doing real work at the agent CLI;
	// AGENT_FAST_MODEL is the optional cheap tier feeding the fast-LLM slot
	// (planning, intent routing, curation). Both accept combined
	// "provider/model" form; the *_PROVIDER vars remain for explicit control.
	//
	// Legacy mode: AGENT_REASONING_MODEL/AGENT_REASONING_PROVIDER (deprecated)
	// used to name the work tier, with AGENT_MODEL as the fast tier. When
	// either is set, that old meaning is preserved exactly.
	if os.Getenv("AGENT_REASONING_MODEL") != "" || os.Getenv("AGENT_REASONING_PROVIDER") != "" {
		warnDeprecatedOnce("AGENT_REASONING_MODEL/AGENT_REASONING_PROVIDER", "AGENT_MODEL (work) + AGENT_FAST_MODEL (fast tier)")
		cfg.Agent.Provider = envOrDefault("AGENT_REASONING_PROVIDER", cfg.Agent.Provider)
		cfg.Agent.Model = envOrDefault("AGENT_REASONING_MODEL", cfg.Agent.Model)
		if os.Getenv("AGENT_REASONING_PROVIDER") == "" {
			if p, m, ok := splitProviderModel(os.Getenv("AGENT_REASONING_MODEL")); ok {
				cfg.Agent.Provider, cfg.Agent.Model = p, m
			}
		}
		cfg.Agent.FastProvider = envOrDefault("AGENT_PROVIDER", cfg.Agent.FastProvider)
		cfg.Agent.FastModel = envOrDefault("AGENT_MODEL", cfg.Agent.FastModel)
		if os.Getenv("AGENT_PROVIDER") == "" {
			if p, m, ok := splitProviderModel(os.Getenv("AGENT_MODEL")); ok {
				cfg.Agent.FastProvider, cfg.Agent.FastModel = p, m
			}
		}
	} else {
		cfg.Agent.Provider = envOrDefault("AGENT_PROVIDER", cfg.Agent.Provider)
		cfg.Agent.Model = envOrDefault("AGENT_MODEL", cfg.Agent.Model)
		if os.Getenv("AGENT_PROVIDER") == "" {
			if p, m, ok := splitProviderModel(os.Getenv("AGENT_MODEL")); ok {
				cfg.Agent.Provider, cfg.Agent.Model = p, m
			}
		}
		cfg.Agent.FastProvider = envOrDefault("AGENT_FAST_PROVIDER", cfg.Agent.FastProvider)
		cfg.Agent.FastModel = envOrDefault("AGENT_FAST_MODEL", cfg.Agent.FastModel)
		if os.Getenv("AGENT_FAST_PROVIDER") == "" {
			if p, m, ok := splitProviderModel(os.Getenv("AGENT_FAST_MODEL")); ok {
				cfg.Agent.FastProvider, cfg.Agent.FastModel = p, m
			}
		}
		// No explicit fast tier: follow the work model so the planner/analyzer
		// use whatever the user picked rather than a provider default.
		if cfg.Agent.FastModel == "" && cfg.Agent.Model != "" {
			cfg.Agent.FastProvider = cfg.Agent.Provider
			cfg.Agent.FastModel = cfg.Agent.Model
		}
	}
	cfg.Agent.MaxTurns = envIntOrDefault("AGENT_MAX_TURNS", cfg.Agent.MaxTurns)
	cfg.Agent.SkillsDir = envOrDefault("AGENT_SKILLS_DIR", cfg.Agent.SkillsDir)
	cfg.Agent.PlannerEnabled = envBoolOrDefault("AGENT_PLANNER_ENABLED", cfg.Agent.PlannerEnabled)
	cfg.Agent.ReviewerEnabled = envBoolOrDefault("AGENT_REVIEWER_ENABLED", cfg.Agent.ReviewerEnabled)
	cfg.Agent.MaxQueueSize = envIntOrDefault("AGENT_MAX_QUEUE_SIZE", cfg.Agent.MaxQueueSize)
	cfg.Agent.MaxConcurrent = envIntOrDefault("AGENT_MAX_CONCURRENT", cfg.Agent.MaxConcurrent)
	cfg.Agent.TasksEnabled = envBoolOrDefault("AGENT_TASKS_ENABLED", cfg.Agent.TasksEnabled)
	cfg.Agent.TaskRetention = envDurationOrDefault("AGENT_TASK_RETENTION", cfg.Agent.TaskRetention)
	cfg.Agent.JobReportRetry = envDurationOrDefault("AGENT_JOB_REPORT_RETRY", cfg.Agent.JobReportRetry)
	cfg.Agent.JobMaxOutputBytes = envIntOrDefault("AGENT_JOB_MAX_OUTPUT_BYTES", cfg.Agent.JobMaxOutputBytes)
	cfg.Agent.ExecutionBackend = envOrDefault("AGENT_EXECUTION_BACKEND", cfg.Agent.ExecutionBackend)
	cfg.Agent.JobDispatcherURL = envOrDefault("AGENT_JOB_DISPATCHER_URL", cfg.Agent.JobDispatcherURL)
	cfg.Agent.JobRunnerBin = envOrDefault("AGENT_JOB_RUNNER_BIN", cfg.Agent.JobRunnerBin)
	cfg.Agent.JobHeartbeat = envDurationOrDefault("AGENT_JOB_HEARTBEAT", cfg.Agent.JobHeartbeat)
	cfg.Agent.JobStopGrace = envDurationOrDefault("AGENT_JOB_STOP_GRACE", cfg.Agent.JobStopGrace)
	cfg.Agent.TaskIdleTTL = envDurationOrDefault("AGENT_TASK_IDLE_TTL", cfg.Agent.TaskIdleTTL)
	cfg.Agent.Proactive = envOnOff("AGENT_PROACTIVE", cfg.Agent.Proactive)
	cfg.Agent.Proposals = envOnOff("AGENT_PROPOSALS", cfg.Agent.Proposals)
	cfg.Agent.ProactiveMaxRuns = envIntOrDefault("AGENT_PROACTIVE_MAX_SESSIONS", cfg.Agent.ProactiveMaxRuns)
	cfg.Agent.ProactiveBudgetUSD = envFloatOrDefault("AGENT_PROACTIVE_BUDGET_USD", cfg.Agent.ProactiveBudgetUSD)
	cfg.Agent.Retrospective = envOnOff("AGENT_RETROSPECTIVE", cfg.Agent.Retrospective)
	cfg.Agent.ProactiveChat = strings.TrimSpace(envOrDefault("AGENT_PROACTIVE_CHAT", cfg.Agent.ProactiveChat))
	cfg.Agent.ProactiveInterval = max(envDurationOrDefault("AGENT_PROACTIVE_INTERVAL", cfg.Agent.ProactiveInterval), 5*time.Minute)
	cfg.Agent.ProactiveMaxPosts = envIntOrDefault("AGENT_PROACTIVE_MAX_POSTS", cfg.Agent.ProactiveMaxPosts)
	cfg.Agent.ProactiveMaxChecks = envIntOrDefault("AGENT_PROACTIVE_MAX_TRIAGES", cfg.Agent.ProactiveMaxChecks)
	cfg.Agent.TaskMaxTurns = envIntOrDefault("AGENT_TASK_MAX_TURNS", cfg.Agent.TaskMaxTurns)
	cfg.Agent.TaskMaxSeconds = envSecondsOrDefault("AGENT_TASK_MAX_SECONDS", cfg.Agent.TaskMaxSeconds)
	cfg.Agent.TaskMaxCostUSD = envFloatOrDefault("AGENT_TASK_MAX_COST_USD", cfg.Agent.TaskMaxCostUSD)
	cfg.Agent.TaskResumeBackend = envBoolOrDefault("AGENT_TASK_RESUME_BACKEND", cfg.Agent.TaskResumeBackend)
	cfg.Agent.ThreadRetention = envDurationOrDefault("AGENT_THREAD_RETENTION", cfg.Agent.ThreadRetention)
	cfg.Agent.ChatRetention = envDurationOrDefault("AGENT_CHAT_RETENTION", cfg.Agent.ChatRetention)
	cfg.Agent.MemoryDays = envIntOrDefault("AGENT_MEMORY_DAYS", cfg.Agent.MemoryDays)
	cfg.Agent.MemoryPullOnStart = envBoolOrDefault("AGENT_MEMORY_PULL_ON_START", cfg.Agent.MemoryPullOnStart)
	cfg.Agent.MemoryCharCap = envIntOrDefault("AGENT_MEMORY_CHAR_CAP", cfg.Agent.MemoryCharCap)
	cfg.Agent.MemoryCurationEnabled = envBoolOrDefault("AGENT_MEMORY_CURATION_ENABLED", cfg.Agent.MemoryCurationEnabled)
	cfg.Agent.MemoryCurationTimeoutSeconds = envIntOrDefault("AGENT_MEMORY_CURATION_TIMEOUT_SECONDS", cfg.Agent.MemoryCurationTimeoutSeconds)

	cfg.Telegram.BotToken = envOrDefault("TELEGRAM_BOT_TOKEN", "")
	cfg.Telegram.ChatID = envInt64OrDefault("TELEGRAM_CHAT_ID", 0)

	cfg.Stream.ServerURL = envOrDefault("STREAM_SERVER_URL", "")
	cfg.Stream.BotToken = envOrDefault("STREAM_BOT_TOKEN", "")
	cfg.Stream.ChannelIDs = envSliceOrDefault("STREAM_CHANNEL_IDS", envSliceOrDefault("STREAM_CONVERSATION_IDS", nil))
	if v := os.Getenv("STREAM_POLL_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Stream.PollInterval = d
		}
	}
	cfg.Stream.DiscoveryInterval = envDurationOrDefault("STREAM_CHANNEL_DISCOVERY_INTERVAL", 30*time.Second)
	cfg.Stream.StateDir = envOrDefault("STREAM_STATE_DIR", cfg.TmpRoot)
	cfg.Stream.MaxCatchUpBacklog = envIntOrDefault("STREAM_MAX_CATCHUP_BACKLOG", 100)
	cfg.Stream.AdminUsers = envSliceOrDefault("STREAM_ADMIN_USERS", nil)

	cfg.WeChat.Token = envOrDefault("WECHAT_TOKEN", "")
	cfg.WeChat.AllowedUsers = envSliceOrDefault("WECHAT_ALLOWED_USERS", nil)
	cfg.WeChat.BaseURL = envOrDefault("WECHAT_BASE_URL", "https://ilinkai.weixin.qq.com")
	cfg.WeChat.CDNBaseURL = envOrDefault("WECHAT_CDN_BASE_URL", "https://novac2c.cdn.weixin.qq.com/c2c")
	cfg.WeChat.StateDir = envOrDefault("WECHAT_STATE_DIR", cfg.TmpRoot)

	cfg.FastLLM.Provider = envAlias("FAST_LLM_PROVIDER", "ANALYZER_PROVIDER")
	cfg.FastLLM.Model = envAlias("FAST_LLM_MODEL", "ANALYZER_MODEL")
	if cfg.FastLLM.Provider == "" {
		if p, m, ok := splitProviderModel(cfg.FastLLM.Model); ok {
			cfg.FastLLM.Provider, cfg.FastLLM.Model = p, m
		}
	}
	cfg.FastLLM.APIKey = envAlias("FAST_LLM_API_KEY", "ANALYZER_API_KEY", "PLANNER_API_KEY")
	cfg.FastLLM.BaseURL = envAlias("FAST_LLM_BASE_URL", "ANALYZER_BASE_URL", "PLANNER_BASE_URL")
	cfg.FastLLM.TimeoutSeconds = envIntOrDefault("FAST_LLM_TIMEOUT_SECONDS", envIntOrDefault("ANALYZER_TIMEOUT_SECONDS", 30))

	cfg.Scheduler.Enabled = envBoolOrDefault("SCHEDULER_ENABLED", cfg.Scheduler.Enabled)
	cfg.Scheduler.DatabaseURL = envOrDefault("SCHEDULER_DATABASE_URL", cfg.Scheduler.DatabaseURL)
	cfg.Scheduler.AgentID = envOrDefault("SCHEDULER_AGENT_ID", cfg.Scheduler.AgentID)
	cfg.Scheduler.LeaseDuration = envIntOrDefault("SCHEDULER_LEASE_DURATION", cfg.Scheduler.LeaseDuration)
	cfg.Scheduler.PollCap = envIntOrDefault("SCHEDULER_POLL_CAP", cfg.Scheduler.PollCap)
	cfg.Scheduler.HeartbeatInterval = envIntOrDefault("SCHEDULER_HEARTBEAT_INTERVAL", cfg.Scheduler.HeartbeatInterval)
	cfg.Scheduler.MaxAttempts = envIntOrDefault("SCHEDULER_MAX_ATTEMPTS", cfg.Scheduler.MaxAttempts)
	cfg.Scheduler.TypePrefix = envOrDefault("SCHEDULER_TYPE_PREFIX", cfg.Scheduler.TypePrefix)

	cfg.JobRetentionSeconds = envIntOrDefault("JOB_RETENTION_SECONDS", cfg.JobRetentionSeconds)
	cfg.StartupCleanupStaleJobs = envBoolOrDefault("CLEANUP_STALE_JOBS", cfg.StartupCleanupStaleJobs)
	cfg.LogRetentionDays = envIntOrDefault("LOG_RETENTION_DAYS", cfg.LogRetentionDays)

	cfg.Tracing.Enabled = envBoolOrDefault("TRACING_ENABLED", cfg.Tracing.Enabled)
	cfg.Tracing.ServiceName = envOrDefault("OTEL_SERVICE_NAME", cfg.Tracing.ServiceName)
	cfg.Tracing.Protocol = envOrDefault("OTEL_EXPORTER_OTLP_PROTOCOL", cfg.Tracing.Protocol)
	cfg.WelcomeEnabled = envBoolOrDefault("WELCOME_ENABLED", cfg.WelcomeEnabled)

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	return cfg, nil
}

// Validate checks if the configuration is valid
func (c *Config) Validate() error {
	if c.RepoCacheRoot == "" {
		return fmt.Errorf("repo_cache_root is required")
	}
	if c.LogsRoot == "" {
		return fmt.Errorf("logs_root is required")
	}
	if c.TmpRoot == "" {
		return fmt.Errorf("tmp_root is required")
	}
	if c.MaxRuntimeSeconds <= 0 {
		return fmt.Errorf("max_runtime_seconds must be positive")
	}
	if c.MaxConcurrentJobs <= 0 {
		return fmt.Errorf("max_concurrent_jobs must be positive")
	}
	if c.Agent.MaxConcurrent <= 0 {
		return fmt.Errorf("agent max_concurrent must be positive")
	}
	if c.API.Bind == "" {
		return fmt.Errorf("api.bind is required")
	}
	if c.API.ExposedWithoutKey() {
		return fmt.Errorf("BIND=%s accepts connections from other machines but API_KEY is not set: anyone who reaches it could start agents and change repos. Set API_KEY (clients send it as X-API-Key), bind to 127.0.0.1, or set API_ALLOW_NO_KEY=true if something in front of it authenticates", c.API.Bind)
	}
	return nil
}

// ReloadFromEnv re-resolves the full configuration from the environment and
// env files, updating c in place. /config set writes os.Setenv + .env.local first
// and then calls this, so every consumer sharing this pointer — handlers,
// commander, bots, executor wiring — sees the change without a restart, with
// all parsing (provider/model splits, legacy modes, aliases) applied by the
// same code path as startup. Directory changes take effect for path lookups
// but components constructed at startup (loggers, workspace manager, bots)
// keep their original roots until restart.
func (c *Config) ReloadFromEnv() error {
	fresh, err := LoadFromEnv()
	if err != nil {
		return err
	}
	c.copyFrom(fresh)
	return nil
}

// copyFrom copies every configuration section from n into c in place.
func (c *Config) copyFrom(n *Config) {
	c.ProjectDir = n.ProjectDir
	c.RepoCacheRoot = n.RepoCacheRoot
	c.StateRoot = n.StateRoot
	c.LogsRoot = n.LogsRoot
	c.TmpRoot = n.TmpRoot
	c.OutputsRoot = n.OutputsRoot
	c.UploadsRoot = n.UploadsRoot
	c.ChatsRoot = n.ChatsRoot
	c.RescueRoot = n.RescueRoot
	c.RescueRetention = n.RescueRetention
	c.MemoryDir = n.MemoryDir
	c.SecretsFile = n.SecretsFile
	c.RunnerSecretsFile = n.RunnerSecretsFile
	c.EnvFile = n.EnvFile
	c.ReposFile = n.ReposFile
	c.MaxRuntimeSeconds = n.MaxRuntimeSeconds
	c.MaxConcurrentJobs = n.MaxConcurrentJobs
	c.GitPushRetries = n.GitPushRetries
	c.GitPushRetryDelaySeconds = n.GitPushRetryDelaySeconds
	c.Validation = n.Validation
	c.API = n.API
	c.Agent = n.Agent
	c.Telegram = n.Telegram
	c.Stream = n.Stream
	c.WeChat = n.WeChat
	c.FastLLM = n.FastLLM
	c.Scheduler = n.Scheduler
	c.JobRetentionSeconds = n.JobRetentionSeconds
	c.StartupCleanupStaleJobs = n.StartupCleanupStaleJobs
	c.LogRetentionDays = n.LogRetentionDays
	c.Tracing = n.Tracing
	c.WelcomeEnabled = n.WelcomeEnabled
}

// TracingConfig enables OpenTelemetry span export. The OTLP endpoint and
// headers come from the standard OTEL_EXPORTER_OTLP_* env vars, which the
// exporter reads itself.
type TracingConfig struct {
	Enabled     bool   // TRACING_ENABLED
	ServiceName string // OTEL_SERVICE_NAME (default agent-runner)
	Protocol    string // OTEL_EXPORTER_OTLP_PROTOCOL: http/protobuf (default) or grpc
}

// splitProviderModel splits a combined "provider/model" string on the first
// slash. ok is false when s contains no slash (a bare model name). Models
// whose names themselves contain slashes work by prefixing the provider:
// "openrouter/deepseek/deepseek-chat" → ("openrouter", "deepseek/deepseek-chat").
func splitProviderModel(s string) (provider, model string, ok bool) {
	i := strings.Index(s, "/")
	if i <= 0 || i == len(s)-1 {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

// FastLLMSettings resolves the shared fast-LLM slot used by the planner,
// the conversation analyzer, and the memory curator. Precedence: an explicit
// FAST_LLM_PROVIDER/FAST_LLM_MODEL pair wins; otherwise the agent's fast
// tier (AGENT_PROVIDER/AGENT_MODEL) is used, so all three consumers follow
// the model the user already picked. When the key is empty, llm.NewClient
// auto-detects from the provider's own env key and finally falls back to
// the executor CLI.
func (c *Config) FastLLMSettings() (provider, model, apiKey, baseURL string) {
	provider, model = c.FastLLM.Provider, c.FastLLM.Model
	if provider == "" && model == "" {
		provider, model = c.Agent.FastProvider, c.Agent.FastModel
	}
	return provider, model, c.FastLLM.APIKey, c.FastLLM.BaseURL
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envAlias reads key, falling back to legacy alias names in order. Reading a
// value through an alias emits a one-time deprecation warning naming the
// canonical key.
func envAlias(key string, aliases ...string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	for _, alias := range aliases {
		if v := os.Getenv(alias); v != "" {
			warnDeprecatedOnce(alias, key)
			return v
		}
	}
	return ""
}

var deprecationWarned = map[string]bool{}

func warnDeprecatedOnce(oldKey, newKey string) {
	if deprecationWarned[oldKey] {
		return
	}
	deprecationWarned[oldKey] = true
	slog.Warn("deprecated env var in use", "var", oldKey, "use_instead", newKey)
}

func envIntOrDefault(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func envInt64OrDefault(key string, fallback int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

// envDurationOrDefault parses a Go duration ("24h", "90m"); invalid or
// non-positive values fall back.
func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

// envSecondsOrDefault reads a whole number of seconds ("14400") or a Go
// duration ("4h"); "0" is allowed and means no limit.
func envSecondsOrDefault(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return d
	}
	return fallback
}

func envFloatOrDefault(key string, fallback float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return fallback
}

// envOnOff reads an on|off switch (true/false, 1/0, yes/no too).
func envOnOff(key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "on", "true", "1", "yes":
		return true
	case "off", "false", "0", "no":
		return false
	}
	return fallback
}

func envBoolOrDefault(key string, fallback bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func envSliceOrDefault(key string, fallback []string) []string {
	if v := os.Getenv(key); v != "" {
		parts := strings.Split(v, ",")
		result := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				result = append(result, p)
			}
		}
		return result
	}
	return fallback
}

// RemovedSettings are settings agent-runner no longer reads: repos and their
// credentials come from /repo and /env secret (REPOS_DESIGN.md). Startup names
// any still set.
var RemovedSettings = []string{"GIT_HOST", "GIT_ORG", "GIT_TOKEN", "GIT_SSH_KEY", "AGENT_SHARED_REPOS", "ALLOWED_PROJECTS"}
