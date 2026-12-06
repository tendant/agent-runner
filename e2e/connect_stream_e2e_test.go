package e2e

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// /connect on agent-stream (CONNECT_DESIGN.md step 2): the sign-in link
// names agent-stream's callback and a connect request as its state; the
// provider's redirect lands on agent-stream; the person who asked presses
// Connect; and the code reaches agent-runner sealed, which then exchanges
// it. The exchange goes to the real Google with a made-up client, so it is
// refused (or unreachable offline); either way agent-runner answers the
// sealed message, which is what this checks. The code is in no log and no
// stored message.
func TestE2E_ConnectOverAgentStream(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is needed for the fake claude CLI")
	}
	mockBin := t.TempDir()
	mock, _ := filepath.Abs("testdata/mock-claude-tasks.py")
	if err := os.Symlink(mock, filepath.Join(mockBin, "claude")); err != nil {
		t.Fatal(err)
	}
	st := startTaskStack(t, mockBin,
		"OAUTH_GOOGLE_CLIENT_ID=1-e2e.apps.googleusercontent.com",
		"OAUTH_GOOGLE_CLIENT_SECRET=e2e-not-a-real-secret")

	thread := st.newThread("/connect google")
	waitBotMessage(t, st.human, thread, "press Connect there", st.logs)
	reply := botMessageContaining(t, st.human, thread, "press Connect there")
	i := strings.Index(reply, "https://accounts.google.com/")
	if i < 0 {
		t.Fatalf("no sign-in link: %q", reply)
	}
	link, _, _ := strings.Cut(reply[i:], "\n")
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		t.Fatal(err)
	}
	state, redirect := u.Query().Get("state"), u.Query().Get("redirect_uri")
	if !strings.HasPrefix(state, "cr_") || redirect != st.human.base+"/v2/oauth/callback" {
		t.Fatalf("state %q redirect %q", state, redirect)
	}

	// The provider sends the browser back.
	const code = "4/0E2E-one-time-code"
	resp, err := http.Get(redirect + "?code=" + url.QueryEscape(code) + "&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(page), "Connect <strong>Google</strong> to <strong>runner</strong>") {
		t.Fatalf("callback page: %d %s", resp.StatusCode, page)
	}
	// The person presses Connect, signed in (the session token is the cookie).
	form := url.Values{"state": {state}, "code": {code}}
	req, _ := http.NewRequest("POST", st.human.base+"/v2/oauth/connect", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", st.human.base)
	req.AddCookie(&http.Cookie{Name: "as_session", Value: st.human.token})
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	page, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(page), "Sent to runner") {
		t.Fatalf("connect: %d %s", resp.StatusCode, page)
	}

	// agent-runner read the sealed code and tried the exchange.
	waitFor(t, 60*time.Second, "agent-runner to answer the sealed code", st.logs, func() bool {
		for _, m := range st.human.botMessages(thread) {
			if strings.Contains(m, "Google refused the sign-in") || strings.Contains(m, "Connected Google") {
				return true
			}
		}
		return false
	})
	var msgs []streamMessage
	st.human.do("GET", "/v2/threads/"+thread+"/messages", nil, &msgs)
	sealedSeen := false
	for _, m := range msgs {
		if strings.Contains(m.Content, code) {
			t.Fatalf("the thread shows the code: %q", m.Content)
		}
		if m.Content == "/connect google code=••••••" {
			sealedSeen = true
		}
	}
	if !sealedSeen {
		t.Errorf("no sealed /connect message in the thread: %+v", msgs)
	}
	runnerLog, _ := os.ReadFile(filepath.Join(st.base, "agent-runner.log"))
	streamLog, _ := os.ReadFile(filepath.Join(st.base, "agent-stream.log"))
	if strings.Contains(string(runnerLog), code) || strings.Contains(string(streamLog), code) {
		t.Fatal("a server log contains the code")
	}
}
