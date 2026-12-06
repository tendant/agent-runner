package stream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"sync/atomic"
	"time"
)

// Event represents a server-sent event from an agent-stream channel.
type Event struct {
	Seq     int64           `json:"seq"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// Client is an HTTP + SSE client for the agent-stream API.
type Client struct {
	serverURL  string
	botToken   string
	httpClient *http.Client

	// instanceID names this process to the server, which allows one live
	// process per bot (X-Bot-Instance). A newer process on the same bot
	// takes over; this one is then told it was replaced.
	instanceID string
	replaced   atomic.Bool
	onReplaced func() // called once when the server says this process was replaced
}

// botInstanceHeader and codeBotInstanceReplaced are agent-stream's names
// for the process ID header and the "replaced" error code.
const (
	botInstanceHeader       = "X-Bot-Instance"
	codeBotInstanceReplaced = "bot_instance_replaced"
)

// markReplaced records that another process took over the bot.
func (c *Client) markReplaced() {
	if c.replaced.CompareAndSwap(false, true) && c.onReplaced != nil {
		c.onReplaced()
	}
}

// instanceTransport adds the process ID to every request and notices a
// 409 bot_instance_replaced on any response.
type instanceTransport struct {
	base   http.RoundTripper
	client *Client
}

func (t *instanceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(botInstanceHeader, t.client.instanceID)
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusConflict {
		return resp, err
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if readErr == nil && bytes.Contains(body, []byte(codeBotInstanceReplaced)) {
		t.client.markReplaced()
	}
	return resp, nil
}

// targetPath returns the agent-stream /v2 resource a send is addressed to.
// Thread keys are thread root message IDs; channel IDs (c_...) address the
// channel itself, which is how channel-level sends and state recorded before
// threads existed keep working.
func (c *Client) targetPath(key string) string {
	if strings.HasPrefix(key, "c_") {
		return c.serverURL + "/v2/channels/" + key
	}
	return c.serverURL + "/v2/threads/" + key
}

// NewClient creates a new agent-stream API client.
func NewClient(serverURL, botToken string) *Client {
	c := &Client{
		serverURL:  strings.TrimRight(serverURL, "/"),
		botToken:   botToken,
		instanceID: uuid.NewString(),
	}
	c.httpClient = &http.Client{
		Timeout:   30 * time.Second,
		Transport: &instanceTransport{base: http.DefaultTransport, client: c},
	}
	return c
}

// EmitEvent sends a run event to a thread (or, for a c_ key, a channel).
func (c *Client) EmitEvent(ctx context.Context, key, eventType string, payload json.RawMessage) error {
	body := map[string]any{
		"type":    eventType,
		"payload": json.RawMessage(payload),
	}
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}

	url := c.targetPath(key) + "/events"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.botToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("emit event: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("emit event: status %d: %s", resp.StatusCode, string(respBody))
	}

	return nil
}

// DownloadedFile holds the result of downloading a file.
type DownloadedFile struct {
	Data        []byte
	Filename    string
	ContentType string
}

// DownloadFile downloads a file by ID, returning its content, filename, and content type.
func (c *Client) DownloadFile(ctx context.Context, fileID string) (*DownloadedFile, error) {
	url := fmt.Sprintf("%s/v2/files/%s", c.serverURL, fileID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download file: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("download file: status %d: %s", resp.StatusCode, string(body))
	}

	// Limit download to 10MB
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, fmt.Errorf("read file body: %w", err)
	}

	// Extract filename from Content-Disposition header
	filename := fileID
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if fn := params["filename"]; fn != "" {
				filename = fn
			}
		}
	}

	return &DownloadedFile{
		Data:        data,
		Filename:    filename,
		ContentType: resp.Header.Get("Content-Type"),
	}, nil
}

// UploadFile uploads a file into a thread's channel (or, for a c_ key, a
// channel) and returns the file ID.
func (c *Client) UploadFile(ctx context.Context, key, filename, contentType string, data []byte) (string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	// Set the actual content type on the part so servers can handle video/audio correctly.
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	h.Set("Content-Type", contentType)
	part, err := w.CreatePart(h)
	if err != nil {
		return "", fmt.Errorf("create form file: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return "", fmt.Errorf("write file data: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("close multipart: %w", err)
	}

	url := c.targetPath(key) + "/files"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+c.botToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload file: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("upload file: status %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		ID string `json:"file_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode upload response: %w", err)
	}

	return result.ID, nil
}

