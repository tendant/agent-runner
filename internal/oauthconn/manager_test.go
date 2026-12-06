package oauthconn

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/agent-runner/agent-runner/internal/agentsecrets"
)

// fakeProvider is an OAuth server: device flow, authorization code with
// PKCE, refresh, user info and revocation.
type fakeProvider struct {
	t  *testing.T
	ts *httptest.Server

	mu            sync.Mutex
	pendingPolls  int    // authorization_pending answers before the token
	challenge     string // the last authorize request's code_challenge
	refreshResult string // "", "invalid_grant"
	revoked       []string
	tokenCalls    int
	clientSecret  string // required on token requests when set
	redirect      string // the redirect_uri an exchange must name ("" = paste back)
}

func newFake(t *testing.T) *fakeProvider {
	f := &fakeProvider{t: t, pendingPolls: 1}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /device", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("client_id") != "good-id" {
			writeErr(w, "invalid_client")
			return
		}
		writeJSON(w, map[string]any{"device_code": "dev-1", "user_code": "ABCD-1234", "verification_uri": "https://example.com/device", "expires_in": 600, "interval": 1})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tokenCalls++
		fail := func(code string) { writeErr(w, code) }
		if r.Form.Get("client_id") != "good-id" || (f.clientSecret != "" && r.Form.Get("client_secret") != f.clientSecret) {
			fail("invalid_client")
			return
		}
		switch r.Form.Get("grant_type") {
		case "urn:ietf:params:oauth:grant-type:device_code":
			if f.pendingPolls > 0 {
				f.pendingPolls--
				fail("authorization_pending")
				return
			}
			writeJSON(w, map[string]any{"access_token": "access-device", "token_type": "Bearer", "expires_in": 3600, "refresh_token": "refresh-1", "scope": "read:user"})
		case "authorization_code":
			if r.Form.Get("code") != "the-code" {
				fail("invalid_grant")
				return
			}
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
				fail("invalid_grant") // PKCE mismatch
				return
			}
			want := f.redirect
			if want == "" {
				want = PasteBackRedirect
			}
			if r.Form.Get("redirect_uri") != want {
				fail("invalid_grant")
				return
			}
			writeJSON(w, map[string]any{"access_token": "access-code", "token_type": "Bearer", "expires_in": 3600, "refresh_token": "refresh-c"})
		case "refresh_token":
			if f.refreshResult != "" {
				fail(f.refreshResult)
				return
			}
			writeJSON(w, map[string]any{"access_token": "access-new", "token_type": "Bearer", "expires_in": 3600, "refresh_token": "refresh-rotated"})
		default:
			fail("unsupported_grant_type")
		}
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer access-") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeJSON(w, map[string]any{"email": "owner@example.com"})
	})
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.revoked = append(f.revoked, r.Form.Get("token"))
		f.mu.Unlock()
	})
	f.ts = httptest.NewServer(mux)
	t.Cleanup(f.ts.Close)
	return f
}

func writeErr(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": code})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeProvider) provider(device bool) *Provider {
	p := &Provider{
		Name: "fake", Title: "Fake",
		AuthURL: f.ts.URL + "/authorize", TokenURL: f.ts.URL + "/token",
		UserInfoURL: f.ts.URL + "/userinfo", RevokeURL: f.ts.URL + "/revoke",
		AuthStyle:     oauth2.AuthStyleInParams,
		DefaultScopes: []string{"read:user"},
		Env:           "FAKE_TOKEN",
		Probe:         true,
		account:       func(m map[string]any) string { return str(m, "email") },
	}
	if device {
		p.DeviceURL = f.ts.URL + "/device"
		p.PublicClient = true
	}
	return p
}

type env struct {
	m      *Manager
	dir    string
	agent  *agentsecrets.Store
	runner *agentsecrets.Store
}

