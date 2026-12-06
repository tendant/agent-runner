package oauthconn

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/agent-runner/agent-runner/internal/agentsecrets"
)

// pendingTTL is how long a sign-in link stays good.
const pendingTTL = 10 * time.Minute

// Config is what a Manager works on: one agent's files.
type Config struct {
	// ConnectionsFile is STATE_ROOT/oauth-connections.json; its audit log
	// and lock are beside it.
	ConnectionsFile string
	// RunnerSecretsFile holds the apps' client ids and secrets (/config
	// secret): agent-runner's, never the agent's.
	RunnerSecretsFile string
	// AgentSecretsFile is the agent's secrets.json, where the access token
	// goes, as the provider's Env name.
	AgentSecretsFile string
	// AgentName names the agent in setup steps (the app to register).
	AgentName string
	// StreamCallbackURL is agent-stream's OAuth callback
	// (STREAM_SERVER_URL/v2/oauth/callback), the redirect for sign-ins
	// started on agent-stream; "" without agent-stream.
	StreamCallbackURL string
	// HTTPClient overrides the guarded client (tests).
	HTTPClient *http.Client
	// Providers overrides the built-in providers (tests).
	Providers map[string]*Provider
	// Getenv reads agent-runner's environment for client credentials that
	// come from the deployment (AGENT_SECRETS_CMD); nil is os.Getenv.
	Getenv func(string) string
}

// Manager runs /connect for one agent. Safe for concurrent use.
type Manager struct {
	cfg   Config
	st    *store
	agent *agentsecrets.Store

	mu      sync.Mutex
	pending map[string]*pending           // by state
	devices map[string]context.CancelFunc // a device flow running, by provider
}

// StateSource asks agent-stream for a connect request for the thread and
// person a /connect came from; the id it returns is the OAuth state, and
// agent-stream sends the code back to this bot, sealed. nil off agent-stream.
type StateSource func(ctx context.Context, provider, title string) (string, error)

type pending struct {
	provider string
	redirect string
	verifier string
	scopes   []string
	by       Grantor
	expires  time.Time
}

// New returns a Manager for cfg.
func New(cfg Config) *Manager {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = guardedClient()
	}
	if cfg.Getenv == nil {
		cfg.Getenv = os.Getenv
	}
	if cfg.AgentName == "" {
		cfg.AgentName = "agent-runner"
	}
	return &Manager{
		cfg:     cfg,
		st:      &store{path: cfg.ConnectionsFile},
		agent:   agentsecrets.New(cfg.AgentSecretsFile),
		pending: map[string]*pending{},
		devices: map[string]context.CancelFunc{},
	}
}

// Provider returns the provider named name.
func (m *Manager) Provider(name string) (*Provider, bool) {
	if m.cfg.Providers != nil {
		p, ok := m.cfg.Providers[strings.ToLower(strings.TrimSpace(name))]
		return p, ok
	}
	return Lookup(name)
}

