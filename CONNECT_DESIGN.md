# Connecting services with OAuth (`/connect`)

Status: steps 1 and 2 built (`internal/oauthconn`, `internal/chatcmd/connect.go`, agent-stream's
`internal/api/oauthconnect.go`); steps 3 and 4 are design.
The agent-stream side is in agent-stream's `OAUTH_CONNECT_DESIGN.md`.

## Why

Today the agent reaches a third-party service with a credential it is given by `/env secret`
(or `secrets.json`). That stays the way for any service that issues API keys: one line, nothing
to refresh. It does not work for services that hand out only OAuth tokens, or whose keys are
awkward to make: Gmail and Google Calendar, Microsoft 365, Slack, Notion, Linear. For those,
`/connect` signs in once in the browser and leaves the agent an ordinary `/env secret`, kept fresh
by agent-runner.

Goals:
* The agent sees nothing new: a connection is a secret like any other (`$NOTION_TOKEN`).
* agent-runner opens no port. Everything it does is an outgoing request.
* No new service to run: no OAuth broker, no extra database.
* One credential per agent and service, revocable alone, as with keys today.

Not goals: signing in end users of an app the agent builds; a catalogue of hundreds of providers
(add one when it is needed).

## In chat

```
/connect                       providers: connected, ready to connect, or needing setup
/connect notion                sign in: a link, then the token is saved
/connect google gmail.readonly calendar.readonly    extra scopes for this connection
/connect setup google          set a provider up: steps, then its client id (and the secret, sealed)
/connect add https://mcp.example.com/mcp            a service's MCP server, set up by itself
/disconnect notion             revoke where the provider can, and remove the tokens
```

After `/connect notion` the reply is a sign-in link. Once it is approved, the thread gets
"Connected Notion as lei@… : the agent has `$NOTION_TOKEN` from the next session."

**Self-service for the agent's owner.** Everything, including setting a provider up, is done in
chat by the agent's owner (and the admins who may run its commands): no shell, no config file,
no redeploy. A provider that is not set up is never a dead end: `/connect google` on one says
how (`/connect setup google`), and one that can set itself up does so without asking.

## How the code gets back to agent-runner

An OAuth sign-in ends with the provider sending the browser to a redirect address with a
one-time `code`. agent-runner has no address the browser can reach, so the code comes back one
of three ways, picked per provider and chat:

| Way | When | What the person does |
|---|---|---|
| **agent-stream callback** | the chat is agent-stream and the provider signs in by link (Google) | approves, then taps **Connect** on agent-stream's page |
| **Device flow** | the provider supports it as a public client (GitHub, Microsoft), on any chat | opens the link, types a short code |
| **Paste back** | everything else, and on agent-stream when its server has no callback (older) | approves, copies the URL of the page that fails to load, pastes it into chat |

### agent-stream callback

1. `/connect notion` in a thread. agent-runner makes a PKCE verifier and asks agent-stream, with
   its bot token, for a connect request for this thread and the person who typed the command
   (`POST /v2/connect-requests`). agent-stream returns its id, which becomes the OAuth `state`.
2. agent-runner replies with the provider's authorize URL, `redirect_uri` set to
   `https://<agent-stream>/v2/oauth/callback`.
3. The person approves. The browser lands on agent-stream's callback, which shows
   "Connect Notion to <bot> in #<channel>?" and a **Connect** button.
4. The button posts back to agent-stream as the signed-in person. agent-stream checks they are the
   one who asked, and posts a **sealed** message from them in the thread:
   `/connect notion code=<code> state=<state>`. Only the bot reads it, once.
5. agent-runner matches `state` to its pending request, exchanges the code (with the verifier and
   the client secret), and saves the tokens.

agent-stream only ever holds a code that works once, within minutes, and only with the verifier
and client secret it never sees. It stores no tokens.

### Device flow

`/connect github` replies with the provider's verification URL and user code. agent-runner polls
the token endpoint (outgoing) until it is approved, denied or expired, then saves the tokens. No
redirect address is involved.

### Paste back