func newEnv(t *testing.T, p *Provider) env {
	dir := t.TempDir()
	e := env{dir: dir, agent: agentsecrets.New(filepath.Join(dir, "secrets.json")), runner: agentsecrets.New(filepath.Join(dir, "state", "runner-secrets.json"))}
	e.m = New(Config{
		ConnectionsFile:   filepath.Join(dir, "state", "oauth-connections.json"),
		RunnerSecretsFile: filepath.Join(dir, "state", "runner-secrets.json"),
		AgentSecretsFile:  filepath.Join(dir, "secrets.json"),
		AgentName:         "agent-test",
		HTTPClient:        http.DefaultClient, // the fake is on loopback
		Providers:         map[string]*Provider{p.Name: p},
		Getenv:            func(string) string { return "" },
	})
	return e
}

func (e env) secret(t *testing.T, name string) string {
	t.Helper()
	list, err := e.agent.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list {
		if s.Name == name {
			return s.Value
		}
	}
	return ""
}

var owner = Grantor{Chat: "stream", UserID: "u_owner", UserName: "lei", Thread: "c_1/m_1"}

func TestDeviceFlowConnects(t *testing.T) {
	f := newFake(t)
	p := f.provider(true)
	e := newEnv(t, p)

	if got := e.m.Connect(context.Background(), p, nil, owner, func(string) {}, nil); !strings.Contains(got, "not set up") {
		t.Fatalf("before setup: %q", got)
	}
	if got := e.m.Setup(context.Background(), p, "bad-id", owner); !strings.Contains(got, "refused the client id") {
		t.Fatalf("bad id: %q", got)
	}
	if got := e.m.Setup(context.Background(), p, "good-id", owner); !strings.Contains(got, "accepted the client id for device flow") {
		t.Fatalf("good id: %q", got)
	}

	done := make(chan string, 1)
	got := e.m.Connect(context.Background(), p, nil, owner, func(s string) { done <- s }, nil)
	if !strings.Contains(got, "ABCD-1234") || !strings.Contains(got, "https://example.com/device") {
		t.Fatalf("device prompt: %q", got)
	}
	select {
	case msg := <-done:
		if !strings.Contains(msg, "Connected Fake as owner@example.com") {
			t.Fatalf("result: %q", msg)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("device flow did not finish")
	}
	if v := e.secret(t, "FAKE_TOKEN"); v != "access-device" {
		t.Fatalf("agent secret = %q", v)
	}
	rec, _ := e.m.st.get("fake")
	if rec == nil || rec.RefreshToken != "refresh-1" || rec.GrantedBy.UserID != "u_owner" || rec.Account != "owner@example.com" {
		t.Fatalf("record = %+v", rec)
	}
	if !strings.Contains(e.m.Status(), "connected as owner@example.com") || !strings.Contains(e.m.Status(), "granted by lei on stream") {
		t.Fatalf("status: %s", e.m.Status())
	}
	if h := e.m.History(p); !strings.Contains(h, "set_up") || !strings.Contains(h, "connected owner@example.com by lei on stream") {
		t.Fatalf("history: %s", h)
	}
	// The refresh token never reaches the agent.
	data, _ := os.ReadFile(filepath.Join(e.dir, "secrets.json"))
	if strings.Contains(string(data), "refresh-1") {
		t.Fatal("refresh token in the agent's secrets")
	}
	audit, _ := os.ReadFile(filepath.Join(e.dir, "state", "oauth-audit.jsonl"))
	if strings.Contains(string(audit), "access-device") || strings.Contains(string(audit), "refresh-1") {
		t.Fatal("token in the audit log")
	}
}

func setUpConfidential(t *testing.T, f *fakeProvider, e env, p *Provider) {
	t.Helper()
	f.clientSecret = "good-secret"
	if err := e.runner.Set(p.IDName(), "good-id", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.runner.Set(p.SecretName(), "good-secret", ""); err != nil {
		t.Fatal(err)
	}
}

// signIn starts a code-flow sign-in and returns its state, recording the
// challenge on the fake as the provider's authorize page would.
func signIn(t *testing.T, f *fakeProvider, e env, p *Provider, by Grantor) string {
	t.Helper()
	got := e.m.Connect(context.Background(), p, []string{"extra.scope"}, by, nil, nil)
	i := strings.Index(got, f.ts.URL+"/authorize?")
	if i < 0 {
		t.Fatalf("no sign-in link: %q", got)
	}
	link, _, _ := strings.Cut(got[i:], "\n")
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != PasteBackRedirect {
		t.Fatalf("authorize query: %v", q)
	}
	f.mu.Lock()
	f.challenge = q.Get("code_challenge")
	f.mu.Unlock()
	return q.Get("state")
}

func TestPasteBackConnects(t *testing.T) {
	f := newFake(t)
	p := f.provider(false)
	e := newEnv(t, p)
	setUpConfidential(t, f, e, p)

	state := signIn(t, f, e, p, owner)
	stranger := Grantor{Chat: "stream", UserID: "u_other"}
	if got := e.m.Complete(context.Background(), p, PasteBackRedirect+"?code=the-code&state="+state, stranger); !strings.Contains(got, "started by someone else") {
		t.Fatalf("another person: %q", got)
	}
	got := e.m.Complete(context.Background(), p, PasteBackRedirect+"?code=the-code&state="+state, owner)
	if !strings.Contains(got, "Connected Fake as owner@example.com") {
		t.Fatalf("complete: %q", got)
	}
	if v := e.secret(t, "FAKE_TOKEN"); v != "access-code" {
		t.Fatalf("agent secret = %q", v)
	}
	// A state is single-use.
	if got := e.m.Complete(context.Background(), p, PasteBackRedirect+"?code=the-code&state="+state, owner); !strings.Contains(got, "unknown or expired") {
		t.Fatalf("reuse: %q", got)
	}
	// The provider's refusal ends the sign-in.
	state = signIn(t, f, e, p, owner)
	if got := e.m.Complete(context.Background(), p, PasteBackRedirect+"?error=access_denied&state="+state, owner); !strings.Contains(got, "access_denied") {
		t.Fatalf("denied: %q", got)
	}
	if got := e.m.Complete(context.Background(), p, PasteBackRedirect+"?code=the-code&state="+state, owner); !strings.Contains(got, "unknown or expired") {
		t.Fatalf("after denial: %q", got)
	}
}

func TestProbeTellsGoodAndBadClients(t *testing.T) {
	f := newFake(t)
	p := f.provider(false)
	e := newEnv(t, p)
	f.clientSecret = "good-secret"
	if got := e.m.Setup(context.Background(), p, "good-id", owner); !strings.Contains(got, "Next, the client secret") {
		t.Fatalf("no secret yet: %q", got)
	}
	_ = e.runner.Set(p.SecretName(), "wrong", "")
	if got := e.m.Setup(context.Background(), p, "", owner); !strings.Contains(got, "refused the client id or secret") {
		t.Fatalf("wrong secret: %q", got)
	}
	_ = e.runner.Set(p.SecretName(), "good-secret", "")
	if got := e.m.Setup(context.Background(), p, "", owner); !strings.Contains(got, "accepted the client id and secret") {
		t.Fatalf("right secret: %q", got)
	}
	p.Probe = false
	if got := e.m.Setup(context.Background(), p, "", owner); !strings.Contains(got, "Saved, not verified") {
		t.Fatalf("no probe: %q", got)
	}
	p.ClientIDSuffix = ".apps.example.com"
	if got := e.m.Setup(context.Background(), p, "nope", owner); !strings.Contains(got, "ends in .apps.example.com") {
		t.Fatalf("shape: %q", got)
	}
}

func TestRefreshDue(t *testing.T) {
	f := newFake(t)
	p := f.provider(false)
	e := newEnv(t, p)
	setUpConfidential(t, f, e, p)
	state := signIn(t, f, e, p, owner)
	if got := e.m.Complete(context.Background(), p, PasteBackRedirect+"?code=the-code&state="+state, owner); !strings.Contains(got, "Connected") {
		t.Fatal(got)
	}

	// An hour left: nothing to do.
	if problems := e.m.RefreshDue(context.Background(), RefreshMargin); len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	if v := e.secret(t, "FAKE_TOKEN"); v != "access-code" {
		t.Fatalf("refreshed too early: %q", v)
	}
	// Within the margin: refreshed, and the rotated refresh token kept.
	if problems := e.m.RefreshDue(context.Background(), 2*time.Hour); len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	if v := e.secret(t, "FAKE_TOKEN"); v != "access-new" {
		t.Fatalf("after refresh: %q", v)
	}
	rec, _ := e.m.st.get("fake")
	if rec.RefreshToken != "refresh-rotated" || rec.RefreshedAt.IsZero() {
		t.Fatalf("record: %+v", rec)
	}
	// Refused: needs a sign-in, the old token stays, and it is not retried.
	f.mu.Lock()
	f.refreshResult = "invalid_grant"
	f.mu.Unlock()
	problems := e.m.RefreshDue(context.Background(), 2*time.Hour)
	if len(problems) != 1 || !strings.Contains(problems[0], "needs signing in again") {
		t.Fatalf("problems: %v", problems)
	}
	if !strings.Contains(e.m.Status(), "needs signing in again") {
		t.Fatalf("status: %s", e.m.Status())
	}
	f.mu.Lock()
	calls := f.tokenCalls
	f.mu.Unlock()
	if problems := e.m.RefreshDue(context.Background(), 2*time.Hour); len(problems) != 0 {
		t.Fatalf("retried: %v", problems)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tokenCalls != calls {
		t.Fatal("a connection that needs a sign-in was refreshed again")
	}
}

func TestConnectKeepsTheAgentsOwnSecret(t *testing.T) {
	f := newFake(t)
	p := f.provider(true)
	e := newEnv(t, p)
	_ = e.runner.Set(p.IDName(), "good-id", "")
	_ = e.agent.Set("FAKE_TOKEN", "the-agents-own", "")
	got := e.m.Connect(context.Background(), p, nil, owner, func(string) {}, nil)
	if !strings.Contains(got, "already has its own /env secret FAKE_TOKEN") {
		t.Fatalf("got %q", got)
	}
	if v := e.secret(t, "FAKE_TOKEN"); v != "the-agents-own" {
		t.Fatalf("overwritten: %q", v)
	}
}

func TestDisconnectRevokesAndRemoves(t *testing.T) {
	f := newFake(t)
	p := f.provider(false)
	e := newEnv(t, p)
	setUpConfidential(t, f, e, p)
	state := signIn(t, f, e, p, owner)
	e.m.Complete(context.Background(), p, PasteBackRedirect+"?code=the-code&state="+state, owner)

	got := e.m.Disconnect(context.Background(), p, owner)
	if !strings.Contains(got, "Disconnected Fake") || !strings.Contains(got, "revoked at Fake") {
		t.Fatalf("got %q", got)
	}
	if v := e.secret(t, "FAKE_TOKEN"); v != "" {
		t.Fatal("token still in the agent's secrets")
	}
	f.mu.Lock()
	if len(f.revoked) != 1 || f.revoked[0] != "refresh-c" {
		t.Fatalf("revoked: %v", f.revoked)
	}
	f.mu.Unlock()
	if h := e.m.History(p); !strings.Contains(h, "disconnected owner@example.com by lei on stream: revoked at Fake") {
		t.Fatalf("history: %s", h)
	}
	if got := e.m.Disconnect(context.Background(), p, owner); !strings.Contains(got, "not connected") {
		t.Fatalf("again: %q", got)
	}
}

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "140.82.112.3": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.0.0.5": false, "192.168.1.1": false, "172.16.0.1": false,
		"169.254.169.254": false, "100.98.79.90": false, "198.18.0.1": false, "0.0.0.0": false,
		"::1": false, "fd7a:115c:a1e0::1": false, "fd00:ec2::254": false, "fe80::1": false,
		"::ffff:127.0.0.1": false,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestGuardedClientRefusesLoopback(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()
	_, err := guardedClient().Get(ts.URL)
	if err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("err = %v", err)
	}
}

func TestRedirectsStayOnTheHost(t *testing.T) {
	via := []*http.Request{{URL: &url.URL{Scheme: "https", Host: "a.example.com"}}}
	if err := sameHostRedirects(&http.Request{URL: &url.URL{Scheme: "https", Host: "a.example.com"}}, via); err != nil {
		t.Fatal(err)
	}
	if err := sameHostRedirects(&http.Request{URL: &url.URL{Scheme: "https", Host: "b.example.com"}}, via); err == nil {
		t.Fatal("followed a redirect to another host")
	}
	if err := sameHostRedirects(&http.Request{URL: &url.URL{Scheme: "http", Host: "a.example.com"}}, via); err == nil {
		t.Fatal("followed a redirect to plain http")
	}
}

func TestScopesExpand(t *testing.T) {
	g, _ := Lookup("google")
	got := strings.Join(g.Scopes([]string{"gmail.readonly", "openid", "https://www.googleapis.com/auth/calendar.readonly"}), " ")
	want := "openid email https://www.googleapis.com/auth/gmail.readonly https://www.googleapis.com/auth/calendar.readonly"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// On agent-stream the sign-in's state is agent-stream's connect request and
// its redirect agent-stream's callback; the code comes back as
// "code=… state=…". When agent-stream cannot take it, paste back.
func TestConnectThroughAgentStream(t *testing.T) {
	f := newFake(t)
	p := f.provider(false)
	e := newEnv(t, p)
	setUpConfidential(t, f, e, p)
	const callback = "https://stream.example.com/v2/oauth/callback"
	e.m.cfg.StreamCallbackURL = callback
	f.redirect = callback

	var asked []string
	via := func(_ context.Context, provider, title string) (string, error) {
		asked = append(asked, provider+"/"+title)
		return "cr_test123", nil
	}
	got := e.m.Connect(context.Background(), p, nil, owner, nil, via)
	if !strings.Contains(got, "press Connect there") || len(asked) != 1 || asked[0] != "fake/Fake" {
		t.Fatalf("connect: %q asked %v", got, asked)
	}
	i := strings.Index(got, f.ts.URL+"/authorize?")
	link, _, _ := strings.Cut(got[i:], "\n")
	u, _ := url.Parse(link)
	if u.Query().Get("state") != "cr_test123" || u.Query().Get("redirect_uri") != callback {
		t.Fatalf("authorize query: %v", u.Query())
	}
	f.mu.Lock()
	f.challenge = u.Query().Get("code_challenge")
	f.mu.Unlock()
	if got := e.m.Complete(context.Background(), p, "code=the-code state=cr_test123", owner); !strings.Contains(got, "Connected Fake") {
		t.Fatalf("complete: %q", got)
	}

	// agent-stream refuses: the link falls back to paste back.
	f.redirect = ""
	failing := func(context.Context, string, string) (string, error) { return "", errors.New("no callback") }
	got = e.m.Connect(context.Background(), p, nil, owner, nil, failing)
	if !strings.Contains(got, "comes back by pasting") || !strings.Contains(got, url.QueryEscape(PasteBackRedirect)) {
		t.Fatalf("fallback: %q", got)
	}
	// Setup lists both addresses to register.
	if steps := e.m.Redirects(); len(steps) != 2 || steps[0] != callback {
		t.Fatalf("redirects: %v", steps)
	}
}
