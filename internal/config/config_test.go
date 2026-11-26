package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()

	data := defaultDataDir()
	if cfg.RepoCacheRoot != filepath.Join(data, "repo-cache") {
		t.Errorf("expected RepoCacheRoot under data dir, got %s", cfg.RepoCacheRoot)
	}
	if cfg.LogsRoot != filepath.Join(data, "logs") {
		t.Errorf("expected LogsRoot under data dir, got %s", cfg.LogsRoot)
	}
	if cfg.TmpRoot != filepath.Join(data, "tmp") {
		t.Errorf("expected TmpRoot under data dir, got %s", cfg.TmpRoot)
	}
	// Default data dir is the working directory: one runner directory is one
	// agent, and its state lives with it.
	if data != "." {
		t.Errorf("expected default data dir \".\", got %s", data)
	}
	if cfg.MaxRuntimeSeconds != 300 {
		t.Errorf("expected MaxRuntimeSeconds 300, got %d", cfg.MaxRuntimeSeconds)
	}
	if cfg.MaxConcurrentJobs != 5 {
		t.Errorf("expected MaxConcurrentJobs 5, got %d", cfg.MaxConcurrentJobs)
	}
	if cfg.API.Bind != "127.0.0.1:23400" {
		t.Errorf("expected Bind 127.0.0.1:23400, got %s", cfg.API.Bind)
	}
	if cfg.Agent.Author != "claude-agent" {
		t.Errorf("expected Agent.Author claude-agent, got %s", cfg.Agent.Author)
	}
	if cfg.Agent.CommitPrefix != "[agent]" {
		t.Errorf("expected Agent.CommitPrefix [agent], got %s", cfg.Agent.CommitPrefix)
	}
	if cfg.Agent.MaxTurns != 50 {
		t.Errorf("expected Agent.MaxTurns 50, got %d", cfg.Agent.MaxTurns)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("default config should pass validation, got: %v", err)
	}
}

func TestLoadFromEnv_ExplicitDataDirWins(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.RepoCacheRoot != filepath.Join(dir, "repo-cache") {
		t.Errorf("explicit DATA_DIR should root state dirs, got %s", cfg.RepoCacheRoot)
	}
}

func TestLoadFromEnv_StateDefaultsToCWD(t *testing.T) {
	defer chtempdir(t)()
	t.Setenv("DATA_DIR", "")
	// Existing state in CWD is used as is.
	if err := os.MkdirAll("repo-cache/somerepo", 0755); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.RepoCacheRoot != filepath.Join(".", "repo-cache") {
		t.Errorf("state should default to the working directory, got %s", cfg.RepoCacheRoot)
	}
}

func TestLoadFromEnv_CleanDirDefaultsToCWD(t *testing.T) {
	defer chtempdir(t)()
	t.Setenv("DATA_DIR", "")
	t.Setenv("INSTANCE", "")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(cfg.RepoCacheRoot, filepath.Join(".", "repo-cache")) {
		t.Errorf("clean CWD should root state in the agent directory, got %s", cfg.RepoCacheRoot)
	}
	home, herr := os.UserHomeDir()
	if herr == nil && home != "" && strings.HasPrefix(cfg.RepoCacheRoot, home) {
		t.Errorf("state must not default to the home directory, got %s", cfg.RepoCacheRoot)
	}
}

// chtempdir switches the CWD to a temp dir for the duration of a test.
func chtempdir(t *testing.T) (restore func()) {
	t.Helper()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return func() { os.Chdir(orig) } //nolint:errcheck
}

func TestLoad_DefaultCLIIsPi(t *testing.T) {
	t.Setenv("AGENT_CLI", "")
	t.Setenv("AGENT_PROVIDER", "")
	t.Setenv("AGENT_MODEL", "")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Agent.CLI != "pi" {
		t.Errorf("default CLI = %q, want pi", cfg.Agent.CLI)
	}
	// pi selects its own default model; no forced provider/model pair.
	if cfg.Agent.Provider != "" || cfg.Agent.Model != "" {
		t.Errorf("pi default should not force provider/model, got %q/%q", cfg.Agent.Provider, cfg.Agent.Model)
	}
}