func (m *Manager) providers() []*Provider {
	if m.cfg.Providers == nil {
		return Providers()
	}
	out := make([]*Provider, 0, len(m.cfg.Providers))
	for _, p := range m.cfg.Providers {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (m *Manager) ctx(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, m.cfg.HTTPClient)
}

// Client returns p's client id and secret: agent-runner's own secrets
// first, then its environment.
func (m *Manager) Client(p *Provider) (id, secret string) {
	lookup := func(name string) string {
		if m.cfg.RunnerSecretsFile != "" {
			if list, err := agentsecrets.New(m.cfg.RunnerSecretsFile).List(); err == nil {
				for _, s := range list {
					if s.Name == name {
						return s.Value
					}
				}
			}
		}
		return m.cfg.Getenv(name)
	}
	return lookup(p.IDName()), lookup(p.SecretName())
}

// ready reports whether p is set up for a sign-in, and if not, why.
func (m *Manager) ready(p *Provider) (bool, string) {
	id, secret := m.Client(p)
	switch {
	case id == "":
		return false, "not set up: /connect setup " + p.Name
	case !p.DeviceFlow() && secret == "":
		return false, "needs its client secret: /config secret " + p.SecretName() + " <secret> (on agent-stream)"
	}
	return true, ""
}

// Status is /connect: every provider and its state.
func (m *Manager) Status() string {
	recs, err := m.st.all()
	if err != nil {
		return "error: " + err.Error()
	}
	var b strings.Builder
	b.WriteString("Connections (the agent's, kept fresh by agent-runner):\n")
	for _, p := range m.providers() {
		r := recs[p.Name]
		switch {
		case r != nil && r.NeedsSignIn != "":
			fmt.Fprintf(&b, "• %s: needs signing in again (%s): /connect %s\n", p.Title, r.NeedsSignIn, p.Name)
		case r != nil:
			fmt.Fprintf(&b, "• %s: connected as %s, $%s; scopes %s; granted by %s, %s%s\n",
				p.Title, orDash(r.Account), r.Env, orDash(strings.Join(shown(r), " ")),
				r.GrantedBy, r.GrantedAt.Format("2006-01-02"), expiryNote(r.Expiry))
		default:
			if ok, why := m.ready(p); ok {
				fmt.Fprintf(&b, "• %s: ready: /connect %s\n", p.Title, p.Name)
			} else {
				fmt.Fprintf(&b, "• %s: %s\n", p.Title, why)
			}
		}
	}
	b.WriteString("\n/connect <provider> [scopes] · /connect setup <provider> · /connect history <provider> · /disconnect <provider>")
	return b.String()
}

func shown(r *Record) []string {
	if len(r.GrantedScopes) > 0 {
		return r.GrantedScopes
	}
	return r.Scopes
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func expiryNote(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return "; token until " + t.Local().Format("15:04 Jan 2")
}

// Setup is /connect setup <provider> [client id]. Without an id it shows the
// steps (or, when the provider is set up, checks it again); with one it
// saves it, then checks what it can.
func (m *Manager) Setup(ctx context.Context, p *Provider, clientID string, by Grantor) string {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		if id, _ := m.Client(p); id == "" {
			return p.SetupText(m.cfg.AgentName, m.Redirects())
		}
		return m.check(ctx, p)
	}
	if err := p.CheckClientID(clientID); err != nil {
		return "error: " + err.Error() + ". Nothing was saved."
	}
	if m.cfg.RunnerSecretsFile == "" {
		return "error: agent-runner has no state directory (STATE_ROOT) to keep the client id in"
	}
	if err := agentsecrets.New(m.cfg.RunnerSecretsFile).Set(p.IDName(), clientID, p.Title+" OAuth app (client id), /connect"); err != nil {
		return "error: " + err.Error()
	}
	m.auditf(Event{Provider: p.Name, Event: "set_up", By: &by, Detail: "client id saved"})
	return "Saved the " + p.Title + " client id. " + m.check(ctx, p)
}

// check reports what can be verified about p's app without a sign-in. It
// says which parts were checked, and which wait for the first sign-in.
func (m *Manager) check(ctx context.Context, p *Provider) string {
	id, secret := m.Client(p)
	ctx, cancel := context.WithTimeout(m.ctx(ctx), 15*time.Second)
	defer cancel()
	if p.DeviceFlow() {
		// Asking for a device code is harmless (it is never shown or used)
		// and proves the id and that device flow is on.
		if _, err := p.config(id, "", p.Scopes(nil)).DeviceAuth(ctx); err != nil {
			return p.Title + " refused the client id for device flow (" + oauthErr(err) + "). Check the id, and that the app allows device flow (" + deviceHint(p) + "), then /connect setup " + p.Name + " <client id>."
		}
		return p.Title + " accepted the client id for device flow. The scopes are checked at the first sign-in: /connect " + p.Name
	}
	if secret == "" {
		return "Next, the client secret: /config secret " + p.SecretName() + " <secret>, on agent-stream (it is refused on Telegram and WeChat), then /connect setup " + p.Name + " to check it."
	}
	if !p.Probe {
		return "Saved, not verified: " + p.Title + " cannot be asked about an app without a sign-in. The first /connect " + p.Name + " will tell."
	}
	_, err := p.config(id, secret, nil).Exchange(ctx, "agent-runner-probe-"+randomString(8))
	var re *oauth2.RetrieveError
	switch {
	case errors.As(err, &re) && re.ErrorCode == "invalid_grant":
		return p.Title + " accepted the client id and secret. The redirect address, consent screen and scopes are checked at the first sign-in: /connect " + p.Name
	case errors.As(err, &re) && (re.ErrorCode == "invalid_client" || re.ErrorCode == "unauthorized_client"):
		return p.Title + " refused the client id or secret (" + re.ErrorCode + "): check both, then /connect setup " + p.Name + " <client id> and /config secret " + p.SecretName() + " <secret>."
	case err == nil:
		return "Saved, not verified: " + p.Title + " answered the check unexpectedly. The first /connect " + p.Name + " will tell."
	default:
		return "Saved, not verified: could not reach " + p.Title + " (" + oauthErr(err) + "). The first /connect " + p.Name + " will tell."
	}
}

func deviceHint(p *Provider) string {
	switch p.Name {
	case "github":
		return `"Enable Device Flow" in the app's settings`
	case "microsoft":
		return `"Allow public client flows" under Authentication`
	}
	return "the provider's device flow setting"
}

// Connect is /connect <provider> [scopes]: a device flow, whose result send
// reports, or a sign-in link whose redirect URL the owner pastes back.
func (m *Manager) Connect(ctx context.Context, p *Provider, extra []string, by Grantor, send func(string), viaStream StateSource) string {
	if ok, why := m.ready(p); !ok {
		return p.Title + " is " + why
	}
	if msg := m.envFree(p); msg != "" {
		return msg
	}
	id, secret := m.Client(p)
	scopes := p.Scopes(extra)
	cfg := p.config(id, secret, scopes)

	if p.DeviceFlow() {
		if send == nil {
			return "error: device sign-in reports back in chat; run /connect from a chat"
		}
		dctx, cancel := context.WithTimeout(m.ctx(context.Background()), 30*time.Minute)
		da, err := cfg.DeviceAuth(dctx)
		if err != nil {
			cancel()
			return "error: " + p.Title + " refused to start a sign-in (" + oauthErr(err) + "). /connect setup " + p.Name + " checks the app."
		}
		m.mu.Lock()
		if prev := m.devices[p.Name]; prev != nil {
			prev()
		}
		m.devices[p.Name] = cancel
		m.mu.Unlock()
		go func() {
			defer cancel()
			tok, err := cfg.DeviceAccessToken(dctx, da)
			m.mu.Lock()
			delete(m.devices, p.Name)
			m.mu.Unlock()
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return // replaced by a newer /connect
				}
				send(p.Title + " sign-in ended without a connection (" + oauthErr(err) + "). Nothing was saved: /connect " + p.Name + " to try again.")
				return
			}
			send(m.save(dctx, p, cfg, tok, scopes, by))
		}()
		uri := da.VerificationURIComplete
		if uri == "" {
			uri = da.VerificationURI
		}
		return fmt.Sprintf("Sign in to %s for this agent:\n1. Open %s\n2. Enter the code %s\nI'll say here when it's done (the code is good for %s). Scopes: %s",
			p.Title, uri, da.UserCode, untilText(da.Expiry), strings.Join(scopes, " "))
	}

	verifier := oauth2.GenerateVerifier()
	state, redirect, note := randomString(24), PasteBackRedirect, ""
	if viaStream != nil && m.cfg.StreamCallbackURL != "" {
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		id, err := viaStream(sctx, p.Name, p.Title)
		cancel()
		if err == nil {
			state, redirect = id, m.cfg.StreamCallbackURL
		} else {
			slog.Warn("oauth: agent-stream callback unavailable; pasting back instead", "provider", p.Name, "error", err)
			note = "(agent-stream could not take the sign-in back: " + truncate(err.Error(), 120) + ", so it comes back by pasting.)\n"
		}
	}
	m.mu.Lock()
	m.prune()
	m.pending[state] = &pending{provider: p.Name, redirect: redirect, verifier: verifier, scopes: scopes, by: by, expires: time.Now().Add(pendingTTL)}
	m.mu.Unlock()
	cfg.RedirectURL = redirect
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier)}
	for k, v := range p.ExtraAuthParams {
		opts = append(opts, oauth2.SetAuthURLParam(k, v))
	}
	link := cfg.AuthCodeURL(state, opts...)
	if redirect != PasteBackRedirect {
		return fmt.Sprintf("Sign in to %s for this agent (good for 10 minutes):\n%s\n\nAfter you approve, agent-stream shows a page: press Connect there (signed in to agent-stream in that browser). I'll say here when it's done.\nScopes: %s",
			p.Title, link, strings.Join(scopes, " "))
	}
	return note + fmt.Sprintf("Sign in to %s for this agent (good for 10 minutes):\n%s\n\nAfter you approve, the browser goes to a page that doesn't load (%s…). That's expected: copy that page's address and send it here as\n/connect %s <the address>\nScopes: %s",
		p.Title, link, PasteBackRedirect, p.Name, strings.Join(scopes, " "))
}

