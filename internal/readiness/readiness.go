// Package readiness lists what a new agent still lacks: settings and
// secrets its own configuration refers to but that have no value. It only
// reads; /bootstrap reports the list, with the command that fills each one.
package readiness

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/joho/godotenv"

	"github.com/agent-runner/agent-runner/internal/agentsecrets"
	"github.com/agent-runner/agent-runner/internal/config"
	"github.com/agent-runner/agent-runner/internal/repos"
	"github.com/agent-runner/agent-runner/internal/sandbox"
)

// Missing is one value the configuration needs and lacks.
type Missing struct {
	Name string `json:"name"`
	Why  string `json:"why"` // what refers to it
	Fix  string `json:"fix"` // how to give it
}

func (m Missing) String() string { return fmt.Sprintf("%s: %s. %s", m.Name, m.Why, m.Fix) }

const fixRunner = "Add it to .env (or the output of AGENT_SECRETS_CMD), or /config secret NAME <value>"

// Check reads the configuration in effect (cfg and the environment) and
// the files in the working directory, and lists what is missing.
func Check(cfg *config.Config) []Missing {
	var out []Missing
	seen := map[string]bool{}
	add := func(m Missing) {
		if !seen[m.Name] {
			seen[m.Name] = true
			out = append(out, m)
		}
	}

	// Credentials the sandbox's gateway adds: agent-runner's own secrets.
	if inj := strings.TrimSpace(cfg.Agent.SandboxInject); inj != "" {
		if strings.EqualFold(cfg.Agent.SandboxMode, "off") {
			add(Missing{Name: "AGENT_SANDBOX", Why: "AGENT_SANDBOX_INJECT is set but the sandbox is off, so no credential is added",
				Fix: "Set AGENT_SANDBOX=strict (or permissive)"})
		}
		rules, err := sandbox.ParseInjects(inj)
		if err != nil {
			add(Missing{Name: "AGENT_SANDBOX_INJECT", Why: err.Error(), Fix: "Fix the rule (host:Header=value; ...)"})
		}
		for _, r := range rules {
			for _, n := range r.Secrets() {
				if !runnerSecretSet(cfg, n) {
					add(Missing{Name: n, Why: "AGENT_SANDBOX_INJECT adds it to requests for " + r.Host,
						Fix: strings.Replace(fixRunner, "NAME", n, 1)})
				}
			}
		}
	}

	// Repos' logins: the agent's own secrets.
	if cfg.ReposFile != "" {
		if list, err := repos.New(cfg.ReposFile).List(); err == nil {
			have := map[string]bool{}
			if _, secrets, err := agentsecrets.Load(cfg.SecretsFile, ""); err == nil {
				for _, s := range secrets {
					if s.Value != "" {
						have[s.Name] = true
					}
				}
			}
			for _, rp := range list {
				if rp.Secret != "" && !have[rp.Secret] {
					add(Missing{Name: rp.Secret, Why: "repo " + rp.Name + " logs in with it",
						Fix: "/env secret " + rp.Secret + " <value> [description]"})
				}
			}
		}
	}

	// Chat connections set up halfway.
	pairs := [][2]string{
		{"STREAM_BOT_TOKEN", "STREAM_SERVER_URL"},
		{"STREAM_SERVER_URL", "STREAM_BOT_TOKEN"},
		{"TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID"},
	}
	for _, p := range pairs {
		if os.Getenv(p[0]) != "" && os.Getenv(p[1]) == "" {
			add(Missing{Name: p[1], Why: p[0] + " is set, so the chat connection needs it too", Fix: "Add it to .env"})
		}
	}

	// Credentials written down but left blank, to be filled in.
	for _, n := range blankCredentials(cfg) {
		add(Missing{Name: n, Why: "it is listed with no value", Fix: strings.Replace(fixRunner, "NAME", n, 1)})
	}
	return out
}

// runnerSecretSet reports whether one of agent-runner's own secrets has a
// value: in /config secret's file, else in its environment (as the gateway
// looks it up).
func runnerSecretSet(cfg *config.Config, name string) bool {
	if cfg.RunnerSecretsFile != "" {
		if list, err := agentsecrets.New(cfg.RunnerSecretsFile).List(); err == nil {
			for _, s := range list {
				if s.Name == name && s.Value != "" {
					return true
				}
			}
		}
	}
	return os.Getenv(name) != ""
}

// blankCredentials are credential-shaped names (…_TOKEN, …_KEY, …_SECRET,
// …_PASSWORD) assigned an empty value in .env, .env.<instance> or the
// secrets command's output, and still empty in the environment.
func blankCredentials(cfg *config.Config) []string {
	files := []string{".env"}
	if inst := os.Getenv("INSTANCE"); inst != "" {
		files = append(files, ".env."+inst)
	}
	var names []string
	for _, f := range files {
		m, err := godotenv.Read(f)
		if err != nil {
			continue
		}
		for k, v := range m {
			if v == "" {
				names = append(names, k)
			}
		}
	}
	names = append(names, config.SecretsCmdNames()...)
	var out []string
	for _, n := range names {
		if credentialShaped(n) && os.Getenv(n) == "" && !runnerSecretSet(cfg, n) && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

func credentialShaped(name string) bool {
	for _, suf := range []string{"_TOKEN", "_KEY", "_SECRET", "_PASSWORD"} {
		if strings.HasSuffix(name, suf) {
			return true
		}
	}
	return false
}