The redirect address registered for the paste-back way is `https://localhost/oauth/callback`:
a page that never loads, whose URL holds the code. The person pastes it:
`/connect notion https://localhost/oauth/callback?code=…&state=…`. On agent-stream this message
is sealed like `/env secret`; on Telegram and WeChat it stays in the chat. That is acceptable for a
code, unlike a client secret (see "Where a client secret may be typed"): it is single-use, expires
in minutes, and is useless without the PKCE verifier, which never leaves agent-runner.

## Providers

A provider is a small table entry. Common ones are built in; others go in
`DATA_DIR/oauth-providers.json` in the same shape:

```json
{
  "notion": {
    "authorize_url": "https://api.notion.com/v1/oauth/authorize",
    "token_url": "https://api.notion.com/v1/oauth/token",
    "device_url": "",
    "revoke_url": "",
    "scopes": [],
    "auth_style": "header",
    "extra_authorize_params": { "owner": "user" },
    "env": "NOTION_TOKEN"
  }
}
```

Built in (step 1): `github` (`$GITHUB_TOKEN`, device flow), `microsoft` (`$MICROSOFT_GRAPH_TOKEN`,
device flow) and `google` (`$GOOGLE_OAUTH_TOKEN`, sign-in link and paste back). Later: `notion`,
`slack`, `linear`. A connection never replaces an `/env secret` of the same name the agent already
has: `/connect` refuses and says to `/env unset` it first. Each needs an OAuth
app (client) registered with the provider for this agent, with the redirect addresses
(`https://<agent-stream>/v2/oauth/callback` and `https://localhost/oauth/callback`). Below is how
the owner gets one without leaving the chat.

**Each agent has its own.** An agent is one directory, and everything about its connections is
in it: its own OAuth app per provider (registered under the agent's name, e.g. "agent-law
Notion"), its own client id and secret, its own tokens. Nothing is shared between agents, so one
agent can be cut off at the provider (delete its app, or revoke its grant) without touching the
others, and the provider's own records name the agent. The only shared piece is agent-stream's
callback address, which carries no credential and routes each sign-in to the bot that asked
(by its connect request).

### Setting a provider up

Two ways, picked by the provider. Both leave the same thing: a client id (and, for a confidential
client, a secret) in this agent-runner's own secrets (`runner-secrets.json`, as `/config secret`
writes), never the agent's.

**1. Self-registration, only where the service offers it.** The MCP authorization standard lets
a client register itself *if* the service supports it; many MCP servers do not. agent-runner
tries it only when discovery finds a way:
* the MCP server's metadata (`/.well-known/oauth-protected-resource`) names its authorization
  server, and that server's metadata (`/.well-known/oauth-authorization-server`, whose `issuer`
  must equal the server's URL) gives a `registration_endpoint` (dynamic client registration,
  RFC 7591); or
* it accepts client ID metadata documents (`client_id_metadata_document_supported`, the newer MCP
  way): the client id is an HTTPS URL serving the client's metadata. agent-runner has no address
  of its own, so this needs agent-stream to serve the document; later, not in the first steps.

Support, as listed by each service and to be confirmed by discovery when the provider is added
(the table records what was found and when):

| Service | MCP server | Self-registration |
|---|---|---|
| Notion | `https://mcp.notion.com/mcp` | dynamic registration (to confirm) |
| Linear | `https://mcp.linear.app/mcp` | dynamic registration (to confirm) |
| Atlassian | `https://mcp.atlassian.com/v1/sse` | dynamic registration (to confirm) |
| Sentry | `https://mcp.sentry.dev/mcp` | dynamic registration (to confirm) |
| GitHub | `https://api.githubcopilot.com/mcp/` | none: a registered GitHub app (way 2) |
| Google, Microsoft, Slack | none of their own | none: way 2 |

When discovery finds neither, or registration is refused, `/connect` says so and falls back to
way 2. Nothing is assumed from the service's name.

What self-registration does on `/connect notion` (or `/connect add <url>`, below): registers a
client named after the agent ("agent-law") with both redirect addresses, saves the client id (and
secret, if one is issued) as `OAUTH_<NAME>_CLIENT_ID`/`_SECRET`, and goes on to the sign-in link.
Each agent registers its own client, so one app per agent costs nothing. The connection is to the
service's MCP server, so the agent gets it as an MCP server, not as `/env` (see "Remote MCP
servers" below).

