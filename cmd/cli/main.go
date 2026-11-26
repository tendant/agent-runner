package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"golang.org/x/term"
)

func main() {
	envFile := flag.String("env", ".env", "env file to load (e.g. .env.video)")
	flag.Parse()

	_ = godotenv.Load(*envFile)

	bind := apiAddr()
	baseURL := "http://" + bind
	apiKey := os.Getenv("API_KEY")

	if checkServer(baseURL, apiKey) {
		fmt.Printf("agent-cli connected to %s (env: %s)\n", baseURL, *envFile)
	} else {
		fmt.Printf("agent-cli targeting %s (env: %s) — server not reachable\n", baseURL, *envFile)
	}
	repl(baseURL, apiKey)
}

// checkServer pings /health and returns true if the server is up.
func checkServer(baseURL, apiKey string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := apiRequest(ctx, http.MethodGet, baseURL+"/health", apiKey, nil)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func repl(baseURL, apiKey string) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		replPipe(baseURL, apiKey)
		return
	}

	state, err := term.MakeRaw(fd)
	if err != nil {
		replPipe(baseURL, apiKey)
		return
	}
	defer term.Restore(fd, state)
	fmt.Print("\x1b[?2004h")
	defer fmt.Print("\x1b[?2004l")

	in := bufio.NewReader(os.Stdin)

	for {
		msg, ok := readMessage(in)
		if !ok {
			fmt.Print("\r\n")
			return
		}
		if msg == "" {
			continue
		}
		if msg == "/quit" {
			fmt.Print("\r\n")
			return
		}

		// Switch to cooked mode so agent output renders normally.
		term.Restore(fd, state)
		fmt.Print("\r\n")

		ctx, cancel := context.WithCancel(context.Background())
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt)
		go func() {
			select {
			case <-sigCh:
				cancel()
			case <-ctx.Done():
			}
		}()

		pollErr := startAndPoll(ctx, baseURL, apiKey, msg)
		cancel()
		signal.Stop(sigCh)

		if pollErr != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", pollErr)
		}
		fmt.Println()

		// Re-enter raw mode for next input.
		state, _ = term.MakeRaw(fd)
		fmt.Print("\x1b[?2004h")
	}
}

// replPipe handles non-terminal stdin (pipes, scripts): one line = one message.
func replPipe(baseURL, apiKey string) {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		msg := strings.TrimSpace(scanner.Text())
		if msg == "" || msg == "/quit" {
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		if err := startAndPoll(ctx, baseURL, apiKey, msg); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
		}
		cancel()
		fmt.Println()
	}
}

// readMessage reads one message in raw mode with controlled echo.
// Typed characters are echoed. Paste markers are replaced with [ … ].
// Returns ("", false) on EOF or Ctrl+D.
func readMessage(r *bufio.Reader) (string, bool) {
	fmt.Print("> ")
	var line []byte  // current typed line
	var acc []string // lines from previous paste blocks

	for {
		b, err := r.ReadByte()
		if err != nil {
			return "", false
		}
		switch {
		case b == '\r': // Enter — send
			if len(line) > 0 {
				acc = append(acc, string(line))
			}
			return strings.TrimSpace(strings.Join(acc, "\n")), true

		case b == '\x7f' || b == '\b': // Backspace
			if len(line) > 0 {
				line = line[:len(line)-1]
				fmt.Print("\b \b")
			}

		case b == '\x03': // Ctrl+C — clear current input
			line = nil
			acc = nil
			fmt.Print("^C\r\n> ")

		case b == '\x04': // Ctrl+D — quit
			return "", false

		case b == '\x1b': // Escape sequence
			if seq := readEscSeq(r); seq == "[200~" {
				line = collectPaste(r, line, &acc)
			}
			// Other sequences (arrow keys etc.) are ignored.

		case b >= 0x20: // Printable character
			line = append(line, b)
			fmt.Printf("%c", b)
		}
	}
}

// collectPaste reads a bracketed paste block, appends completed lines to acc,
// and returns the remainder as the new current line.
// readUntilPasteEnd echoes content as it arrives, so this function only
// builds the message data structures.
func collectPaste(r *bufio.Reader, line []byte, acc *[]string) []byte {
	if len(line) > 0 {
		*acc = append(*acc, string(line))
	}

	paste, _ := readUntilPasteEnd(r)

	lines := strings.Split(strings.TrimRight(paste, "\r\n"), "\n")
	for i, l := range lines {
		l = strings.TrimRight(l, "\r")
		if i < len(lines)-1 {
			*acc = append(*acc, l)
		} else {
			return []byte(l)
		}
	}
	return nil
}