func TestLoad_OpenCodeModelDefaults(t *testing.T) {
	// opencode ships a two-tier default pair:
	// pro does the real work, flash is the fast tier.
	t.Setenv("AGENT_CLI", "opencode")
	t.Setenv("AGENT_MODEL", "")
	t.Setenv("AGENT_FAST_MODEL", "")
	cfg, _ := LoadFromEnv()
	if cfg.Agent.Model != "deepseek-v4-pro" {
		t.Errorf("expected work model deepseek-v4-pro, got %s", cfg.Agent.Model)
	}
	if cfg.Agent.FastModel != "deepseek-v4-flash" {
		t.Errorf("expected fast model deepseek-v4-flash, got %s", cfg.Agent.FastModel)
	}
}

// TestLoad_FastModelFallsBackToModel: with only AGENT_MODEL set, the fast
// tier follows the work model so the planner/analyzer use what the user
// picked rather than a provider default.
func TestLoad_FastModelFallsBackToModel(t *testing.T) {
	t.Setenv("AGENT_CLI", "codex")
	t.Setenv("AGENT_MODEL", "gpt-5.5")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Agent.Model != "gpt-5.5" {
		t.Errorf("expected work model gpt-5.5, got %q", cfg.Agent.Model)
	}
	if cfg.Agent.FastModel != "gpt-5.5" {
		t.Errorf("expected fast model to follow work model, got %q", cfg.Agent.FastModel)
	}
}

// TestLoad_LegacyReasoningModeMapping: when the deprecated
// AGENT_REASONING_MODEL is set, the old semantics are preserved exactly —
// REASONING names the work model and AGENT_MODEL names the fast tier.
func TestLoad_LegacyReasoningModeMapping(t *testing.T) {
	t.Setenv("AGENT_CLI", "codex")
	t.Setenv("AGENT_MODEL", "gpt-5.5")
	t.Setenv("AGENT_REASONING_MODEL", "gpt-6")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Agent.Model != "gpt-6" {
		t.Errorf("legacy mode: expected work model gpt-6, got %q", cfg.Agent.Model)
	}
	if cfg.Agent.FastModel != "gpt-5.5" {
		t.Errorf("legacy mode: expected fast model gpt-5.5, got %q", cfg.Agent.FastModel)
	}
}

// TestLoad_OpencodeFastModelDefaultSurvives: setting AGENT_MODEL changes the
// work model; opencode's own flash default for the fast tier stays in place
// (the fast tier only follows the work model when no fast default exists).
func TestLoad_OpencodeFastModelDefaultSurvives(t *testing.T) {
	t.Setenv("AGENT_CLI", "opencode")
	t.Setenv("AGENT_MODEL", "custom-work-model")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Agent.Model != "custom-work-model" {
		t.Errorf("expected work model custom-work-model, got %q", cfg.Agent.Model)
	}
	if cfg.Agent.FastModel != "deepseek-v4-flash" {
		t.Errorf("expected opencode's flash fast-tier default to survive, got %q", cfg.Agent.FastModel)
	}
}

// TestLoad_AgentFastModelExplicit: AGENT_FAST_MODEL sets the fast tier, with
// combined provider/model form.
func TestLoad_AgentFastModelExplicit(t *testing.T) {
	t.Setenv("AGENT_CLI", "opencode")
	t.Setenv("AGENT_MODEL", "anthropic/claude-opus-4-7")
	t.Setenv("AGENT_FAST_MODEL", "anthropic/claude-haiku-4-5-20251001")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Agent.Provider != "anthropic" || cfg.Agent.Model != "claude-opus-4-7" {
		t.Errorf("expected anthropic/claude-opus-4-7 work pair, got %s / %s", cfg.Agent.Provider, cfg.Agent.Model)
	}
	if cfg.Agent.FastProvider != "anthropic" || cfg.Agent.FastModel != "claude-haiku-4-5-20251001" {
		t.Errorf("expected anthropic haiku fast pair, got %s / %s", cfg.Agent.FastProvider, cfg.Agent.FastModel)
	}
}

func TestLoad_StreamMaxCatchUpBacklogDefault(t *testing.T) {
	t.Setenv("STREAM_MAX_CATCHUP_BACKLOG", "")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Stream.MaxCatchUpBacklog != 100 {
		t.Errorf("expected default Stream.MaxCatchUpBacklog 100, got %d", cfg.Stream.MaxCatchUpBacklog)
	}
}

