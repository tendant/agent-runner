package chatcmd

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-runner/agent-runner/internal/agentsecrets"
	"github.com/agent-runner/agent-runner/internal/botcommon"
)

func newConnectCommander(t *testing.T) (*Commander, string) {
	t.Helper()
	c, cfg := newEnvCommander(t)
	cfg.StateRoot = filepath.Join(t.TempDir(), "state")
	cfg.RunnerSecretsFile = filepath.Join(cfg.StateRoot, "runner-secrets.json")
	cfg.Agent.Name = "agent-test"
	return c, cfg.RunnerSecretsFile
}

func runnerSecret(t *testing.T, path, name string) string {
	t.Helper()
	list, _ := agentsecrets.New(path).List()
	for _, s := range list {
		if s.Name == name {
			return s.Value
		}
	}
	return ""
}

// A client secret is taken only where the chat hid it before storing or
// pushing it: agent-stream's sealed commands, or the REST API.
func TestOAuthClientSecretOnlyWhereHidden(t *testing.T) {
	const cmd = "/config secret OAUTH_GOOGLE_CLIENT_SECRET GOCSPX-abc123"
	for _, o := range []botcommon.Origin{
		{Chat: "telegram", UserID: "1"},
		{Chat: "wechat", UserID: "w"},
		{Chat: "stream", UserID: "u"}, // not sealed: an agent-stream that does not seal
	} {
		c, secrets := newConnectCommander(t)
		reply, _, _ := c.HandleFrom(o, cmd, nil)
		if !strings.Contains(reply, "not taken on") || strings.Contains(reply, "GOCSPX-abc123") {
			t.Errorf("%s: %q", o.Chat, reply)
		}
		if v := runnerSecret(t, secrets, "OAUTH_GOOGLE_CLIENT_SECRET"); v != "" {
			t.Errorf("%s: saved", o.Chat)
		}
	}
	for _, o := range []botcommon.Origin{{Chat: "stream", UserID: "u", Sealed: true}, {}} {
		c, secrets := newConnectCommander(t)
		reply, _, _ := c.HandleFrom(o, cmd, nil)
		if !strings.Contains(reply, "OAUTH_GOOGLE_CLIENT_SECRET") || strings.Contains(reply, "GOCSPX-abc123") {
			t.Errorf("%q sealed=%v: %q", o.Chat, o.Sealed, reply)
		}
		if v := runnerSecret(t, secrets, "OAUTH_GOOGLE_CLIENT_SECRET"); v != "GOCSPX-abc123" {
			t.Errorf("%q sealed=%v: not saved", o.Chat, o.Sealed)
		}
	}
	// Other runner secrets on Telegram are as before.
	c, secrets := newConnectCommander(t)
	c.HandleFrom(botcommon.Origin{Chat: "telegram"}, "/config secret GITHUB_API_TOKEN ghp_abc123def", nil)
	if runnerSecret(t, secrets, "GITHUB_API_TOKEN") == "" {
		t.Error("a non-OAuth runner secret was refused on Telegram")
	}
}

func TestConnectCommands(t *testing.T) {
	c, secrets := newConnectCommander(t)
	tg := botcommon.Origin{Chat: "telegram", UserID: "42", UserName: "owner"}

	reply, _, _ := c.HandleFrom(tg, "/connect", nil)
	for _, want := range []string{"GitHub: not set up: /connect setup github", "Google: not set up", "Microsoft: not set up"} {
		if !strings.Contains(reply, want) {
			t.Errorf("status lacks %q: %s", want, reply)
		}
	}
	if reply, _, _ := c.HandleFrom(tg, "/connect setup google", nil); !strings.Contains(reply, "Set up Google for agent-test") || !strings.Contains(reply, "https://localhost/oauth/callback") {
		t.Errorf("setup steps: %q", reply)
	}
	if reply, _, _ := c.HandleFrom(tg, "/connect setup google not-a-google-id", nil); !strings.Contains(reply, "ends in .apps.googleusercontent.com") {
		t.Errorf("shape: %q", reply)
	}
	// A secret after the id is refused and never echoed or saved.
	reply, _, _ = c.HandleFrom(tg, "/connect setup google 1-x.apps.googleusercontent.com GOCSPX-secret", nil)
	if !strings.Contains(reply, "treat it as exposed") || strings.Contains(reply, "GOCSPX-secret") {
		t.Errorf("secret in setup: %q", reply)
	}
	if runnerSecret(t, secrets, "OAUTH_GOOGLE_CLIENT_ID") != "" {
		t.Error("saved the id from a message holding a secret")
	}
	// The id alone is saved; the secret is asked for, on agent-stream.
	reply, _, _ = c.HandleFrom(tg, "/connect setup google 1-x.apps.googleusercontent.com", nil)
	if !strings.Contains(reply, "Saved the Google client id") || !strings.Contains(reply, "/config secret OAUTH_GOOGLE_CLIENT_SECRET") {
		t.Errorf("id: %q", reply)
	}
	if runnerSecret(t, secrets, "OAUTH_GOOGLE_CLIENT_ID") != "1-x.apps.googleusercontent.com" {
		t.Error("id not saved")
	}
	if reply, _, _ := c.HandleFrom(tg, "/connect google", nil); !strings.Contains(reply, "needs its client secret") {
		t.Errorf("connect without secret: %q", reply)
	}
	if reply, _, _ := c.HandleFrom(tg, "/connect dropbox", nil); !strings.Contains(reply, "no provider dropbox") {
		t.Errorf("unknown: %q", reply)
	}
	if reply, _, _ := c.HandleFrom(tg, "/disconnect github", nil); !strings.Contains(reply, "not connected") {
		t.Errorf("disconnect: %q", reply)
	}
	if reply, _, _ := c.HandleFrom(tg, "/connect history google", nil); !strings.Contains(reply, "set_up by owner on telegram") {
		t.Errorf("history: %q", reply)
	}
	if reply, _, _ := c.Handle("/help connect", nil); !strings.Contains(reply, "/connect setup <provider>") {
		t.Errorf("help: %q", reply)
	}
}
