package config

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"

	"github.com/agent-runner/agent-runner/internal/agentsecrets"
)

// SecretsCmdVar names a shell command whose standard output, in dotenv form
// (NAME=value lines), supplies agent-runner's own settings and secrets. It
// runs when the configuration is loaded, in the working directory, and its
// output is kept in memory only: nothing is written to disk. Any secrets
// manager with a CLI works, e.g.
//
//	AGENT_SECRETS_CMD=sops decrypt --input-type dotenv --output-type dotenv .env.sops
//	AGENT_SECRETS_CMD=op inject -i secrets.env.tpl
//
// It is read from the OS environment or .env / .env.<instance> only, never
// from .env.local, and /config set refuses it: a chat command must not be
// able to choose a command agent-runner runs.
const SecretsCmdVar = "AGENT_SECRETS_CMD"

// secretsCmdTimeout bounds one run of the command (a secrets manager that
// waits for a prompt must not hang start-up).
var secretsCmdTimeout = 30 * time.Second

// maxSecretsCmdOutput caps what is read from the command.
const maxSecretsCmdOutput = 1 << 20

// agentCLIKeys are names the command may supply that the agent CLI itself
// reads on the host (its model login), so they are not kept from it.
var agentCLIKeys = []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "OPENAI_BASE_URL"}

var (
	secretsMu   sync.Mutex
	lastSecrets map[string]string // the last good output, reused when a reload's run fails
)

// SecretsCmdNames lists the names the secrets command supplied at its last
// successful run, sorted.
func SecretsCmdNames() []string {
	secretsMu.Lock()
	defer secretsMu.Unlock()
	return slices.Sorted(maps.Keys(lastSecrets))
}

// loadSecretsCmd runs the command named in the OS environment or in files
// (the merged .env layers) and returns its values. With no command it
// returns nil. A failure at start-up is an error; on a reload, where values
// from an earlier run exist, it is logged and the earlier values are used.
func loadSecretsCmd(files map[string]string) (map[string]string, error) {
	cmdline := os.Getenv(SecretsCmdVar)
	if cmdline == "" {
		cmdline = files[SecretsCmdVar]
	}
	if strings.TrimSpace(cmdline) == "" {
		return nil, nil
	}
	vals, err := runSecretsCmd(cmdline)
	secretsMu.Lock()
	defer secretsMu.Unlock()
	if err != nil {
		if lastSecrets != nil {
			slog.Warn("config: "+SecretsCmdVar+" failed; keeping the values from its last run", "error", err)
			return maps.Clone(lastSecrets), nil
		}
		return nil, err
	}
	delete(vals, SecretsCmdVar) // the command cannot name a command
	lastSecrets = vals
	// What the command supplies is agent-runner's own: kept from host-run
	// agents and redacted from what is recorded, like its bot tokens. The
	// keys the agent CLI logs in with stay, as they do from .env.
	var runner []string
	for k := range vals {
		if !slices.Contains(ModelProviderKeys, k) && !slices.Contains(agentCLIKeys, k) {
			runner = append(runner, k)
		}
	}
	agentsecrets.SetExtraRunnerCredentials(runner)
	slog.Info("config: loaded settings from "+SecretsCmdVar, "names", len(vals))
	return maps.Clone(vals), nil
}

// runSecretsCmd runs cmdline with sh and parses its output as dotenv.
func runSecretsCmd(cmdline string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), secretsCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", cmdline)
	cmd.Stdin = nil
	var stdout limitedBuffer
	stdout.max = maxSecretsCmdOutput
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 500 {
			msg = msg[len(msg)-500:]
		}
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("%s timed out after %s", SecretsCmdVar, secretsCmdTimeout)
		}
		return nil, fmt.Errorf("%s failed: %v: %s", SecretsCmdVar, err, msg)
	}
	if stdout.over {
		return nil, fmt.Errorf("%s printed more than %d bytes", SecretsCmdVar, maxSecretsCmdOutput)
	}
	vals, err := godotenv.UnmarshalBytes(stdout.Bytes())
	if err != nil {
		// godotenv's error may quote the offending line: never repeat it.
		return nil, fmt.Errorf("%s: output is not dotenv (NAME=value lines)", SecretsCmdVar)
	}
	return vals, nil
}

// limitedBuffer keeps at most max bytes and notes when more were written.
type limitedBuffer struct {
	bytes.Buffer
	max  int
	over bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); len(p) > room {
		b.over = true
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}