func untilText(t time.Time) string {
	if t.IsZero() {
		return "a few minutes"
	}
	d := time.Until(t).Round(time.Minute)
	if d < time.Minute {
		return "under a minute"
	}
	return d.String()
}

// prune drops expired sign-in links. Hold m.mu.
func (m *Manager) prune() {
	now := time.Now()
	for s, pd := range m.pending {
		if now.After(pd.expires) {
			delete(m.pending, s)
		}
	}
}

// Redirects are the redirect addresses an app should register: agent-stream's
// callback (when there is one) and the paste-back address.
func (m *Manager) Redirects() []string {
	if m.cfg.StreamCallbackURL != "" {
		return []string{m.cfg.StreamCallbackURL, PasteBackRedirect}
	}
	return []string{PasteBackRedirect}
}

// LooksLikeRedirect reports whether arg is a pasted redirect address (or
// its query), as opposed to scopes.
func LooksLikeRedirect(arg string) bool {
	arg = strings.TrimSpace(arg)
	return strings.HasPrefix(arg, "https://") || strings.HasPrefix(arg, "http://") ||
		strings.Contains(arg, "code=") || strings.Contains(arg, "error=")
}

// Complete is /connect <provider> <pasted redirect address>.
func (m *Manager) Complete(ctx context.Context, p *Provider, pasted string, by Grantor) string {
	pasted = strings.TrimSpace(pasted)
	q := pasted
	if u, err := url.Parse(pasted); err == nil && u.RawQuery != "" {
		q = u.RawQuery
	} else {
		// "code=… state=…", as agent-stream's callback sends it.
		q = strings.Join(strings.Fields(pasted), "&")
	}
	vals, err := url.ParseQuery(strings.TrimPrefix(q, "?"))
	if err != nil {
		return "error: that doesn't look like the address the sign-in ended on. Nothing was saved."
	}
	if e := vals.Get("error"); e != "" {
		m.dropState(vals.Get("state"))
		return p.Title + " ended the sign-in: " + e + " " + vals.Get("error_description") + ". Nothing was saved: /connect " + p.Name + " to try again."
	}
	code, state := vals.Get("code"), vals.Get("state")
	if code == "" || state == "" {
		return "error: the address has no code or state; copy the whole address the browser ended on. Nothing was saved."
	}
	m.mu.Lock()
	m.prune()
	pd := m.pending[state]
	if pd != nil && pd.provider == p.Name && (pd.by.UserID == "" || by.UserID == "" || pd.by.UserID == by.UserID) {
		delete(m.pending, state) // single use
	} else {
		pd = nil
	}
	m.mu.Unlock()
	if pd == nil {
		return "That sign-in is unknown or expired (links last 10 minutes, are used once, and are lost when agent-runner restarts), or was started by someone else. Nothing was saved: /connect " + p.Name + " for a new link."
	}
	id, secret := m.Client(p)
	cfg := p.config(id, secret, pd.scopes)
	cfg.RedirectURL = pd.redirect // the exchange names the redirect the sign-in used
	xctx, cancel := context.WithTimeout(m.ctx(ctx), 20*time.Second)
	defer cancel()
	tok, err := cfg.Exchange(xctx, code, oauth2.VerifierOption(pd.verifier))
	if err != nil {
		return p.Title + " refused the sign-in (" + oauthErr(err) + "). Nothing was saved: /connect " + p.Name + " to try again; /connect setup " + p.Name + " checks the app."
	}
	return m.save(xctx, p, cfg, tok, pd.scopes, pd.by)
}