// readEscSeq reads the bytes of an escape sequence after the leading \x1b.
// '[' is the CSI introducer and is not a final byte; all other bytes in
// 0x40–0x7E terminate the sequence.
func readEscSeq(r *bufio.Reader) string {
	var seq []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			break
		}
		seq = append(seq, b)
		if b >= 0x40 && b <= 0x7E && b != '[' {
			break
		}
	}
	return string(seq)
}

// readUntilPasteEnd reads bytes until the paste-end marker \x1b[201~,
// echoing printable content to the terminal as it arrives.
func readUntilPasteEnd(r *bufio.Reader) (string, error) {
	var buf []byte
	prevCR := false
	for {
		b, err := r.ReadByte()
		if err != nil {
			return string(buf), err
		}
		if b == '\x1b' {
			// Peek ahead to detect the paste-end marker without consuming it.
			peek, _ := r.Peek(5)
			if len(peek) == 5 && bytes.Equal(peek, []byte("[201~")) {
				r.Discard(5)
				return string(buf), nil
			}
			// ESC in paste body — store but don't echo.
			buf = append(buf, b)
			prevCR = false
			continue
		}
		buf = append(buf, b)
		switch {
		case b == '\r':
			prevCR = true
			fmt.Print("\r\n")
		case b == '\n':
			if !prevCR {
				fmt.Print("\r\n")
			}
			prevCR = false
		case b >= 0x20:
			prevCR = false
			fmt.Printf("%c", b)
		default:
			prevCR = false
		}
	}
}

type startResponse struct {
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	Error     string `json:"error"`
	Message   string `json:"message,omitempty"` // confirmation from commander (e.g. "ok wrote prompt.md")
}

type iterationStartEvent struct {
	Iteration      int `json:"iteration"`
	CompletedSteps int `json:"completed_steps"`
	TotalSteps     int `json:"total_steps"`
}

type iterationDoneEvent struct {
	Iteration       int    `json:"iteration"`
	Status          string `json:"status"`
	Output          string `json:"output"`
	DurationSeconds int    `json:"duration_seconds"`
}

type doneEvent struct {
	Status               string  `json:"status"`
	SuccessfulIterations int     `json:"successful_iterations"`
	ElapsedSeconds       float64 `json:"elapsed_seconds"`
	Error                string  `json:"error"`
	Output               string  `json:"output"`
}