func TestLoad_StreamMaxCatchUpBacklogOverride(t *testing.T) {
	t.Setenv("STREAM_MAX_CATCHUP_BACKLOG", "50")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Stream.MaxCatchUpBacklog != 50 {
		t.Errorf("expected Stream.MaxCatchUpBacklog 50, got %d", cfg.Stream.MaxCatchUpBacklog)
	}
}

func TestValidate_EmptyRepoCacheRoot(t *testing.T) {
	cfg := DefaultConfig()
	cfg.RepoCacheRoot = ""
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for empty RepoCacheRoot")
	}
}

func TestValidate_EmptyLogsRoot(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LogsRoot = ""
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for empty LogsRoot")
	}
}

func TestValidate_EmptyTmpRoot(t *testing.T) {
	cfg := DefaultConfig()
	cfg.TmpRoot = ""
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for empty TmpRoot")
	}
}

func TestValidate_ZeroMaxRuntime(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxRuntimeSeconds = 0
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for zero MaxRuntimeSeconds")
	}
}

func TestValidate_NegativeMaxRuntime(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxRuntimeSeconds = -1
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for negative MaxRuntimeSeconds")
	}
}

func TestValidate_ZeroAgentMaxConcurrent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Agent.MaxConcurrent = 0
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for zero Agent.MaxConcurrent")
	}
}

func TestValidate_ZeroMaxConcurrentJobs(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrentJobs = 0
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for zero MaxConcurrentJobs")
	}
}

func TestValidate_EmptyBind(t *testing.T) {
	cfg := DefaultConfig()
	cfg.API.Bind = ""
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for empty API.Bind")
	}
}

func TestLoadFromEnv_Defaults(t *testing.T) {
	// Clear all env vars that LoadFromEnv reads
	for _, key := range []string{
		"REPO_CACHE_ROOT", "LOGS_ROOT", "TMP_ROOT", "ALLOWED_PROJECTS",
		"JOB_MAX_RUNTIME", "JOB_MAX_CONCURRENT",
		"GIT_PUSH_RETRIES", "GIT_PUSH_RETRY_DELAY_SECONDS",
		"VALIDATION_BLOCK_BINARY_FILES", "VALIDATION_BLOCKED_PATHS",
		"BIND", "API_KEY",
		"AGENT_PROMPT_FILE", "AGENT_PATHS",
		"AGENT_AUTHOR", "AGENT_COMMIT_PREFIX",
		"AGENT_MAX_ITERATIONS", "AGENT_TIMEOUT", "AGENT_ITERATION_TIMEOUT",
		"AGENT_MODEL", "AGENT_MAX_TURNS",
		"TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID",
		"JOB_RETENTION_SECONDS", "CLEANUP_STALE_JOBS",
		"AGENT_MAX_CONCURRENT",
	} {
		t.Setenv(key, "")
	}
	// Unset them fully so envOrDefault returns defaults
	for _, key := range []string{
		"REPO_CACHE_ROOT", "LOGS_ROOT", "TMP_ROOT", "ALLOWED_PROJECTS",
		"JOB_MAX_RUNTIME", "JOB_MAX_CONCURRENT",
		"GIT_PUSH_RETRIES", "GIT_PUSH_RETRY_DELAY_SECONDS",
		"VALIDATION_BLOCK_BINARY_FILES", "VALIDATION_BLOCKED_PATHS",
		"BIND", "API_KEY",
		"AGENT_PROMPT_FILE", "AGENT_PATHS",
		"AGENT_AUTHOR", "AGENT_COMMIT_PREFIX",
		"AGENT_MAX_ITERATIONS", "AGENT_TIMEOUT", "AGENT_ITERATION_TIMEOUT",
		"AGENT_MODEL", "AGENT_MAX_TURNS",
		"TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID",
		"JOB_RETENTION_SECONDS", "CLEANUP_STALE_JOBS",
		"AGENT_MAX_CONCURRENT",
	} {
		t.Setenv(key, "")
	}

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.MaxRuntimeSeconds != 300 {
		t.Errorf("expected default MaxRuntimeSeconds 300, got %d", cfg.MaxRuntimeSeconds)
	}
	if cfg.MaxConcurrentJobs != 5 {
		t.Errorf("expected default MaxConcurrentJobs 5, got %d", cfg.MaxConcurrentJobs)
	}
	// Agent sessions stay serial unless AGENT_MAX_CONCURRENT is set.
	if cfg.Agent.MaxConcurrent != 1 {
		t.Errorf("expected default Agent.MaxConcurrent 1, got %d", cfg.Agent.MaxConcurrent)
	}
	// BIND unset is auto: a free port on loopback, 23400 when free.
	if !strings.HasPrefix(cfg.API.Bind, "127.0.0.1:") {
		t.Errorf("expected default Bind on loopback, got %s", cfg.API.Bind)
	}
}