// SendMessage posts a reply in a thread (or, for a c_ key, a new thread root
// in a channel), optionally with file attachments.
func (c *Client) SendMessage(ctx context.Context, key, content string, fileIDs []string) error {
	return c.PostMessage(ctx, key, OutMessage{Content: content, FileIDs: fileIDs})
}

// OutMessage is a Message the bot posts.
type OutMessage struct {
	Content        string   `json:"content"`
	FileIDs        []string `json:"file_ids,omitempty"`
	RunID          string   `json:"run_id,omitempty"`   // marks the Message as that Run's result
	Mentions       []string `json:"mentions,omitempty"` // user IDs it addresses
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
}

// PostMessage posts a Message to a thread (or, for a c_ key, the channel).
func (c *Client) PostMessage(ctx context.Context, key string, m OutMessage) error {
	_, err := c.postMessage(ctx, key, m)
	return err
}

// PostThreadRoot posts m as a new thread's root in channelID and returns
// the thread's ID (its root message's ID).
func (c *Client) PostThreadRoot(ctx context.Context, channelID string, m OutMessage) (string, error) {
	if !strings.HasPrefix(channelID, "c_") {
		return "", fmt.Errorf("not a channel id: %q", channelID)
	}
	id, err := c.postMessage(ctx, channelID, m)
	if err == nil && id == "" {
		err = fmt.Errorf("send message: the server returned no message_id")
	}
	return id, err
}

func (c *Client) postMessage(ctx context.Context, key string, m OutMessage) (string, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("marshal message: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.targetPath(key)+"/messages", bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.botToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("send message: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("send message: status %d: %s", resp.StatusCode, string(respBody))
	}
	var out struct {
		MessageID string `json:"message_id"`
	}
	_ = json.Unmarshal(respBody, &out)
	return out.MessageID, nil
}

// WhoAmI returns the user ID the bot token authenticates as.
func (c *Client) WhoAmI(ctx context.Context) (string, error) {
	id, _, err := c.Me(ctx)
	return id, err
}

// Me returns the bot's user ID and, from servers that report it, the user
// who owns the bot ("" when unknown).
func (c *Client) Me(ctx context.Context) (userID, ownerID string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.serverURL+"/v2/user", nil)
	if err != nil {
		return "", "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("who am i: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return "", "", fmt.Errorf("who am i: status %d: %s", resp.StatusCode, string(body))
	}
	var u struct {
		UserID     string `json:"user_id"`
		BotOwnerID string `json:"bot_owner_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&u); err != nil || u.UserID == "" {
		return "", "", fmt.Errorf("who am i: no user_id in response")
	}
	return u.UserID, u.BotOwnerID, nil
}

// ListChannels returns the IDs of the channels the bot is a member of.
func (c *Client) ListChannels(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.serverURL+"/v2/channels", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list channels: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("list channels: status %d: %s", resp.StatusCode, string(body))
	}
	var channels []struct {
		ID string `json:"channel_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&channels); err != nil {
		return nil, fmt.Errorf("list channels: decode: %w", err)
	}
	ids := make([]string, 0, len(channels))
	for _, ch := range channels {
		if ch.ID != "" {
			ids = append(ids, ch.ID)
		}
	}
	return ids, nil
}

// ErrNotFound is returned by PollEvents when the server has no polling
// endpoint (404, or 405 because only POST is routed on that path).
// Callers can use errors.Is to detect this and fall back to SSE catch-up.
var ErrNotFound = fmt.Errorf("not found")

// PollEvents fetches events after afterSeq in a single HTTP request (no SSE required).
// Returns all new events sorted by seq. Suitable for polling loops.
// Returns ErrNotFound if the server responds with 404 (endpoint not supported).
func (c *Client) PollEvents(ctx context.Context, channelID string, afterSeq int64) ([]Event, error) {
	url := fmt.Sprintf("%s/v2/channels/%s/events?after_seq=%d", c.serverURL, channelID, afterSeq)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create poll request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("poll events: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("poll events: status %d: %s", resp.StatusCode, string(body))
	}

	var events []Event
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return nil, fmt.Errorf("poll events: decode: %w", err)
	}
	return events, nil
}

