package config

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// BIND=auto (or host:auto), the default, picks a free port, so a new
// agent needs no port chosen by hand. The port is remembered in
// STATE_ROOT/api-bind (agent-cli reads it to find the API) and tried first at the next start, so the address stays the same across
// restarts while it is free. /config shows the address in use.
const (
	autoPortFirst = 23400
	autoPortLast  = 23599
	autoBindFile  = "api-bind"
)

var (
	autoBindMu   sync.Mutex
	autoBindDone = map[string]string{} // BIND value -> address, once per process
)

// isAutoBind reports whether bind asks for a port to be picked.
func isAutoBind(bind string) bool {
	return bind == "auto" || strings.HasSuffix(bind, ":auto")
}

// resolveAutoBind turns an auto bind into host:port. It resolves once per
// process: a reload must not move the listener's own address.
func resolveAutoBind(bind, stateRoot string) (string, error) {
	autoBindMu.Lock()
	defer autoBindMu.Unlock()
	if addr, ok := autoBindDone[bind]; ok {
		return addr, nil
	}
	host := "127.0.0.1"
	if bind != "auto" {
		host = strings.TrimSuffix(bind, ":auto")
	}
	file := filepath.Join(stateRoot, autoBindFile)
	if b, err := os.ReadFile(file); err == nil {
		prev := strings.TrimSpace(string(b))
		if h, _, err := net.SplitHostPort(prev); err == nil && h == host && portFree(prev) {
			autoBindDone[bind] = prev
			return prev, nil
		}
	}
	for p := autoPortFirst; p <= autoPortLast; p++ {
		addr := net.JoinHostPort(host, strconv.Itoa(p))
		if !portFree(addr) {
			continue
		}
		if err := os.MkdirAll(stateRoot, 0o700); err == nil {
			if err := os.WriteFile(file, []byte(addr+"\n"), 0o600); err != nil {
				slog.Warn("config: could not remember the picked API port", "file", file, "error", err)
			}
		}
		autoBindDone[bind] = addr
		slog.Info("config: BIND=auto picked a port", "addr", addr)
		return addr, nil
	}
	return "", fmt.Errorf("BIND=%s: no free port on %s between %d and %d", bind, host, autoPortFirst, autoPortLast)
}

func portFree(addr string) bool {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	ln.Close()
	return true
}
