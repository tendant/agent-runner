package config

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resetAutoBind(t *testing.T) {
	autoBindMu.Lock()
	autoBindDone = map[string]string{}
	autoBindMu.Unlock()
	t.Cleanup(func() {
		autoBindMu.Lock()
		autoBindDone = map[string]string{}
		autoBindMu.Unlock()
	})
}

func TestAutoBindPicksAndRemembers(t *testing.T) {
	resetAutoBind(t)
	state := t.TempDir()
	addr, err := resolveAutoBind("auto", state)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("addr = %s", addr)
	}
	b, _ := os.ReadFile(filepath.Join(state, autoBindFile))
	if strings.TrimSpace(string(b)) != addr {
		t.Fatalf("remembered %q, picked %s", b, addr)
	}
	// Same process: same address even while it is in use (a reload).
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if again, _ := resolveAutoBind("auto", state); again != addr {
		t.Fatalf("reload moved %s -> %s", addr, again)
	}
	// Next start: the remembered port is reused when free, skipped when taken.
	resetAutoBind(t)
	next, err := resolveAutoBind("auto", state)
	if err != nil || next == addr {
		t.Fatalf("taken port reused: %s, %v", next, err)
	}
	ln.Close()
	os.WriteFile(filepath.Join(state, autoBindFile), []byte(addr+"\n"), 0o600)
	resetAutoBind(t)
	if back, _ := resolveAutoBind("auto", state); back != addr {
		t.Fatalf("free remembered port not reused: %s want %s", back, addr)
	}
}

func TestAutoBindHost(t *testing.T) {
	resetAutoBind(t)
	if !isAutoBind("auto") || !isAutoBind("0.0.0.0:auto") || isAutoBind("127.0.0.1:8080") {
		t.Fatal("isAutoBind")
	}
	addr, err := resolveAutoBind("localhost:auto", t.TempDir())
	if err != nil || !strings.HasPrefix(addr, "localhost:") {
		t.Fatalf("= %s, %v", addr, err)
	}
}

// Unset, BIND is auto.
func TestBindDefault(t *testing.T) {
	resetAutoBind(t)
	dir := t.TempDir()
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	os.Chdir(dir)
	t.Setenv("BIND", "")
	t.Setenv("DATA_DIR", dir)
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfg.API.Bind, "127.0.0.1:") || isAutoBind(cfg.API.Bind) {
		t.Fatalf("default bind = %s", cfg.API.Bind)
	}
	t.Setenv("BIND", "127.0.0.1:9191")
	if cfg, err = LoadFromEnv(); err != nil || cfg.API.Bind != "127.0.0.1:9191" {
		t.Fatalf("BIND: %v, %v", cfg, err)
	}
}