// StreamEvents opens an SSE connection and returns a channel of events.
// The channel is closed when the context is cancelled or the connection drops.
func (c *Client) StreamEvents(ctx context.Context, channelID string, afterSeq int64) (<-chan Event, error) {
	url := fmt.Sprintf("%s/v2/channels/%s/events/stream?after_seq=%d", c.serverURL, channelID, afterSeq)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create SSE request: %w", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("Authorization", "Bearer "+c.botToken)

	// Use a separate client without timeout for SSE (long-lived connection).
	// Disable HTTP/2: SSE requires chunked streaming which HTTP/2 multiplexing
	// can interfere with on some server implementations.
	sseClient := &http.Client{
		Transport: &instanceTransport{base: &http.Transport{ForceAttemptHTTP2: false}, client: c},
	}
	resp, err := sseClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("SSE connect: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("SSE connect: status %d: %s", resp.StatusCode, string(body))
	}

	ch := make(chan Event, 16)
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		c.readSSE(ctx, resp.Body, ch)
	}()

	return ch, nil
}

// readSSE parses SSE lines from the reader and sends parsed events to the channel.
// Returns the number of events successfully delivered.
func (c *Client) readSSE(ctx context.Context, r io.Reader, ch chan<- Event) int {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 256*1024), 1024*1024) // 1 MB max line
	var dataLines []string
	var eventName string
	var count int

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return count
		default:
		}

		line := scanner.Text()

		if line == "" {
			// Empty line = end of event
			if eventName == "bot.replaced" {
				// Another process took over this bot; the server ends the stream.
				c.markReplaced()
				return count
			}
			eventName = ""
			if len(dataLines) > 0 {
				data := strings.Join(dataLines, "\n")
				dataLines = nil

				var event Event
				if err := json.Unmarshal([]byte(data), &event); err != nil {
					slog.Warn("SSE event parse error", "error", err, "data", data)
					continue
				}
				select {
				case ch <- event:
					count++
				case <-ctx.Done():
					return count
				}
			}
			continue
		}

		if strings.HasPrefix(line, "event: ") {
			eventName = strings.TrimPrefix(line, "event: ")
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			dataLines = append(dataLines, strings.TrimPrefix(line, "data: "))
		}
	}

	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		slog.Warn("SSE scanner error", "error", err)
	}
	return count
}

// ThreadMessage is a Message in a thread's history, as the server lists it.
type ThreadMessage struct {
	MessageID   string     `json:"message_id"`
	UserID      string     `json:"user_id"`
	SenderKind  string     `json:"sender_kind"` // human, bot, webhook, system
	Content     string     `json:"content"`
	FileIDs     []string   `json:"file_ids,omitempty"`
	WebhookName string     `json:"webhook_name,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	DeletedAt   *time.Time `json:"deleted_at,omitempty"`
}

// ThreadMessages returns a thread's messages, root first, oldest to newest.
func (c *Client) ThreadMessages(ctx context.Context, threadID string) ([]ThreadMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.serverURL+"/v2/threads/"+threadID+"/messages", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("thread messages: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("thread messages: status %d: %s", resp.StatusCode, string(body))
	}
	var msgs []ThreadMessage
	if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
		return nil, fmt.Errorf("thread messages: decode: %w", err)
	}
	return msgs, nil
}

// CreateConnectRequest asks agent-stream for an OAuth sign-in (/connect) for
// userID in threadID: agent-stream receives the provider's redirect at
// /v2/oauth/callback and sends the code back sealed. The returned id is the
// OAuth state. ErrNoConnectCallback when the server has no such endpoint.
func (c *Client) CreateConnectRequest(ctx context.Context, threadID, userID, provider, title string) (string, error) {
	body, _ := json.Marshal(map[string]string{"thread_id": threadID, "user_id": userID, "provider": provider, "title": title})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.serverURL+"/v2/connect-requests", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("connect request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
		if e.Error == "" || e.Error == "not found" || resp.StatusCode == http.StatusMethodNotAllowed {
			return "", ErrNoConnectCallback
		}
		return "", fmt.Errorf("connect request: %s", e.Error)
	}
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("connect request: status %d", resp.StatusCode)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&out); err != nil || out.ID == "" {
		return "", fmt.Errorf("connect request: no id")
	}
	return out.ID, nil
}

// ErrNoConnectCallback: the agent-stream server predates OAuth callbacks.
var ErrNoConnectCallback = errors.New("this agent-stream server has no OAuth callback (update it)")

// SealedMessage reads a sealed command's original text: once, by the bot it
// was addressed to (agent-stream keeps it masked everywhere else).
func (c *Client) SealedMessage(ctx context.Context, messageID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.serverURL+"/v2/messages/"+messageID+"/sealed", nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("sealed message: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("sealed message: status %d", resp.StatusCode)
	}
	var out struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Content == "" {
		return "", fmt.Errorf("sealed message: no content")
	}
	return out.Content, nil
}