// TestLoadFromEnv_DataDirFromEnvFile_RelocatesStateDirs guards against a bug
// where DATA_DIR set inside .env (rather than exported as a real OS env var)
// was read too late to affect RepoCacheRoot/LogsRoot/TmpRoot/MemoryDir — those
// silently stayed relative to CWD while only .env.local honored DATA_DIR.
func TestLoadFromEnv_DataDirFromEnvFile_RelocatesStateDirs(t *testing.T) {
	for _, key := range []string{
		"DATA_DIR", "REPO_CACHE_ROOT", "LOGS_ROOT", "TMP_ROOT",
		"OUTPUTS_ROOT", "UPLOADS_ROOT", "MEMORY_DIR", "INSTANCE",
	} {
		t.Setenv(key, "")
	}

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("DATA_DIR="+dataDir+"\n"), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	t.Chdir(dir)

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.RepoCacheRoot != filepath.Join(dataDir, "repo-cache") {
		t.Errorf("expected RepoCacheRoot under %s, got %s", dataDir, cfg.RepoCacheRoot)
	}
	if cfg.LogsRoot != filepath.Join(dataDir, "logs") {
		t.Errorf("expected LogsRoot under %s, got %s", dataDir, cfg.LogsRoot)
	}
	if cfg.TmpRoot != filepath.Join(dataDir, "tmp") {
		t.Errorf("expected TmpRoot under %s, got %s", dataDir, cfg.TmpRoot)
	}
	if cfg.MemoryDir != filepath.Join(dataDir, "memory") {
		t.Errorf("expected MemoryDir under %s, got %s", dataDir, cfg.MemoryDir)
	}
}

func TestLoadFromEnv_OverridesFromEnv(t *testing.T) {
	t.Setenv("REPO_CACHE_ROOT", "/tmp/repos")
	t.Setenv("LOGS_ROOT", "/tmp/logs")
	t.Setenv("TMP_ROOT", "/tmp/workspaces")
	t.Setenv("JOB_MAX_RUNTIME", "600")
	t.Setenv("JOB_MAX_CONCURRENT", "10")
	t.Setenv("BIND", "0.0.0.0:9090")
	t.Setenv("API_KEY", "secret123")
	t.Setenv("AGENT_PATHS", "src/,docs/")
	t.Setenv("AGENT_AUTHOR", "my-bot")
	t.Setenv("AGENT_COMMIT_PREFIX", "[auto]")
	t.Setenv("AGENT_MODEL", "qwen3-coder:30b")
	t.Setenv("AGENT_MAX_TURNS", "100")
	t.Setenv("AGENT_MAX_CONCURRENT", "4")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.RepoCacheRoot != "/tmp/repos" {
		t.Errorf("expected /tmp/repos, got %s", cfg.RepoCacheRoot)
	}
	if cfg.MaxRuntimeSeconds != 600 {
		t.Errorf("expected 600, got %d", cfg.MaxRuntimeSeconds)
	}
	if cfg.MaxConcurrentJobs != 10 {
		t.Errorf("expected 10, got %d", cfg.MaxConcurrentJobs)
	}
	if cfg.Agent.MaxConcurrent != 4 {
		t.Errorf("expected Agent.MaxConcurrent 4, got %d", cfg.Agent.MaxConcurrent)
	}
	if cfg.API.Bind != "0.0.0.0:9090" {
		t.Errorf("expected 0.0.0.0:9090, got %s", cfg.API.Bind)
	}
	if cfg.API.APIKey != "secret123" {
		t.Errorf("expected secret123, got %s", cfg.API.APIKey)
	}
	if len(cfg.Agent.Paths) != 2 {
		t.Errorf("expected 2 agent paths, got %d", len(cfg.Agent.Paths))
	}
	if cfg.Agent.Author != "my-bot" {
		t.Errorf("expected my-bot, got %s", cfg.Agent.Author)
	}
	if cfg.Agent.CommitPrefix != "[auto]" {
		t.Errorf("expected [auto], got %s", cfg.Agent.CommitPrefix)
	}
	if cfg.Agent.Model != "qwen3-coder:30b" {
		t.Errorf("expected qwen3-coder:30b, got %s", cfg.Agent.Model)
	}
	if cfg.Agent.MaxTurns != 100 {
		t.Errorf("expected 100, got %d", cfg.Agent.MaxTurns)
	}
}

