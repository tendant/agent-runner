package oauthconn

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Grantor is who granted or revoked a connection: the owner or an admin,
// on a chat.
type Grantor struct {
	Chat     string `json:"chat"` // stream, telegram, wechat, api
	UserID   string `json:"user_id,omitempty"`
	UserName string `json:"user_name,omitempty"`
	Thread   string `json:"thread,omitempty"`
}

func (g Grantor) String() string {
	who := g.UserName
	if who == "" {
		who = g.UserID
	}
	if who == "" {
		who = "someone"
	}
	if g.Chat != "" {
		return who + " on " + g.Chat
	}
	return who
}

// Record is one connection: the agent's, with who granted it. The refresh
// token lives here, in agent-runner's state, never in the agent's secrets.
type Record struct {
	Provider      string    `json:"provider"`
	Account       string    `json:"account,omitempty"`
	ClientID      string    `json:"client_id"`
	Env           string    `json:"env"`
	Scopes        []string  `json:"scopes,omitempty"`         // requested
	GrantedScopes []string  `json:"granted_scopes,omitempty"` // as the provider reported
	RefreshToken  string    `json:"refresh_token,omitempty"`
	Expiry        time.Time `json:"expiry,omitzero"`
	GrantedBy     Grantor   `json:"granted_by"`
	GrantedAt     time.Time `json:"granted_at"`
	RefreshedAt   time.Time `json:"refreshed_at,omitzero"`
	// NeedsSignIn is set when a refresh was refused: the owner must
	// /connect again.
	NeedsSignIn string `json:"needs_sign_in,omitempty"`
}

// Event is one line of the audit log. Never a token value.
type Event struct {
	Time     time.Time `json:"time"`
	Provider string    `json:"provider"`
	Event    string    `json:"event"` // set_up, connected, refreshed, refresh_failed, disconnected, revoke_failed
	Account  string    `json:"account,omitempty"`
	Scopes   []string  `json:"scopes,omitempty"`
	By       *Grantor  `json:"by,omitempty"`
	Detail   string    `json:"detail,omitempty"`
}

// store is STATE_ROOT/oauth-connections.json and its audit log, beside it.
// Changes take an flock on <file>.lock, so runner processes on the same
// state (the subprocess backend) refresh one at a time.
type store struct {
	path string
	mu   sync.Mutex
}

func (s *store) auditPath() string {
	return filepath.Join(filepath.Dir(s.path), "oauth-audit.jsonl")
}

// lock takes the in-process and cross-process lock and returns its release.
func (s *store) lock() func() {
	s.mu.Lock()
	f, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			f.Close()
		}
	}
	if err != nil {
		return s.mu.Unlock
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		s.mu.Unlock()
	}
}

// read returns the connections by provider. Hold the lock.
func (s *store) read() (map[string]*Record, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]*Record{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]*Record{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	return m, nil
}

// write replaces the file atomically, 0600. Hold the lock.
func (s *store) write(m map[string]*Record) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".oauth-connections.tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		os.Remove(tmp.Name()) //nolint:errcheck
		return err
	}
	tmp.Close()
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		os.Remove(tmp.Name()) //nolint:errcheck
		return err
	}
	return nil
}

// get returns one connection, or nil.
func (s *store) get(provider string) (*Record, error) {
	defer s.lock()()
	m, err := s.read()
	if err != nil {
		return nil, err
	}
	return m[provider], nil
}

// all returns every connection.
func (s *store) all() (map[string]*Record, error) {
	defer s.lock()()
	return s.read()
}

// audit appends e to the audit log. A failure is returned, not fatal to
// the change it records.
func (s *store) audit(e Event) error {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(s.auditPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// history returns provider's last n audit events, oldest first.
func (s *store) history(provider string, n int) ([]Event, error) {
	data, err := os.ReadFile(s.auditPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Event
	for _, line := range splitLines(data) {
		var e Event
		if json.Unmarshal(line, &e) == nil && e.Provider == provider {
			out = append(out, e)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out, nil
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			if i > start {
				out = append(out, b[start:i])
			}
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, b[start:])
	}
	return out
}
