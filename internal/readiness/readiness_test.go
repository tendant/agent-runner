package readiness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-runner/agent-runner/internal/config"
)

func names(ms []Missing) string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Name)
	}
	return strings.Join(out, ",")
}

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	os.Chdir(dir)
	os.WriteFile(".env", []byte("GITEA_TOKEN=\nAGENT_COMMIT_PREFIX=\nFILLED_TOKEN=x\n"), 0o600)
	os.WriteFile("repos.json", []byte(`[{"name":"app","url":"https://git.example.com/o/app.git","secret":"APP_TOKEN"},{"name":"docs","url":"https://git.example.com/o/docs.git"}]`), 0o600)
	os.WriteFile("secrets.json", []byte(`{}`), 0o600)
	for _, k := range []string{"GITEA_TOKEN", "INJECTED_KEY", "STREAM_BOT_TOKEN", "STREAM_SERVER_URL", "TELEGRAM_BOT_TOKEN", "INSTANCE"} {
		t.Setenv(k, "")
	}
	t.Setenv("FILLED_TOKEN", "x")
	t.Setenv("STREAM_BOT_TOKEN", "bot")

	cfg := config.DefaultConfig()
	cfg.ReposFile = filepath.Join(dir, "repos.json")
	cfg.SecretsFile = filepath.Join(dir, "secrets.json")
	cfg.RunnerSecretsFile = filepath.Join(dir, "runner-secrets.json")
	cfg.Agent.SandboxMode = "strict"
	cfg.Agent.SandboxInject = "git.example.com:Authorization=token ${GITEA_TOKEN};api.example.com:X-Key=$INJECTED_KEY"

	got := names(Check(cfg))
	if got != "GITEA_TOKEN,INJECTED_KEY,APP_TOKEN,STREAM_SERVER_URL" {
		t.Fatalf("missing = %s", got)
	}

	// Filled in: /config secret's file, the agent's secret, the chat URL.
	os.WriteFile(cfg.RunnerSecretsFile, []byte(`{"GITEA_TOKEN":{"value":"t"},"INJECTED_KEY":{"value":"k"}}`), 0o600)
	os.WriteFile(cfg.SecretsFile, []byte(`{"APP_TOKEN":{"value":"a"}}`), 0o600)
	t.Setenv("STREAM_SERVER_URL", "https://chat.example.com")
	if got := Check(cfg); len(got) != 0 {
		t.Fatalf("still missing: %v", got)
	}

	// Inject rules with the sandbox off add nothing: say so.
	cfg.Agent.SandboxMode = "off"
	if got := names(Check(cfg)); got != "AGENT_SANDBOX" {
		t.Fatalf("sandbox off: %s", got)
	}
}
