package chatcmd

import (
	"context"
	"strings"

	"github.com/agent-runner/agent-runner/internal/botcommon"
	"github.com/agent-runner/agent-runner/internal/oauthconn"
)

// /connect and /disconnect: the agent's connections to services by OAuth
// (CONNECT_DESIGN.md, internal/oauthconn). The agent's owner sets a provider
// up and signs in from chat; the agent gets the token as an /env secret.

const connectUsage = "usage: " + cmdConnect + " [<provider> [scopes] | setup <provider> [client id] | history <provider>]"

const connectHelp = `Connections: the agent signs in to a service once, and gets its token as an /env secret that agent-runner keeps fresh.

/connect                         every provider: connected, ready, or what it needs
/connect setup <provider>        how to register the agent's app with the provider (once)
/connect setup <provider> <id>   save the app's client id, and check it
/connect <provider> [scopes]     sign in (GitHub, Microsoft: a code to enter; Google: a link, then paste back the address it ends on)
/connect history <provider>      who connected, refreshed and disconnected it, and when
/disconnect <provider>           revoke where the provider can, and remove the token

A client secret (Google) goes in as /config secret OAUTH_<PROVIDER>_CLIENT_SECRET <secret>, and only on agent-stream, which hides it before anything is stored or sent. Telegram and WeChat would keep it in the chat and its notifications, so it is refused there; use the deployment's secrets (AGENT_SECRETS_CMD) instead.`

func (c *Commander) connections() *oauthconn.Manager {
	c.oauthOnce.Do(func() { c.oauth = oauthconn.ForConfig(c.cfg) })
	return c.oauth
}

func grantor(o botcommon.Origin) oauthconn.Grantor {
	chat := o.Chat
	if chat == "" {
		chat = "api"
	}
	return oauthconn.Grantor{Chat: chat, UserID: o.UserID, UserName: o.UserName, Thread: o.Thread}
}

// secretSafe reports whether a secret typed on o's chat was hidden before
// it was stored or pushed anywhere: agent-stream's sealed commands, or the
// REST API (the owner's own client, with the API key).
func secretSafe(o botcommon.Origin) bool {
	return o.Chat == "" || (o.Chat == "stream" && o.Sealed)
}

// refuseOAuthSecret refuses /config secret OAUTH_* on a chat that keeps
// what is typed (CONNECT_DESIGN.md, "Where a client secret may be typed").
// It never echoes the value.
func refuseOAuthSecret(o botcommon.Origin, arg string) string {
	f := strings.Fields(arg)
	if len(f) < 3 || !strings.EqualFold(f[0], "secret") || !strings.HasPrefix(strings.ToUpper(f[1]), "OAUTH_") ||
		strings.HasSuffix(strings.ToUpper(f[1]), "_CLIENT_ID") || secretSafe(o) {
		return ""
	}
	return "error: an OAuth client secret is not taken on " + chatName(o) + ": the chat keeps the message, and its notifications may already show it. Nothing was saved. " +
		"Treat that secret as exposed: create a new one in the provider's console and delete this message. " +
		"Then send it on agent-stream (/config secret " + strings.ToUpper(f[1]) + " <secret>), or put it in the deployment's secrets (AGENT_SECRETS_CMD)."
}

func chatName(o botcommon.Origin) string {
	switch o.Chat {
	case "telegram":
		return "Telegram"
	case "wechat":
		return "WeChat"
	case "stream":
		return "agent-stream without sealing (update agent-stream)"
	}
	return o.Chat
}

func (c *Commander) handleConnect(o botcommon.Origin, arg string, send func(string)) string {
	m := c.connections()
	if m == nil {
		return "error: agent-runner has no state directory (STATE_ROOT) to keep connections in"
	}
	if arg == "" {
		return m.Status()
	}
	if strings.EqualFold(arg, "help") {
		return connectHelp
	}
	f := strings.Fields(arg)
	sub := strings.ToLower(f[0])
	ctx := context.Background()
	switch sub {
	case "setup":
		if len(f) < 2 {
			return "error: " + connectUsage
		}
		p, ok := m.Provider(f[1])
		if !ok {
			return unknownProvider(f[1])
		}
		if len(f) > 3 {
			// A secret after the id: this message is not hidden on any chat
			// (agent-stream seals /config secret, not /connect).
			return "error: only the client id goes in /connect setup. If a client secret was in that message, treat it as exposed: create a new one, delete the message, and send it as /config secret " + p.SecretName() + " <secret> on agent-stream. Nothing was saved."
		}
		id := ""
		if len(f) == 3 {
			id = f[2]
		}
		return m.Setup(ctx, p, id, grantor(o))
	case "history":
		if len(f) < 2 {
			return "error: usage: " + cmdConnect + " history <provider>"
		}
		p, ok := m.Provider(f[1])
		if !ok {
			return unknownProvider(f[1])
		}
		return m.History(p)
	}
	p, ok := m.Provider(sub)
	if !ok {
		return unknownProvider(f[0])
	}
	rest := strings.TrimSpace(arg[len(f[0]):])
	if oauthconn.LooksLikeRedirect(rest) {
		return m.Complete(ctx, p, rest, grantor(o))
	}
	var viaStream oauthconn.StateSource
	if o.ConnectRequest != nil {
		viaStream = oauthconn.StateSource(o.ConnectRequest)
	}
	return m.Connect(ctx, p, strings.Fields(rest), grantor(o), send, viaStream)
}

func (c *Commander) handleDisconnect(o botcommon.Origin, arg string) string {
	m := c.connections()
	if m == nil {
		return "error: agent-runner has no state directory (STATE_ROOT) to keep connections in"
	}
	f := strings.Fields(arg)
	if len(f) != 1 {
		return "error: usage: " + cmdDisconnect + " <provider>"
	}
	p, ok := m.Provider(f[0])
	if !ok {
		return unknownProvider(f[0])
	}
	return m.Disconnect(context.Background(), p, grantor(o))
}

func unknownProvider(name string) string {
	var names []string
	for _, p := range oauthconn.Providers() {
		names = append(names, p.Name)
	}
	return "error: no provider " + strings.ToLower(name) + " (there are: " + strings.Join(names, ", ") + "). For a service with API keys, /env secret is simpler."
}
