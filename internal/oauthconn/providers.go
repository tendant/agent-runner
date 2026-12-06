// Package oauthconn connects the agent to third-party services with OAuth
// (CONNECT_DESIGN.md): the agent's owner signs in once, from chat, and the
// agent gets the access token as an ordinary /env secret, which agent-runner
// keeps fresh. agent-runner opens no port: a sign-in comes back by device
// flow or by the owner pasting the redirect URL into chat.
package oauthconn

import (
	"fmt"
	"sort"
	"strings"

	"golang.org/x/oauth2"
)

// PasteBackRedirect is the redirect address registered for the paste-back
// way: a page that never loads, whose URL holds the code.
const PasteBackRedirect = "https://localhost/oauth/callback"

// Provider is one service agent-runner can connect to.
type Provider struct {
	Name  string // as typed: /connect google
	Title string // as shown: Google

	AuthURL     string
	TokenURL    string
	DeviceURL   string // device authorization endpoint; "" when the provider has none
	RevokeURL   string // RFC 7009 revocation; "" when there is none
	UserInfoURL string // who signed in
	AuthStyle   oauth2.AuthStyle

	// DefaultScopes are requested on every connection; /connect may add
	// more. ScopePrefix turns a short scope ("gmail.readonly") into the
	// provider's full name.
	DefaultScopes []string
	ScopePrefix   string
	// ExtraAuthParams go on the authorize URL (Google's offline access).
	ExtraAuthParams map[string]string

	// Env is the name the agent gets the access token under.
	Env string

	// PublicClient: the provider lets a registered app sign in by device
	// flow with its client id alone, no secret (GitHub, Microsoft).
	PublicClient bool
	// ClientIDSuffix is the shape every client id of the provider has.
	ClientIDSuffix string
	// Probe: the provider says whether a client is valid when sent a
	// deliberately invalid code (invalid_grant vs invalid_client).
	Probe bool

	// Setup is the owner's steps to register an app, with {agent} and
	// {redirects} filled in.
	Setup string

	// account names the signed-in account from the user-info response.
	account func(map[string]any) string
}

// DeviceFlow reports whether a connection uses device flow: the provider
// has it and needs no client secret for it.
func (p *Provider) DeviceFlow() bool { return p.DeviceURL != "" && p.PublicClient }

// SecretName and IDName are where the app's client credentials live:
// agent-runner's own secrets (/config secret), else its environment.
func (p *Provider) IDName() string     { return "OAUTH_" + strings.ToUpper(p.Name) + "_CLIENT_ID" }
func (p *Provider) SecretName() string { return "OAUTH_" + strings.ToUpper(p.Name) + "_CLIENT_SECRET" }