func (m *Manager) dropState(state string) {
	if state == "" {
		return
	}
	m.mu.Lock()
	delete(m.pending, state)
	m.mu.Unlock()
}

// envFree refuses a connection whose name the agent already has as a
// secret of its own, which the connection would overwrite.
func (m *Manager) envFree(p *Provider) string {
	if rec, _ := m.st.get(p.Name); rec != nil && rec.Env == p.Env {
		return "" // a reconnection replaces its own token
	}
	list, err := m.agent.List()
	if err != nil {
		return "error: " + err.Error()
	}
	for _, s := range list {
		if s.Name == p.Env {
			return fmt.Sprintf("The agent already has its own /env secret %s, which a %s connection would replace. Nothing was changed: /env unset %s first if the connection should take its place.", p.Env, p.Title, p.Env)
		}
	}
	return ""
}

// save stores a new connection: the access token as the agent's secret,
// the rest in the connections file, and an audit line.
func (m *Manager) save(ctx context.Context, p *Provider, cfg *oauth2.Config, tok *oauth2.Token, scopes []string, by Grantor) string {
	account := m.account(ctx, p, tok)
	granted := grantedScopes(tok)
	defer m.st.lock()()
	recs, err := m.st.read()
	if err != nil {
		return "error: " + err.Error()
	}
	rec := &Record{
		Provider: p.Name, Account: account, ClientID: cfg.ClientID, Env: p.Env,
		Scopes: scopes, GrantedScopes: granted, RefreshToken: tok.RefreshToken,
		Expiry: tok.Expiry, GrantedBy: by, GrantedAt: time.Now().UTC(),
	}
	if old := recs[p.Name]; old != nil && rec.RefreshToken == "" {
		rec.RefreshToken = old.RefreshToken // a provider may send it only the first time
	}
	if err := m.agent.Set(p.Env, tok.AccessToken, describe(p, rec)); err != nil {
		return "error: could not save the token for the agent: " + err.Error()
	}
	recs[p.Name] = rec
	if err := m.st.write(recs); err != nil {
		return "error: " + err.Error()
	}
	m.auditf(Event{Provider: p.Name, Event: "connected", Account: account, Scopes: shown(rec), By: &by})
	slog.Info("oauth: connected", "provider", p.Name, "account", account, "scopes", strings.Join(shown(rec), " "), "by", by.String())
	note := ""
	if !tok.Expiry.IsZero() && tok.RefreshToken == "" && rec.RefreshToken == "" {
		note = " " + p.Title + " gave no refresh token, so the connection ends when this token does."
	}
	return fmt.Sprintf("Connected %s as %s: the agent has $%s from its next session. Scopes: %s.%s",
		p.Title, orDash(account), p.Env, orDash(strings.Join(shown(rec), " ")), note)
}