**2. Guided: a registered app.** `/connect setup google` replies with the steps for that
provider, filled in for this agent:

```
Set up Google for agent-law (once, about 5 minutes):
1. https://console.cloud.google.com/apis/credentials → Create credentials → OAuth client ID
   Type: Web application. Name: agent-law
2. Authorized redirect URIs (both):
     https://stream.example.com/v2/oauth/callback
     https://localhost/oauth/callback
3. APIs & Services → Library: enable Gmail API, Google Calendar API
4. OAuth consent screen: publish it (Internal for a Workspace domain); in Testing, sign-ins
   expire after 7 days
5. Reply here:
     /connect setup google 1234-abc.apps.googleusercontent.com
     /config secret OAUTH_GOOGLE_CLIENT_SECRET <client secret>
```

The steps live with the provider's table entry (`setup` text with `{agent}`, `{redirect_uris}`
filled in), so a provider added in `oauth-providers.json` can carry its own.

**Where a client secret may be typed.** A client id is not a secret and may be sent anywhere. A
client secret is accepted in chat only where the chat hides it before it is stored, shown or
pushed:
* **agent-stream:** yes. `/config secret …` is sealed by agent-stream today (stored masked, nobody
  pushed, read once by the bot), so this works with no agent-stream change.
* **Telegram, WeChat:** no. A message there reaches push previews, the chat's history and other
  devices before anyone could delete it. agent-runner refuses `/config secret OAUTH_*` and
  `/connect setup` with a secret there, without echoing it, and asks for it to be revoked at the
  provider if one was sent. On these chats a provider is set up one of two ways:
  * **a public client with device flow**, where the provider allows one (GitHub, Microsoft): only
    the client id is needed, which is not a secret; `/connect` then uses device flow;
  * **the deployment's secrets** (`OAUTH_<NAME>_CLIENT_SECRET` in sops through
    `AGENT_SECRETS_CMD`), set up off chat.

  Providers that need a secret and have no device flow (Google for Gmail and Calendar, Slack,
  Notion's public integrations) are set up through agent-stream or the deployment's secrets.

The same rule covers the paste-back way's code less strictly: a code alone is single-use, expires
in minutes, and is useless without the PKCE verifier held in agent-runner's memory, so pasting it
on Telegram exposes nothing usable. It is still sealed on agent-stream.

**What "checks the pair" means.** A client id and secret cannot be fully verified until a real
sign-in completes. On `/connect setup`, agent-runner checks:
1. **Shape**, locally: non-empty, no spaces, and the provider's format where it has one (Google
   ids end in `.apps.googleusercontent.com`). A bad shape is refused.
2. **The provider's view of the client**, where the provider makes it observable without a user:
   a token request with a deliberately invalid code. `invalid_grant` means the provider
   authenticated the client (id and secret are right); `invalid_client` or `unauthorized_client`
   means they are wrong. Google, Microsoft and GitHub answer this way; a provider that does not
   distinguish is not probed.
3. **Everything else**, the redirect addresses, the consent screen, the enabled APIs, the scopes,
   only at the first real sign-in. The setup reply says which of these were checked: "Google: id
   and secret accepted by Google. Redirect addresses and consent screen are checked at the first
   /connect google." or, for a provider not probed, "saved, not verified".

A deployment that prefers files can put `OAUTH_<NAME>_CLIENT_ID`/`_SECRET` in its sops secrets;
`/connect` treats that provider as set up.

### `/connect add`: a service not in the table

`/connect add <mcp-url>` makes agent-runner contact a host the owner named, so it is treated as a
boundary, with the same rules the sandbox's egress gateway applies:
1. **Normalize before contacting anything:** `https` only; no user info, fragment or non-default
   port unless written explicitly; host lower-cased and IDNA-encoded. The reply shows the
   normalized host ("Register agent-law with mcp.example.com? yes/no"), and nothing is sent until
   the owner says yes.
