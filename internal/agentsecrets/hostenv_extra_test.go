package agentsecrets

import (
	"strings"
	"testing"
)

func TestExtraRunnerCredentials(t *testing.T) {
	t.Cleanup(func() { SetExtraRunnerCredentials(nil) })
	t.Setenv("GITEA_ADMIN", "value-of-the-admin-credential")
	env := []string{"GITEA_ADMIN=value-of-the-admin-credential", "HOME=/h"}
	if got := HostAgentEnv(env); len(got) != 2 {
		t.Fatalf("before: %v", got)
	}
	SetExtraRunnerCredentials([]string{"GITEA_ADMIN"})
	if got := HostAgentEnv(env); len(got) != 1 || got[0] != "HOME=/h" {
		t.Fatalf("after: %v", got)
	}
	r := NewRedactor(nil)
	if out := r.Redact("token value-of-the-admin-credential here"); strings.Contains(out, "value-of") {
		t.Fatalf("not redacted: %s", out)
	}
}