func TestLoadFromEnv_InvalidConfig(t *testing.T) {
	t.Setenv("REPO_CACHE_ROOT", "")
	t.Setenv("JOB_MAX_RUNTIME", "0")

	_, err := LoadFromEnv()
	if err == nil {
		t.Error("expected validation error for zero max_runtime_seconds")
	}
}

func TestLoadFromEnv_BoolParsing(t *testing.T) {
	t.Setenv("VALIDATION_BLOCK_BINARY_FILES", "true")
	t.Setenv("CLEANUP_STALE_JOBS", "false")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !cfg.Validation.BlockBinaryFiles {
		t.Error("expected BlockBinaryFiles to be true")
	}
	if cfg.StartupCleanupStaleJobs {
		t.Error("expected StartupCleanupStaleJobs to be false")
	}
}

func TestLoad_CombinedProviderModel(t *testing.T) {
	t.Setenv("AGENT_CLI", "opencode")
	t.Setenv("AGENT_MODEL", "myprovider/model-name")
	t.Setenv("AGENT_PROVIDER", "")
	// Multi-slash form on the fast tier: first segment is the provider,
	// the rest stays as the model.
	t.Setenv("AGENT_FAST_MODEL", "openrouter/deepseek/deepseek-r1")
	t.Setenv("AGENT_FAST_PROVIDER", "")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Agent.Provider != "myprovider" || cfg.Agent.Model != "model-name" {
		t.Errorf("expected myprovider/model-name split, got %s / %s", cfg.Agent.Provider, cfg.Agent.Model)
	}
	if cfg.Agent.FastProvider != "openrouter" || cfg.Agent.FastModel != "deepseek/deepseek-r1" {
		t.Errorf("expected openrouter / deepseek/deepseek-r1, got %s / %s", cfg.Agent.FastProvider, cfg.Agent.FastModel)
	}
}

func TestLoad_ExplicitProviderDisablesSplit(t *testing.T) {
	t.Setenv("AGENT_CLI", "opencode")
	t.Setenv("AGENT_PROVIDER", "openrouter")
	t.Setenv("AGENT_MODEL", "deepseek/deepseek-chat")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Agent.Provider != "openrouter" || cfg.Agent.Model != "deepseek/deepseek-chat" {
		t.Errorf("explicit provider must suppress splitting, got %s / %s", cfg.Agent.Provider, cfg.Agent.Model)
	}
}

func TestFastLLM_DefaultsToAgentFastTier(t *testing.T) {
	t.Setenv("AGENT_CLI", "opencode")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	provider, model, _, _ := cfg.FastLLMSettings()
	if provider != "deepseek" || model != "deepseek-v4-flash" {
		t.Errorf("expected agent fast tier deepseek/deepseek-v4-flash, got %s / %s", provider, model)
	}
}

func TestFastLLM_AnalyzerOverridesAndLegacyPlannerKey(t *testing.T) {
	t.Setenv("AGENT_CLI", "opencode")
	t.Setenv("ANALYZER_MODEL", "anthropic/claude-haiku-4-5-20251001")
	t.Setenv("PLANNER_API_KEY", "legacy-key")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	provider, model, apiKey, _ := cfg.FastLLMSettings()
	if provider != "anthropic" || model != "claude-haiku-4-5-20251001" {
		t.Errorf("expected analyzer pair (combined form) to win, got %s / %s", provider, model)
	}
	if apiKey != "legacy-key" {
		t.Errorf("expected PLANNER_API_KEY fallback, got %q", apiKey)
	}
}

func TestLoadFromEnv_MemoryCurationDefaults(t *testing.T) {
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Agent.MemoryCurationEnabled {
		t.Error("expected curation disabled by default")
	}
	if cfg.Agent.MemoryCurationTimeoutSeconds != 60 {
		t.Errorf("expected default curation timeout 60, got %d", cfg.Agent.MemoryCurationTimeoutSeconds)
	}
}