2. **Addresses:** each name is resolved by agent-runner, and the connection is made to the
   address that was checked (no second lookup). Loopback, private, link-local, CGNAT and Tailscale,
   unique-local IPv6 and metadata addresses (169.254.169.254, `fd00:ec2::254`) are refused, also
   when a name resolves to one.
3. **Every URL it learns is checked the same way**: the authorization server, the registration,
   authorize, token and revocation endpoints from the metadata. The authorization server's
   `issuer` must match the URL it was fetched for.
4. **Redirects:** not followed across hosts. A same-host redirect is followed at most 3 times, each
   hop checked as above.
5. **Limits:** 10 s per request, 1 MiB per response, JSON only.
6. **What was confirmed is pinned:** the provider entry records the normalized MCP and
   authorization server hosts. A later change of either (a metadata update pointing elsewhere)
   stops refresh and asks the owner to confirm again.

Built-in providers skip the confirmation (their hosts are in the table) but get the same address,
redirect and limit checks.

Provider quirks to handle in the table, not in code paths:
* Google refresh tokens expire after 7 days while the app's consent screen is in "Testing":
  publish it (Internal for a Workspace domain) before relying on it. Google gives a refresh token
  only with `access_type=offline&prompt=consent`.
* Notion tokens do not expire and have no refresh token.
* Slack rotates tokens only if rotation is turned on for the app; the bot token (`xoxb-`) and the
  user token (`xoxp-`) are different grants: `env` says which one the agent gets.
* GitHub OAuth app tokens do not expire; a GitHub App's user tokens last 8 hours and refresh.

## Remote MCP servers

A self-registered connection is to an MCP server over HTTP, so the agent CLI must send the token
as a header. The token is never written into a config file as text: not `mcp.json`, not the CLI's
own config in `agent-home/`, not anything that is backed up or committed.

* **Stored:** the access token in the agent's `secrets.json` as `MCP_<NAME>_TOKEN`, like any
  `/env secret`; the refresh token in `oauth-connections.json`. Both 0600.
* **Declared:** `mcp.json` gains remote servers with a reference, not a value:
  `{ "url": "https://mcp.notion.com/mcp", "bearer_env": "MCP_NOTION_TOKEN" }`. `/connect` writes
  this entry; an owner may write one by hand.
* **Expanded at run time, per CLI, from the session's environment:** claude's `${VAR}` in a
  server's `headers`, codex's `bearer_token_env_var`, opencode's `{env:VAR}`. The CLI's config
  holds the reference; the value exists only in the session's environment. A CLI that cannot
  expand a reference does not get the server (the readiness report says so) rather than a literal
  token.
* **Redacted:** the value is an `/env secret`, so the session's redactor already removes it from
  logs, chat, memory, traces and the audit record.
* **Backups and git:** `secrets.json`, `runner-secrets.json` and `oauth-connections.json` are
  never committed in plaintext (sops for the first two, as today; `oauth-connections.json` is
  host-only state and is excluded from backups that are not encrypted). `mcp.json` holds no
  secret and is committed as is.

With the sandbox's `deliver: inject` (below), the header is added by the egress gateway instead and
the agent's environment does not hold the token at all.

## Tokens

| What | Where | The agent |
|---|---|---|
| access token | the agent's `secrets.json`, as the provider's `env` name (`NOTION_TOKEN`), description "OAuth: Notion, lei@…, expires …" | gets `$NOTION_TOKEN` from the next session, redacted like any secret |
| refresh token, expiry, scopes, account | `STATE_ROOT/oauth-connections.json` (0600, beside `runner-secrets.json`) | never |

