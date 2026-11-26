# Setting up a new agent — Design

Status: **parts 1 and 2 implemented** (`AGENT_SECRETS_CMD`, `BIND=auto` as the default,
the missing list in `/bootstrap`). Part 3, guided set-up, is proposed.

## Problem

A new agent today takes a dozen steps, and most of them are copies of
another agent's folder: secrets tooling, a port picked by hand, chat
settings, credentials. Only a few things are really the agent's own: what
it does (`agent.md`, `prompt.md`), what it may reach, the credentials for
those services, and where it talks.

Whatever removes the copying must not assume one way of working. People
keep secrets in sops, 1Password, Vault, a plain `.env`, or a container
platform's environment; they talk to agents over agent-stream, Telegram,
WeChat or only the REST API; they deploy with launchd, Docker, qifa or
Kubernetes. agent-runner stays neutral on all of these.

## 1. Secrets from a command: `AGENT_SECRETS_CMD`

A shell command whose standard output is dotenv (`NAME=value` lines)
supplies agent-runner's own settings and secrets:

```sh
AGENT_SECRETS_CMD=sops decrypt --input-type dotenv --output-type dotenv .env.sops
AGENT_SECRETS_CMD=op inject -i secrets.env.tpl
AGENT_SECRETS_CMD=vault kv get -format=json secret/agents/ops | jq -r '.data.data | to_entries[] | "\(.key)=\(.value)"'
```

agent-runner knows no secrets manager; any with a CLI works, as with git's
credential helpers.

- **Order:** OS env > `.env.local` > the command's output > `.env.<instance>` > `.env`.
  `/config set` still overrides it, the files sit below it.
- **When:** at each configuration load: start-up, and every reload
  (`/config set`). A failure at start-up stops agent-runner with the
  command's error (its stderr, never its stdout). A failure on reload keeps
  the values from the last good run and logs a warning.
- **Bounds:** run with `sh -c` in the working directory, no stdin, 30 s
  timeout, at most 1 MiB of output. Output that is not dotenv is refused
  without quoting it.
- **Nothing on disk:** the values are held in the process only. No
  plaintext `.env` to forget, and no decrypt step before starting.
- **Who sets it:** only the OS environment or `.env` / `.env.<instance>`.
  `.env.local` is ignored for this name and `/config set` refuses it: chat
  must not be able to choose a command agent-runner runs. Its output cannot
  set it either.
- **Whose values:** agent-runner's. Every name the command supplies is
  kept from host-run (unsandboxed) agents and redacted from what is
  recorded, like the bot tokens. The exceptions are the model provider
  keys and the agent CLI's own login (`CLAUDE_CODE_OAUTH_TOKEN`, ...),
  which the CLI needs, as from `.env`. A secret meant for the agent itself
  goes in `/env secret` / `secrets.json`; one the agent should use without
  holding goes here and into `AGENT_SANDBOX_INJECT`.

## 2. Smaller defaults

**`BIND`** (formerly `API_BIND`) defaults to **`auto`** (or `host:auto`):
a free port from 23400–23599, on `127.0.0.1` for a bare `auto`. A single
agent still gets 23400; a second one on the host gets the next free port
instead of failing. `agent-cli` finds it in `STATE_ROOT/api-bind`. The port is remembered in
`STATE_ROOT/api-bind` and tried first at the next start, so the address
stays put while it is free. It is resolved once per process, so a reload
never moves the listener. `/config` and `/bootstrap` show the address.

**`/bootstrap` lists what is missing.** Beside the CLI's warnings, it
lists each value the configuration refers to and lacks, with the command
that gives it (`internal/readiness`):

| Refers to it | Fix shown |
|---|---|
| a `$NAME` in `AGENT_SANDBOX_INJECT`, not in `/config secret`'s file or the environment | `.env`, the secrets command, or `/config secret` |
| `AGENT_SANDBOX_INJECT` set while `AGENT_SANDBOX=off` | turn the sandbox on |
| a repo in `repos.json` whose `secret` is not in `secrets.json` | `/env secret NAME` |
| one half of a chat connection (`STREAM_BOT_TOKEN` without `STREAM_SERVER_URL`, `TELEGRAM_BOT_TOKEN` without `TELEGRAM_CHAT_ID`) | the other half |
| a credential-shaped name (`…_TOKEN`, `…_KEY`, `…_SECRET`, `…_PASSWORD`) written with an empty value in `.env` or the command's output | fill it in |

`ready` is true only when the list is empty. `POST /bootstrap` returns it as
`missing: [{name, why, fix}]` and the address as `listen`.

Listing a name with an empty value is how a template or a hand-written
`.env` says "to fill in", so the check needs no schema of its own.

## 3. Guided set-up (proposed)

Templates were considered and rejected: they only cover agents someone has
already templated, and a copy falls behind its source. Instead, the agent
sets itself up from a description, with the pieces agent-runner already
has:

1. In an empty folder, start agent-runner and run `/bootstrap` (or
   `POST /bootstrap` with `{"describe": "..."}`).
2. Describe the agent: "manage repos and developer access on
   git.example.com".
3. It drafts `agent.md` and `prompt.md` as a **proposal**
   (`internal/proposals`): reviewed, edited, applied only on an admin's yes.
4. With the draft it proposes the configuration the job needs, as
   commands: the egress hosts, a sandbox inject rule for an API it should
   use without holding the token, the secrets each needs (named, never
   valued). Settings are applied with the proposal; secrets are asked for
   with `/env secret` or `/config secret` (sealed on agent-stream), or put
   in the secrets command's source.
5. `/bootstrap` re-checks with part 2's missing list until it is ready.

"Start from ../other-agent" is more input for step 3: that agent's
`agent.md` and settings, as an example, not a copy.

Open questions: which model drafts (the fast model is enough for a draft;
the work model for a reviewed one), and whether a draft may propose
`AGENT_SANDBOX_INJECT` or only describe it for the admin to set.