// Scopes returns the default scopes plus extra, expanded and de-duplicated.
func (p *Provider) Scopes(extra []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string{}, p.DefaultScopes...), extra...) {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if p.ScopePrefix != "" && !strings.Contains(s, "/") && !strings.Contains(s, ":") &&
			s != "openid" && s != "email" && s != "profile" {
			s = p.ScopePrefix + s
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

var builtins = map[string]*Provider{
	"github": {
		Name:          "github",
		Title:         "GitHub",
		AuthURL:       "https://github.com/login/oauth/authorize",
		TokenURL:      "https://github.com/login/oauth/access_token",
		DeviceURL:     "https://github.com/login/device/code",
		UserInfoURL:   "https://api.github.com/user",
		AuthStyle:     oauth2.AuthStyleInParams,
		DefaultScopes: []string{"read:user"},
		Env:           "GITHUB_TOKEN",
		PublicClient:  true,
		account:       func(m map[string]any) string { return str(m, "login", "email") },
		Setup: `Set up GitHub for {agent} (once, about 2 minutes):
1. https://github.com/settings/applications/new  (or your organization's Settings → Developer settings → OAuth Apps)
   Application name: {agent}
   Homepage URL: any, e.g. https://github.com
   Authorization callback URL: {redirect}
2. Tick "Enable Device Flow", then Register application.
3. Reply here with the Client ID (it is not a secret; no client secret is needed):
     /connect setup github <client id>`,
	},
	"microsoft": {
		Name:          "microsoft",
		Title:         "Microsoft",
		AuthURL:       "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
		TokenURL:      "https://login.microsoftonline.com/common/oauth2/v2.0/token",
		DeviceURL:     "https://login.microsoftonline.com/common/oauth2/v2.0/devicecode",
		UserInfoURL:   "https://graph.microsoft.com/v1.0/me",
		AuthStyle:     oauth2.AuthStyleInParams,
		DefaultScopes: []string{"offline_access", "User.Read"},
		Env:           "MICROSOFT_GRAPH_TOKEN",
		PublicClient:  true,
		account:       func(m map[string]any) string { return str(m, "userPrincipalName", "mail") },
		Setup: `Set up Microsoft for {agent} (once, about 3 minutes):
1. https://entra.microsoft.com → App registrations → New registration
   Name: {agent}
   Supported account types: the ones the agent should sign in with
   Redirect URI: Public client/native (mobile & desktop), {redirect}
2. In the app: Authentication → Advanced settings → Allow public client flows: Yes → Save.
3. API permissions: add the Microsoft Graph delegated permissions the agent needs (User.Read is there).
4. Reply here with the Application (client) ID (it is not a secret; no client secret is needed):
     /connect setup microsoft <client id>`,
	},
	"google": {
		Name:          "google",
		Title:         "Google",
		AuthURL:       "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:      "https://oauth2.googleapis.com/token",
		RevokeURL:     "https://oauth2.googleapis.com/revoke",
		UserInfoURL:   "https://openidconnect.googleapis.com/v1/userinfo",
		AuthStyle:     oauth2.AuthStyleInParams,
		DefaultScopes: []string{"openid", "email"},
		ScopePrefix:   "https://www.googleapis.com/auth/",
		ExtraAuthParams: map[string]string{
			"access_type": "offline", // a refresh token
			"prompt":      "consent", // and again on a second sign-in
		},
		Env:            "GOOGLE_OAUTH_TOKEN",
		ClientIDSuffix: ".apps.googleusercontent.com",
		Probe:          true,
		account:        func(m map[string]any) string { return str(m, "email", "sub") },
		Setup: `Set up Google for {agent} (once, about 5 minutes):
1. https://console.cloud.google.com/apis/credentials → Create credentials → OAuth client ID
   Application type: Web application. Name: {agent}
   Authorized redirect URIs (each of these):
     {redirects}
2. APIs & Services → Library: enable the APIs the agent needs (Gmail API, Google Calendar API, ...).
3. OAuth consent screen: publish the app (Internal for a Workspace domain). While it is in
   Testing, Google ends every sign-in after 7 days.
4. Reply here, on agent-stream (the secret is accepted only where the chat hides it):
     /connect setup google <client id>
     /config secret OAUTH_GOOGLE_CLIENT_SECRET <client secret>
   Then /connect google gmail.readonly calendar.readonly (the scopes the agent needs).`,
	},
}

// Lookup returns the built-in provider named name (case-insensitive).
func Lookup(name string) (*Provider, bool) {
	p, ok := builtins[strings.ToLower(strings.TrimSpace(name))]
	return p, ok
}

// Providers lists the built-in providers by name.
func Providers() []*Provider {
	out := make([]*Provider, 0, len(builtins))
	for _, p := range builtins {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// SetupText is p's setup steps for the agent named agent. {redirect} is the
// paste-back address (for providers that sign in by device flow and take one
// callback URL); {redirects} lists every address to register, one a line.
func (p *Provider) SetupText(agent string, redirects []string) string {
	r := strings.NewReplacer("{agent}", agent, "{redirect}", PasteBackRedirect,
		"{redirects}", strings.Join(redirects, "\n     "))
	return r.Replace(p.Setup)
}

// CheckClientID checks a client id's shape locally.
func (p *Provider) CheckClientID(id string) error {
	switch {
	case id == "":
		return fmt.Errorf("the client id is empty")
	case strings.ContainsAny(id, " \t\r\n"):
		return fmt.Errorf("a client id has no spaces")
	case len(id) > 256:
		return fmt.Errorf("that is too long for a client id")
	case p.ClientIDSuffix != "" && !strings.HasSuffix(id, p.ClientIDSuffix):
		return fmt.Errorf("a %s client id ends in %s", p.Title, p.ClientIDSuffix)
	}
	return nil
}

func (p *Provider) config(clientID, clientSecret string, scopes []string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:       p.AuthURL,
			TokenURL:      p.TokenURL,
			DeviceAuthURL: p.DeviceURL,
			AuthStyle:     p.AuthStyle,
		},
		RedirectURL: PasteBackRedirect,
		Scopes:      scopes,
	}
}
