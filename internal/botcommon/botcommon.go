// Package botcommon holds logic shared by the chat-bot integrations
// (internal/telegram, internal/stream, internal/wechat): the AgentStarter/
// Gateway interfaces each bot depends on, session-progress formatting, and
// the poll loop that watches a running agent session and reports its
// progress. Each bot still owns how it actually delivers a message to its
// platform — botcommon is deliberately transport-agnostic.
package botcommon

import (
	"context"
	"fmt"
	"strings"

	"github.com/agent-runner/agent-runner/internal/agent"
)

// AgentStarter is the interface bots use to start, poll, and steer agent
// sessions.
type AgentStarter interface {
	StartAgent(message, source, convID string) (sessionID string, err error)
	GetAgentSession(sessionID string) (*agent.Session, bool)
	// Steer injects a user message into a running session's live executor
	// session. Returns an error when the session isn't running or the
	// backend can't steer (one-shot CLIs) — callers fall back to queueing.
	Steer(sessionID, text string) error
}

// Gateway routes incoming messages through command dispatch before any
// conversation or agent logic. It is the single entry point for all messages.
type Gateway interface {
	Handle(text string, asyncSend func(string), resetConversation func()) (reply, sessionID string, handled bool)
}

// Origin is where a message came from: the chat, and the person on it.
// Commands that record who did something, or that take a secret only where
// the chat hides it, read it (/connect, /config secret OAUTH_*).
type Origin struct {
	Chat     string // "stream", "telegram", "wechat"; "" for the REST API
	UserID   string
	UserName string
	Thread   string
	// Sealed: the chat hid the message before storing or pushing it
	// (agent-stream's sealed commands).
	Sealed bool
	// ConnectRequest, on agent-stream, asks the server to take an OAuth
	// sign-in's redirect for this thread and person and send the code back
	// sealed (/connect); it returns the OAuth state. nil elsewhere.
	ConnectRequest func(ctx context.Context, provider, title string) (state string, err error)
}

// OriginGateway is a Gateway that also takes the message's Origin.
type OriginGateway interface {
	HandleFrom(o Origin, text string, asyncSend func(string), resetConversation func()) (reply, sessionID string, handled bool)
}

// HandleFrom routes text through g with its origin when g takes one.
func HandleFrom(g Gateway, o Origin, text string, asyncSend func(string), resetConversation func()) (reply, sessionID string, handled bool) {
	if og, ok := g.(OriginGateway); ok {
		return og.HandleFrom(o, text, asyncSend, resetConversation)
	}
	return g.Handle(text, asyncSend, resetConversation)
}

// IsConfirmation reports whether text is a positive confirmation.
func IsConfirmation(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "yes", "y", "ok", "sure", "proceed", "go", "do it", "confirm", "yep", "yeah":
		return true
	}
	return false
}

// IsDenial reports whether text is a negative response.
func IsDenial(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "no", "n", "nope", "cancel", "stop", "nah", "nevermind", "never mind":
		return true
	}
	return false
}

// FormatStatusLine returns the "Session completed/failed" line — the part of
// the final-result message that's identical across all three chat bots.
// Callers build the rest of the message around this (output-file counts,
// a preview of the last iteration's output, etc.) and append
// FormatWarningsSuffix last, since each bot places its own extras between
// the status line and the warnings line.
func FormatStatusLine(session *agent.Session) string {
	var sb strings.Builder
	switch session.Status {
	case agent.SessionStatusCompleted:
		fmt.Fprintf(&sb, "Session completed — %d iterations in %ds", len(session.Iterations), session.ElapsedSeconds)
		if n := len(session.Iterations); n > 0 && session.Iterations[n-1].Error != "" {
			fmt.Fprintf(&sb, " (the last step failed: %s)", session.Iterations[n-1].Error)
		}
	case agent.SessionStatusStopped:
		fmt.Fprintf(&sb, "Session stopped — %d iterations in %ds", len(session.Iterations), session.ElapsedSeconds)
		if session.Error != "" {
			fmt.Fprintf(&sb, " (%s)", session.Error)
		}
	default:
		fmt.Fprintf(&sb, "Session failed")
		if session.Error != "" {
			fmt.Fprintf(&sb, " — %s", session.Error)
		}
	}
	return sb.String()
}

// FormatWarningsSuffix returns "\n\n⚠ <warnings>" joined by "; ", or "" if
// the session has no warnings. Identical across all three chat bots.
//
// The session's notes (agent.Session.AddNote) come first, a line each.
func FormatWarningsSuffix(session *agent.Session) string {
	var out string
	for _, n := range session.Notes {
		out += "\n\n" + n
	}
	if len(session.Warnings) == 0 {
		return out
	}
	return out + fmt.Sprintf("\n\n⚠ %s", strings.Join(session.Warnings, "; "))
}

// maxIterationOutputChars caps the per-iteration output preview, matching
// the limit telegram/wechat have always used.
const maxIterationOutputChars = 3000

// FormatIterationCore formats a single iteration result. markdownCommit
// wraps the commit hash in backticks (telegram, which renders Markdown);
// wechat has no Markdown rendering and passes false.
func FormatIterationCore(iter agent.IterationResult, markdownCommit bool) string {
	var sb strings.Builder
	switch iter.Status {
	case agent.IterationStatusSuccess:
		fmt.Fprintf(&sb, "Iteration %d: completed", iter.Iteration)
		if iter.Commit != "" {
			if markdownCommit {
				fmt.Fprintf(&sb, " (commit `%s`)", iter.Commit)
			} else {
				fmt.Fprintf(&sb, " (commit %s)", iter.Commit)
			}
		}
	case agent.IterationStatusNoChanges:
		fmt.Fprintf(&sb, "Iteration %d: no changes", iter.Iteration)
	case agent.IterationStatusValidation:
		fmt.Fprintf(&sb, "Iteration %d: validation failed — %s", iter.Iteration, iter.Error)
	case agent.IterationStatusError:
		fmt.Fprintf(&sb, "Iteration %d: error — %s", iter.Iteration, iter.Error)
	default:
		fmt.Fprintf(&sb, "Iteration %d: %s", iter.Iteration, iter.Status)
	}
	if iter.Output != "" {
		output := iter.Output
		if len(output) > maxIterationOutputChars {
			output = output[:maxIterationOutputChars] + "\n... (truncated)"
		}
		fmt.Fprintf(&sb, "\n\n%s", output)
	}
	return sb.String()
}

// LastOutput is the agent's latest answer: the last iteration's output, or,
// when that one ended without any (a timeout, a crash), the most recent
// earlier one.
func LastOutput(session *agent.Session) string {
	for i := len(session.Iterations) - 1; i >= 0; i-- {
		if out := strings.TrimSpace(session.Iterations[i].Output); out != "" {
			return session.Iterations[i].Output
		}
	}
	return ""
}