func describe(p *Provider, r *Record) string {
	d := "OAuth: " + p.Title
	if r.Account != "" {
		d += ", " + r.Account
	}
	d += "; kept fresh by agent-runner (/connect)"
	return d
}

func grantedScopes(tok *oauth2.Token) []string {
	s, _ := tok.Extra("scope").(string)
	if s == "" {
		return nil
	}
	return strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ',' })
}

// account asks the provider who signed in. "" when it cannot tell.
func (m *Manager) account(ctx context.Context, p *Provider, tok *oauth2.Token) string {
	if p.UserInfoURL == "" || p.account == nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.UserInfoURL, nil)
	if err != nil {
		return ""
	}
	tok.SetAuthHeader(req)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agent-runner") // GitHub requires one
	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var info map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&info) != nil {
		return ""
	}
	return p.account(info)
}

// Disconnect is /disconnect <provider>: revoke at the provider where it
// can, remove the agent's token and the connection, and record it.
func (m *Manager) Disconnect(ctx context.Context, p *Provider, by Grantor) string {
	unlock := m.st.lock()
	recs, err := m.st.read()
	if err != nil {
		unlock()
		return "error: " + err.Error()
	}
	rec := recs[p.Name]
	if rec == nil {
		unlock()
		return p.Title + " is not connected."
	}
	delete(recs, p.Name)
	err = m.st.write(recs)
	unlock()
	if err != nil {
		return "error: " + err.Error()
	}
	m.mu.Lock()
	if cancel := m.devices[p.Name]; cancel != nil {
		cancel()
	}
	m.mu.Unlock()

	revoked := "not revoked at " + p.Title + " (it has no way to): remove the app's access in your " + p.Title + " account settings if it should end there too"
	if p.RevokeURL != "" {
		token := rec.RefreshToken
		if token == "" {
			if list, err := m.agent.List(); err == nil {
				for _, s := range list {
					if s.Name == rec.Env {
						token = s.Value
					}
				}
			}
		}
		if token != "" {
			if err := m.revoke(ctx, p, token); err != nil {
				revoked = "revoking at " + p.Title + " failed (" + err.Error() + "): remove the app's access in your " + p.Title + " account settings"
				m.auditf(Event{Provider: p.Name, Event: "revoke_failed", Account: rec.Account, By: &by, Detail: err.Error()})
			} else {
				revoked = "revoked at " + p.Title
			}
		}
	}
	if _, err := m.agent.Remove(rec.Env); err != nil {
		return "error: the connection is gone but the agent's $" + rec.Env + " could not be removed: " + err.Error() + " (/env unset " + rec.Env + ")"
	}
	m.auditf(Event{Provider: p.Name, Event: "disconnected", Account: rec.Account, By: &by, Detail: revoked})
	return fmt.Sprintf("Disconnected %s (%s): $%s is gone from the agent's next session; %s.", p.Title, orDash(rec.Account), rec.Env, revoked)
}