**The record of each connection.** A connection belongs to the agent, but who granted it is kept.
`oauth-connections.json` holds, per connection: provider; account (the provider's user id and
email or workspace, from its userinfo or token response); scopes requested and granted; client id;
**granted by** (chat, user id and name of the owner or admin who ran `/connect`, and the thread);
granted at; last refreshed; and, after `/disconnect` or a failed refresh, revoked by, at and why
(and whether the provider's revocation succeeded). Every change is also appended to
`STATE_ROOT/oauth-audit.jsonl` (no token values), which outlives the connection. `/connect` shows
each connection's account, scopes, who granted it and when; `/connect history notion` shows its
log.

Writing the access token into `secrets.json` means everything that already handles secrets (the
environment, redaction, `/env`, the sops round-trip) handles connections unchanged. `/env unset
NOTION_TOKEN` removes the token but not the connection; `/disconnect` removes both.

**Refresh.** Before each session starts, agent-runner refreshes any connection whose access token
expires within 30 minutes (`oauthconn.RefreshMargin`), and writes the new token to `secrets.json`.
A refresh that cannot reach the provider leaves the old token. One the provider refuses
(`invalid_grant`) marks the connection as needing a sign-in: it is not tried again, `/connect`
shows "needs signing in again", and the session gets a warning ("Google needs signing in again:
/connect google"). Both are logged and the refusal is in the audit log. A token refreshed while a
session runs reaches that session only at its next start: a session longer than the token's life
(Google and Microsoft: 1 hour) may see it expire. With the sandbox, the later step below removes
that limit.

**Concurrency.** Refreshes take a per-connection lock, so two sessions starting together refresh
once. Providers that rotate refresh tokens (Microsoft, Slack with rotation) invalidate the old one
on use: the new one is written before the lock is released.

## Security

* `state` is single-use, bound to the thread and the person who typed `/connect`, and expires
  after 10 minutes. Pending requests (verifier, state, provider, scopes) are in memory only: a
  restart drops them, and `/connect` is run again.
* PKCE (S256) on every authorization-code sign-in, also with a client secret.
* Only the agent's owner and the people who may run its commands (`STREAM_ADMIN_USERS` on
  agent-stream, `TELEGRAM_CHAT_ID`, `WECHAT_ALLOWED_USERS`) may `/connect`, `/connect setup` and
  `/disconnect`. Connections are the agent's, not the person's: anyone the agent works for in a
  channel uses them. Per-person connections are out of scope.
* A self-registered client is only as trusted as the MCP server's URL: `/connect add` shows the
  authorization server's host and asks for a yes before registering with one not in the table.
* Scopes are the provider's defaults in the table unless `/connect` names more; the reply lists
  the scopes granted. Prefer read-only scopes; a mailbox or payments grant still belongs to a
  host-side job, not the agent (see docs/sandbox.md, "Which way for a service").
* Logs and the audit record name the provider, account and scopes, never token values.

## Later: with the sandbox

When `AGENT_SANDBOX` is on, a connection can be given to the egress gateway instead of the agent:
the access token stays in agent-runner and `AGENT_SANDBOX_INJECT` adds it per request
(`api.notion.com:Authorization=Bearer $NOTION_TOKEN`). The gateway reads the current token at
each request, so a long session never sees one expire, and the agent never holds it. A
connection's `deliver` setting (`env` or `inject`) picks which.

## Steps

1. agent-runner: providers table, `oauth-connections.json` with its record and audit log, refresh
   at session start, `/connect setup` (guided; secrets only through agent-stream's existing
   sealing of `/config secret`, or the deployment's secrets), `/connect` with device flow,
   `/disconnect`. Providers: GitHub and Microsoft as public clients (device flow, any chat);
   Google through agent-stream or the deployment's secrets. Paste back of a code on every chat
   (a code is useless without the verifier); sealed on agent-stream from step 2.
2. agent-stream: connect requests, `/v2/oauth/callback`, sealing `/connect … code=` and pasted
   redirect URLs. agent-runner uses it when the chat is agent-stream and `STREAM_SERVER_URL` is
   https (or http on loopback); the setup steps then list both redirect addresses. Built and
   tested end to end on both servers (`e2e/connect_stream_e2e_test.go`).
3. Self-registration for MCP servers that offer it: remote servers in `mcp.json` with token
   references expanded per CLI, discovery and RFC 7591 registration, `/connect add` with its
   checks. Providers: those whose discovery confirms registration (Notion, Linear first).
4. More providers as needed; `deliver: inject` for sandboxed agents.

## Open questions

* Should `/connect` on agent-stream also work from the iOS app without a web session? The
  **Connect** step needs the person signed in to agent-stream's web app in the browser that did
  the OAuth sign-in.