func startAndPoll(ctx context.Context, baseURL, apiKey, message string) error {
	// Start session
	body := fmt.Sprintf(`{"message":%s}`, jsonString(message))
	resp, err := apiRequest(ctx, http.MethodPost, baseURL+"/agent", apiKey, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("POST /agent: %w", err)
	}
	defer resp.Body.Close()

	// Auth commands return 200 text/event-stream — read the SSE inline.
	if resp.Header.Get("Content-Type") == "text/event-stream" {
		return readSSEStream(resp.Body)
	}

	// Commander commands return 200 OK with a reply directly — no streaming needed.
	if resp.StatusCode == http.StatusOK {
		var result struct {
			Reply string `json:"reply"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return fmt.Errorf("decode reply: %w", err)
		}
		fmt.Println(result.Reply)
		return nil
	}

	var start startResponse
	if err := json.NewDecoder(resp.Body).Decode(&start); err != nil {
		return fmt.Errorf("decode start response: %w", err)
	}
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("POST /agent returned %d: %s", resp.StatusCode, start.Error)
	}

	if start.Message != "" {
		fmt.Println(start.Message)
	}
	sid := start.SessionID
	fmt.Printf("[queued] session %s\n", sid)

	return streamSession(ctx, baseURL, apiKey, sid)
}

// streamSession connects to GET /agent/{id}/stream and renders events to stdout.
func streamSession(ctx context.Context, baseURL, apiKey, sessionID string) error {
	// Not derived from ctx: on Ctrl+C the stream stays open to show the
	// session stopping (the done event), cut after stopGrace at the latest.
	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet,
		baseURL+"/agent/"+sessionID+"/stream", nil)
	if err != nil {
		return err
	}
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}

	// Long-lived connection — no timeout on the client transport
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("GET /agent/%s/stream: %w", sessionID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("stream returned %d", resp.StatusCode)
	}

	// Handle Ctrl+C: send stop signal then keep reading until done event.
	// finished keeps the normal end of a session (the caller cancels ctx
	// after we return) from being taken for a Ctrl+C.
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-finished:
			return
		case <-ctx.Done():
		}
		select {
		case <-finished: // both ready: the session ended on its own
			return
		default:
		}
		fmt.Println("\n[stopping] sending stop signal...")
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		stopResp, stopErr := apiRequest(stopCtx, http.MethodPost,
			baseURL+"/agent/"+sessionID+"/stop", apiKey, nil)
		if stopErr == nil {
			stopResp.Body.Close()
		}
		select {
		case <-finished:
		case <-time.After(stopGrace):
			cancel()
		}
	}()

	return readSSEStream(resp.Body)
}

// stopGrace is how long the stream stays open after a stop request.
var stopGrace = 10 * time.Second

// readSSEStream reads an SSE stream from r until a done event or EOF.
func readSSEStream(r io.Reader) error {
	scanner := bufio.NewScanner(r)
	var eventType, dataLine string

	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			eventType = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			dataLine = strings.TrimPrefix(line, "data: ")
		case line == "":
			if eventType == "" {
				continue
			}
			done := handleSSEEvent(eventType, dataLine)
			eventType, dataLine = "", ""
			if done {
				return nil
			}
		}
		// ":" prefix = heartbeat comment — ignore
	}
	return scanner.Err()
}

// handleSSEEvent prints progress for known events. Returns true when the session is done.
func handleSSEEvent(eventType, data string) (done bool) {
	switch eventType {
	case "output":
		var e struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			fmt.Println(data) // fall back to raw data
		} else {
			fmt.Println(e.Text)
		}
	case "iteration_start":
		var e iterationStartEvent
		if err := json.Unmarshal([]byte(data), &e); err == nil {
			if e.TotalSteps > 0 {
				fmt.Printf("[running] iteration %d... (%d/%d steps done)\n", e.Iteration, e.CompletedSteps, e.TotalSteps)
			} else {
				fmt.Printf("[running] iteration %d...\n", e.Iteration)
			}
		}
	case "iteration_done":
		var e iterationDoneEvent
		if err := json.Unmarshal([]byte(data), &e); err == nil {
			statusMark := "✓"
			if e.Status == "error" || e.Status == "validation_failed" {
				statusMark = "✗"
			}
			summary := outputSummary(e.Output)
			if summary != "" {
				fmt.Printf("[iter %d %s %ds] %s\n", e.Iteration, statusMark, e.DurationSeconds, summary)
			} else {
				fmt.Printf("[iter %d %s %ds]\n", e.Iteration, statusMark, e.DurationSeconds)
			}
		}
	case "done":
		var e doneEvent
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			fmt.Printf("[done] %s\n", data) // fall back to raw data
			return true
		}
		switch e.Status {
		case "failed":
			fmt.Printf("[failed] %s\n", e.Error)
		case "stopped":
			reason := e.Error
			if reason == "" {
				reason = "stopped by user"
			}
			fmt.Printf("[stopped] %s\n", reason)
		default:
			fmt.Printf("[completed] %d iterations, %.0fs\n", e.SuccessfulIterations, e.ElapsedSeconds)
		}
		if e.Output != "" {
			fmt.Printf("\nOutput:\n%s\n", e.Output)
		}
		return true
	}
	return false
}

func apiRequest(ctx context.Context, method, url, apiKey string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	return http.DefaultClient.Do(req)
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// outputSummary returns a one-line summary of agent output, truncated to 120 chars.
// Finds the first meaningful line of the last paragraph, skipping markdown artifacts.
func outputSummary(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Walk paragraphs from the end; each is separated by a blank line.
	paragraphs := strings.Split(s, "\n\n")
	for i := len(paragraphs) - 1; i >= 0; i-- {
		p := strings.TrimSpace(paragraphs[i])
		if p == "" {
			continue
		}
		for _, line := range strings.Split(p, "\n") {
			l := strings.TrimSpace(line)
			if l == "" {
				continue
			}
			// Skip markdown artifacts: code fences, horizontal rules, pure-symbol lines.
			if strings.HasPrefix(l, "```") || strings.Trim(l, "-=*~#`> ") == "" {
				continue
			}
			if len(l) > 120 {
				l = l[:120] + "…"
			}
			return l
		}
	}
	return ""
}

// apiAddr is the server's address: BIND when it names a
// port; for "auto" (the default) the port the server picked, which it
// remembers in STATE_ROOT/api-bind; else 127.0.0.1:23400.
func apiAddr() string {
	bind := os.Getenv("BIND")
	if bind != "" && bind != "auto" && !strings.HasSuffix(bind, ":auto") {
		return bind
	}
	state := os.Getenv("STATE_ROOT")
	if state == "" {
		data := os.Getenv("DATA_DIR")
		if data == "" {
			data = "."
		}
		state = filepath.Join(data, "state")
	}
	if b, err := os.ReadFile(filepath.Join(state, "api-bind")); err == nil {
		if addr := strings.TrimSpace(string(b)); addr != "" {
			return addr
		}
	}
	return "127.0.0.1:23400"
}