func (m *Manager) revoke(ctx context.Context, p *Provider, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.RevokeURL, strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// History is /connect history <provider>.
func (m *Manager) History(p *Provider) string {
	events, err := m.st.history(p.Name, 20)
	if err != nil {
		return "error: " + err.Error()
	}
	if len(events) == 0 {
		return "No " + p.Title + " connection history."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s connection history (newest last):\n", p.Title)
	for _, e := range events {
		fmt.Fprintf(&b, "• %s %s", e.Time.Local().Format("2006-01-02 15:04"), e.Event)
		if e.Account != "" {
			b.WriteString(" " + e.Account)
		}
		if e.By != nil {
			b.WriteString(" by " + e.By.String())
		}
		if e.Detail != "" {
			b.WriteString(": " + e.Detail)
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// RefreshDue refreshes every connection whose access token expires within
// margin, writing each new token to the agent's secrets. It runs before a
// session loads the agent's environment. A refresh the provider refuses
// marks the connection as needing a sign-in; one that cannot reach the
// provider leaves the old token. It returns a line per problem.
func (m *Manager) RefreshDue(ctx context.Context, margin time.Duration) []string {
	recs, err := m.st.all()
	if err != nil {
		return []string{"connections unreadable: " + err.Error()}
	}
	var problems []string
	for name, r := range recs {
		if r.RefreshToken == "" || r.NeedsSignIn != "" || r.Expiry.IsZero() || time.Until(r.Expiry) > margin {
			continue
		}
		p, ok := m.Provider(name)
		if !ok {
			continue
		}
		if msg := m.refresh(ctx, p, margin); msg != "" {
			problems = append(problems, msg)
		}
	}
	return problems
}

func (m *Manager) refresh(ctx context.Context, p *Provider, margin time.Duration) string {
	defer m.st.lock()()
	recs, err := m.st.read()
	if err != nil {
		return err.Error()
	}
	r := recs[p.Name]
	if r == nil || r.RefreshToken == "" || time.Until(r.Expiry) > margin {
		return "" // another process refreshed it meanwhile
	}
	id, secret := m.Client(p)
	cfg := p.config(id, secret, r.Scopes)
	rctx, cancel := context.WithTimeout(m.ctx(ctx), 15*time.Second)
	defer cancel()
	tok, err := cfg.TokenSource(rctx, &oauth2.Token{RefreshToken: r.RefreshToken, Expiry: time.Unix(1, 0)}).Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && (re.ErrorCode == "invalid_grant" || re.ErrorCode == "invalid_client" || re.ErrorCode == "unauthorized_client") {
			r.NeedsSignIn = re.ErrorCode
			_ = m.st.write(recs)
			m.auditf(Event{Provider: p.Name, Event: "refresh_failed", Account: r.Account, Detail: re.ErrorCode})
			slog.Warn("oauth: refresh refused; the connection needs a new sign-in", "provider", p.Name, "error", re.ErrorCode)
			return p.Title + " needs signing in again (" + re.ErrorCode + "): /connect " + p.Name
		}
		slog.Warn("oauth: refresh failed; the old token stays", "provider", p.Name, "error", oauthErr(err))
		return p.Title + " token could not be refreshed (" + oauthErr(err) + "); the old one is used"
	}
	if err := m.agent.Set(r.Env, tok.AccessToken, describe(p, r)); err != nil {
		return "could not save the refreshed " + p.Title + " token: " + err.Error()
	}
	if tok.RefreshToken != "" {
		r.RefreshToken = tok.RefreshToken // rotated: the old one no longer works
	}
	r.Expiry = tok.Expiry
	r.RefreshedAt = time.Now().UTC()
	if err := m.st.write(recs); err != nil {
		return "could not record the refreshed " + p.Title + " token: " + err.Error()
	}
	m.auditf(Event{Provider: p.Name, Event: "refreshed", Account: r.Account})
	return ""
}

func (m *Manager) auditf(e Event) {
	if err := m.st.audit(e); err != nil {
		slog.Warn("oauth: audit log not written", "provider", e.Provider, "event", e.Event, "error", err)
	}
}

// oauthErr is an error short enough for a chat reply, never a token.
func oauthErr(err error) string {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		if re.ErrorCode != "" {
			if re.ErrorDescription != "" {
				return re.ErrorCode + ": " + truncate(re.ErrorDescription, 160)
			}
			return re.ErrorCode
		}
		if re.Response != nil {
			return "HTTP " + re.Response.Status
		}
	}
	return truncate(err.Error(), 200)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
