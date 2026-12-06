package oauthconn

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/agent-runner/agent-runner/internal/config"
)

// RefreshMargin is how soon before it expires a token is refreshed, at the
// start of a session.
const RefreshMargin = 30 * time.Minute

// ForConfig returns a Manager on cfg's files: STATE_ROOT/oauth-connections.json,
// agent-runner's secrets and the agent's secrets.json. nil when there is no
// state directory to keep connections in.
func ForConfig(cfg *config.Config) *Manager {
	if cfg == nil || cfg.StateRoot == "" || cfg.SecretsFile == "" {
		return nil
	}
	name := cfg.Agent.Name
	if name == "" && cfg.DataDir != "" {
		name = filepath.Base(cfg.DataDir)
	}
	callback := ""
	if u := strings.TrimRight(cfg.Stream.ServerURL, "/"); strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://localhost") || strings.HasPrefix(u, "http://127.0.0.1") {
		callback = u + "/v2/oauth/callback" // providers take https, or plain http on loopback only
	}
	return New(Config{
		StreamCallbackURL: callback,
		ConnectionsFile:   filepath.Join(cfg.StateRoot, "oauth-connections.json"),
		RunnerSecretsFile: cfg.RunnerSecretsFile,
		AgentSecretsFile:  cfg.SecretsFile,
		AgentName:         name,
	})
}