func TestLoadFromEnv_MemoryCurationOverrides(t *testing.T) {
	t.Setenv("AGENT_MEMORY_CURATION_ENABLED", "true")
	t.Setenv("AGENT_MEMORY_CURATION_TIMEOUT_SECONDS", "120")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.Agent.MemoryCurationEnabled {
		t.Error("expected curation enabled")
	}
	if cfg.Agent.MemoryCurationTimeoutSeconds != 120 {
		t.Errorf("expected curation timeout 120, got %d", cfg.Agent.MemoryCurationTimeoutSeconds)
	}
}

func TestLoadFromEnv_TelegramConfig(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "123456:ABC-DEF")
	t.Setenv("TELEGRAM_CHAT_ID", "-1001234567890")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Telegram.BotToken != "123456:ABC-DEF" {
		t.Errorf("expected bot token 123456:ABC-DEF, got %s", cfg.Telegram.BotToken)
	}
	if cfg.Telegram.ChatID != -1001234567890 {
		t.Errorf("expected chat ID -1001234567890, got %d", cfg.Telegram.ChatID)
	}
}

func TestLoadFromEnv_TelegramConfigDefaults(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	t.Setenv("TELEGRAM_CHAT_ID", "")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Telegram.BotToken != "" {
		t.Errorf("expected empty bot token, got %s", cfg.Telegram.BotToken)
	}
	if cfg.Telegram.ChatID != 0 {
		t.Errorf("expected chat ID 0, got %d", cfg.Telegram.ChatID)
	}
}

func TestLoadFromEnv_SliceParsing(t *testing.T) {
	t.Setenv("AGENT_PATHS", "a, b , c")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(cfg.Agent.Paths) != 3 {
		t.Fatalf("expected 3 paths, got %d", len(cfg.Agent.Paths))
	}
	if cfg.Agent.Paths[0] != "a" || cfg.Agent.Paths[1] != "b" || cfg.Agent.Paths[2] != "c" {
		t.Errorf("unexpected paths: %v", cfg.Agent.Paths)
	}
}

func TestLoad_TasksEnabledByDefault(t *testing.T) {
	t.Setenv("AGENT_TASKS_ENABLED", "")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Agent.TasksEnabled {
		t.Error("multi-turn tasks should be on by default")
	}
	t.Setenv("AGENT_TASKS_ENABLED", "false")
	cfg, err = LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.TasksEnabled {
		t.Error("AGENT_TASKS_ENABLED=false should turn tasks off")
	}
}

// An API reachable from other machines needs API_KEY (or an explicit opt-out).
func TestAPIConfig_ExposedWithoutKey(t *testing.T) {
	for bind, exposed := range map[string]bool{
		"127.0.0.1:8080": false, "localhost:8080": false, "[::1]:8080": false,
		"0.0.0.0:8080": true, ":8080": true, "192.168.3.110:8080": true, "[::]:8080": true,
	} {
		if got := (APIConfig{Bind: bind}).ExposedWithoutKey(); got != exposed {
			t.Errorf("%s: exposed = %v, want %v", bind, got, exposed)
		}
	}
	if (APIConfig{Bind: "0.0.0.0:8080", APIKey: "k"}).ExposedWithoutKey() || (APIConfig{Bind: "0.0.0.0:8080", AllowNoKey: true}).ExposedWithoutKey() {
		t.Error("a key or the opt-out should allow a public bind")
	}
	cfg := DefaultConfig()
	cfg.API.Bind = "0.0.0.0:8080"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "API_KEY") {
		t.Errorf("Validate: %v", err)
	}
}

// The audit record is kept by default, in DATA_DIR; "off" keeps none.
func TestLoadFromEnv_AuditDirDefault(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	t.Setenv("AGENT_SANDBOX_AUDIT_DIR", "")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "audit"); cfg.Agent.SandboxAuditDir != want {
		t.Errorf("default %q, want %q", cfg.Agent.SandboxAuditDir, want)
	}
	t.Setenv("AGENT_SANDBOX_AUDIT_DIR", "off")
	if cfg, _ = LoadFromEnv(); cfg.Agent.SandboxAuditDir != "" {
		t.Errorf("off: %q", cfg.Agent.SandboxAuditDir)
	}
	t.Setenv("AGENT_SANDBOX_AUDIT_DIR", "/var/audit/x")
	if cfg, _ = LoadFromEnv(); cfg.Agent.SandboxAuditDir != "/var/audit/x" {
		t.Errorf("set: %q", cfg.Agent.SandboxAuditDir)
	}
}
