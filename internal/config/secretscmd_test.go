package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-runner/agent-runner/internal/agentsecrets"
)

func resetSecretsCmd(t *testing.T) {
	t.Helper()
	secretsMu.Lock()
	lastSecrets = nil
	secretsMu.Unlock()
	agentsecrets.SetExtraRunnerCredentials(nil)
	t.Cleanup(func() {
		secretsMu.Lock()
		lastSecrets = nil
		secretsMu.Unlock()
		agentsecrets.SetExtraRunnerCredentials(nil)
	})
}

func TestSecretsCmdLoadsDotenv(t *testing.T) {
	resetSecretsCmd(t)
	t.Setenv(SecretsCmdVar, "")
	files := map[string]string{SecretsCmdVar: `printf 'GITEA_TOKEN=abc123456789\nDEEPSEEK_API_KEY=sk-x\nAGENT_SECRETS_CMD=evil\n'`}
	vals, err := loadSecretsCmd(files)
	if err != nil {
		t.Fatal(err)
	}
	if vals["GITEA_TOKEN"] != "abc123456789" || vals["DEEPSEEK_API_KEY"] != "sk-x" {
		t.Fatalf("vals = %v", vals)
	}
	if _, ok := vals[SecretsCmdVar]; ok {
		t.Fatal("the command named a command")
	}
	if !agentsecrets.IsRunnerCredential("GITEA_TOKEN") {
		t.Error("GITEA_TOKEN not kept from host-run agents")
	}
	if agentsecrets.IsRunnerCredential("DEEPSEEK_API_KEY") {
		t.Error("the CLI's model key was kept from it")
	}
	if got := SecretsCmdNames(); strings.Join(got, ",") != "DEEPSEEK_API_KEY,GITEA_TOKEN" {
		t.Errorf("names = %v", got)
	}
}

func TestSecretsCmdNone(t *testing.T) {
	resetSecretsCmd(t)
	t.Setenv(SecretsCmdVar, "")
	vals, err := loadSecretsCmd(map[string]string{})
	if err != nil || vals != nil {
		t.Fatalf("= %v, %v", vals, err)
	}
}

func TestSecretsCmdFailure(t *testing.T) {
	resetSecretsCmd(t)
	t.Setenv(SecretsCmdVar, "echo no key here >&2; exit 3")
	if _, err := loadSecretsCmd(nil); err == nil || !strings.Contains(err.Error(), "no key here") {
		t.Fatalf("err = %v", err)
	}
	// After a good run, a failing reload keeps the earlier values.
	t.Setenv(SecretsCmdVar, "echo A_TOKEN=one-two-three")
	if _, err := loadSecretsCmd(nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv(SecretsCmdVar, "exit 1")
	vals, err := loadSecretsCmd(nil)
	if err != nil || vals["A_TOKEN"] != "one-two-three" {
		t.Fatalf("reload = %v, %v", vals, err)
	}
}

func TestSecretsCmdBadOutputNotEchoed(t *testing.T) {
	resetSecretsCmd(t)
	t.Setenv(SecretsCmdVar, `echo 'not dotenv "s3cr3t-value'`)
	_, err := loadSecretsCmd(nil)
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("err = %v", err)
	}
}

func TestSecretsCmdTimeout(t *testing.T) {
	resetSecretsCmd(t)
	old := secretsCmdTimeout
	secretsCmdTimeout = 200 * time.Millisecond
	t.Cleanup(func() { secretsCmdTimeout = old })
	t.Setenv(SecretsCmdVar, "sleep 5")
	if _, err := loadSecretsCmd(nil); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
}

// End to end through LoadFromEnv: the command's output sits above .env and
// below .env.local, and .env.local cannot name the command.
func TestLoadFromEnvSecretsCmdLayering(t *testing.T) {
	resetSecretsCmd(t)
	dir := t.TempDir()
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	os.Chdir(dir)
	os.WriteFile(".env", []byte("AGENT_SECRETS_CMD=printf 'AGENT_AUTHOR=from-cmd\\nAGENT_COMMIT_PREFIX=from-cmd\\n'\nAGENT_AUTHOR=from-env\nAGENT_COMMIT_PREFIX=from-env\n"), 0o600)
	os.WriteFile(".env.local", []byte("AGENT_COMMIT_PREFIX=from-local\nAGENT_SECRETS_CMD=touch pwned\n"), 0o600)
	for _, k := range []string{SecretsCmdVar, "AGENT_AUTHOR", "AGENT_COMMIT_PREFIX", "DATA_DIR", "INSTANCE"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.Author != "from-cmd" || cfg.Agent.CommitPrefix != "from-local" {
		t.Errorf("author=%q prefix=%q", cfg.Agent.Author, cfg.Agent.CommitPrefix)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Error(".env.local ran a command")
	}
	if err := CheckSetting(SecretsCmdVar); err == nil {
		t.Error("/config set accepts AGENT_SECRETS_CMD")
	}
}
