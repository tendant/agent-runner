package wechat

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/agent-runner/agent-runner/internal/agent"
	"github.com/agent-runner/agent-runner/internal/botcommon"
	"github.com/agent-runner/agent-runner/internal/config"
	"github.com/agent-runner/agent-runner/internal/task"
	"github.com/agent-runner/agent-runner/internal/thread"
)

// AgentStarter is the interface for starting and polling agent sessions.
type AgentStarter = botcommon.AgentStarter

// Gateway routes incoming messages through command dispatch before any
// conversation or agent logic. It is the single entry point for all messages.
type Gateway = botcommon.Gateway

// Bot is a WeChat bot that bridges messages to the agent runner via the
// Tencent iLink API.
type Bot struct {
	client     *Client
	downloader *Downloader
	starter    AgentStarter
	gateway    Gateway

	threadManager *thread.Manager
	analyzer      *thread.Analyzer

	// contextTokens maps fromUserID → most-recently-received context_token.
	// The token must be echoed in replies so the iLink server can route them.
	// ctxTokenTimes records when each token was last received so stale tokens
	// can be detected and retried without the token on API failure.
	tokenMu       sync.Mutex
	ctxTokens     map[string]string
	ctxTokenTimes map[string]time.Time

	engine *botcommon.Engine

	// Who may control the agent (allowedSender).
	allowed   []string
	ownerFile string
	ownerMu   sync.Mutex

	// loginMu prevents concurrent /wechat-login flows.
	loginMu sync.Mutex

	// reloadMu guards cancel to prevent a race between Reload and Start.
	reloadMu sync.Mutex

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New creates a new WeChat bot. Always returns a non-nil bot; if no token is
// configured the bot starts in a dormant state and becomes active after
// Reload is called with a valid token.
func New(cfg config.WeChatConfig, starter AgentStarter, threadMgr *thread.Manager, analyzer *thread.Analyzer, gateway Gateway) *Bot {
	mediaDir := filepath.Join(cfg.StateDir, "wechat-media")
	b := &Bot{
		client:        NewClient(cfg.BaseURL, cfg.Token, cfg.StateDir),
		downloader:    NewDownloader(cfg.CDNBaseURL, mediaDir),
		starter:       starter,
		gateway:       gateway,
		threadManager: threadMgr,
		analyzer:      analyzer,
		ctxTokens:     make(map[string]string),
		ctxTokenTimes: make(map[string]time.Time),
		allowed:       cfg.AllowedUsers,
		ownerFile:     filepath.Join(cfg.StateDir, "wechat-owner"),
	}
	b.engine = &botcommon.Engine{
		QueueNewRequests:     true, // one task per chat: new requests wait their turn
		Starter:              starter,
		ThreadManager:        threadMgr,
		Analyzer:             analyzer,
		Sender:               (*wechatSender)(b),
		Source:               "wechat",
		Label:                "wechat",
		StartText:            "Starting agent...",
		SessionStartedFormat: "Agent session started: %s",
		AnnounceQueued:       true,
		OnSessionDone: func(ctx context.Context, id string, session *agent.Session) {
			b.sendOutputFiles(ctx, id, session.OutputFiles)
		},
		NewReporter: func(id string) botcommon.Reporter {
			return &wechatReporter{bot: b, userID: id}
		},
		WG: &b.wg,
	}
	return b
}

// wechatSender adapts the engine's Sender to WeChat text sends. The engine's
// conversation id is the WeChat user ID. Every send uses a fresh background
// context, matching the previous behavior (WeChat's context-token routing
// doesn't carry across a parent request's cancellation).
type wechatSender Bot

func (s *wechatSender) Status(_ context.Context, id, text string) {
	(*Bot)(s).sendText(context.Background(), id, text)
}
func (s *wechatSender) Reply(_ context.Context, id, text string) {
	(*Bot)(s).sendText(context.Background(), id, text)
}
func (s *wechatSender) Final(_ context.Context, id, text string) {
	(*Bot)(s).sendText(context.Background(), id, text)
}

// NotifyConversation sends a message to a specific conversation. Used by
// restart recovery to reach the session's originating chat.
func (b *Bot) NotifyConversation(ctx context.Context, convID, text string) {
	b.engine.Sender.Final(ctx, convID, text)
}

// ResumeSession re-attaches a result watcher to a recovered session.
func (b *Bot) ResumeSession(convID, sessionID string) {
	b.engine.ResumeSession(context.Background(), convID, sessionID)
}

// SetTasks enables multi-turn tasks backed by store (nil disables them),
// each capped by limits.
func (b *Bot) SetTasks(store *task.Store, limits task.Limits) {
	b.engine.Tasks = store
	b.engine.TaskLimits = limits
}

// SetWelcome configures the one-time first-contact greeting.
func (b *Bot) SetWelcome(w botcommon.Welcome) {
	b.engine.Welcome = w
}

// Reload updates the bot's credentials at runtime and restarts the poll loop
// with the new token. Always cancels any existing loop so stale long-polls
// using the old token are dropped immediately.
func (b *Bot) Reload(token, baseURL string) {
	b.client.SetToken(token, baseURL)
	slog.Info("wechat: credentials reloaded", "has_base_url", baseURL != "")

	b.reloadMu.Lock()
	defer b.reloadMu.Unlock()

	// Cancel the existing poll loop if running so it exits cleanly.
	if b.cancel != nil {
		b.cancel()
		b.cancel = nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.runLoop(ctx)
	}()
	slog.Info("wechat: poll loop restarted with new token")
}

// Start begins long-polling the iLink API. Non-blocking. If no token is
// configured the bot waits dormant until Reload is called.
func (b *Bot) Start(ctx context.Context) error {
	b.client.mu.RLock()
	token := b.client.token
	b.client.mu.RUnlock()

	if token == "" {
		slog.Info("wechat bot: no token configured, waiting for /wechat-login")
		return nil
	}

	b.reloadMu.Lock()
	ctx, b.cancel = context.WithCancel(ctx)
	b.reloadMu.Unlock()

	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.runLoop(ctx)
	}()

	slog.Info("wechat bot started", "base_url", b.client.baseURL)
	return nil
}

// Stop gracefully shuts down the bot.
func (b *Bot) Stop() {
	if b.cancel != nil {
		b.cancel()
	}
	b.wg.Wait()
	slog.Info("wechat bot stopped")
}

// runLoop continuously long-polls getupdates and dispatches inbound messages.
func (b *Bot) runLoop(ctx context.Context) {
	buf := b.client.loadSyncBuf() // restore cursor from disk across restarts
	pollCount := 0
	consecutiveFailures := 0

	slog.Info("wechat: poll loop starting", "has_saved_cursor", buf != "")

	for {
		if ctx.Err() != nil {
			slog.Info("wechat: poll loop stopping", "polls", pollCount)
			return
		}

		pollCount++
		resp, err := b.client.GetUpdates(ctx, buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			consecutiveFailures++
			delay := 3 * time.Second
			if consecutiveFailures >= 3 {
				delay = 30 * time.Second
				slog.Warn("wechat: repeated getupdates errors, backing off 30s",
					"error", err, "polls", pollCount, "failures", consecutiveFailures)
			} else {
				slog.Warn("wechat: getupdates error, retrying",
					"error", err, "polls", pollCount, "delay", delay)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			continue
		}
		consecutiveFailures = 0

		// Handle API-level errors returned inside the response body.
		if resp.Ret != 0 || resp.ErrCode != 0 {
			if resp.ErrCode == ErrCodeSessionExpired || resp.Ret == ErrCodeSessionExpired {
				slog.Error("wechat: session expired (errcode -14) — re-run wechat-login to get a new token",
					"polls", pollCount)
				return // stop polling; token is no longer valid
			}
			slog.Error("wechat: getupdates api error",
				"ret", resp.Ret, "errcode", resp.ErrCode, "errmsg", resp.ErrMsg, "polls", pollCount)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}

		// Respect server-suggested poll timeout for the next request.
		if resp.LongpollingTimeoutMs > 0 {
			b.client.setPollTimeout(time.Duration(resp.LongpollingTimeoutMs) * time.Millisecond)
		}

		if resp.GetUpdatesBuf != "" {
			slog.Debug("wechat: cursor updated", "buf_len", len(resp.GetUpdatesBuf))
			buf = resp.GetUpdatesBuf
			b.client.saveSyncBuf(buf)
		} else {
			slog.Debug("wechat: empty poll (no new messages)", "polls", pollCount)
		}

		if len(resp.Msgs) > 0 {
			slog.Info("wechat: received messages", "count", len(resp.Msgs))
		}

		for _, msg := range resp.Msgs {
			slog.Info("wechat: inbound message",
				"from_user_id", msg.FromUserID,
				"message_type", msg.MessageType,
				"items", len(msg.ItemList),
				"has_context_token", msg.ContextToken != "",
			)
			b.storeContextToken(msg.FromUserID, msg.ContextToken)
			b.handleMessage(msg)
		}
	}
}

// storeContextToken persists the latest context_token for a user.
func (b *Bot) storeContextToken(userID, token string) {
	if userID == "" || token == "" {
		slog.Warn("wechat: missing user_id or context_token on inbound message",
			"has_user_id", userID != "", "has_token", token != "")
		return
	}
	b.tokenMu.Lock()
	b.ctxTokens[userID] = token
	b.ctxTokenTimes[userID] = time.Now()
	b.tokenMu.Unlock()
	slog.Debug("wechat: context_token stored", "user_id", userID)
}

func (b *Bot) getContextToken(userID string) string {
	b.tokenMu.Lock()
	defer b.tokenMu.Unlock()
	return b.ctxTokens[userID]
}

// getContextTokenWithAge returns the stored token and how long ago it was received.
func (b *Bot) getContextTokenWithAge(userID string) (string, time.Duration) {
	b.tokenMu.Lock()
	defer b.tokenMu.Unlock()
	token := b.ctxTokens[userID]
	age := time.Since(b.ctxTokenTimes[userID])
	return token, age
}

// staleContextTokenAge is the threshold at which a context_token is considered
// potentially expired. WeChat tokens are session-scoped but may lapse during
// long-running agent sessions where the user sends no new messages.
const staleContextTokenAge = 15 * time.Minute

// sendWithRetry calls send(token) using the stored context_token for userID.
// If the send returns an API error (WeChat rejected the request), it retries
// once without the token so the message can still reach the user unthreaded.
// Network/timeout errors are not retried to avoid duplicate delivery.
// ctx is captured by the send closure; it is not used by sendWithRetry itself.
func (b *Bot) sendWithRetry(userID string, send func(token string) error) error {
	token, age := b.getContextTokenWithAge(userID)
	if token == "" {
		slog.Warn("wechat: sending without context_token — reply routing may fail", "user_id", userID)
	} else if age > staleContextTokenAge {
		slog.Warn("wechat: context_token is stale", "user_id", userID, "age", age.Round(time.Second))
	}
	err := send(token)
	if err != nil && token != "" && isAPIError(err) {
		slog.Warn("wechat: send failed with context_token, retrying without", "user_id", userID, "error", err)
		err = send("")
	}
	return err
}

// isAPIError reports whether err is a WeChat API-level rejection (errcode != 0),
// as opposed to a network or timeout error. Only API errors are safe to retry
// because a network error may mean the first request succeeded.
func isAPIError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "api error")
}

// handleMessage processes a single inbound WeChat message.
func (b *Bot) handleMessage(msg WeixinMessage) {
	if msg.MessageType != MessageTypeUser {
		slog.Info("wechat: ignoring non-user message", "from_user_id", msg.FromUserID, "message_type", msg.MessageType)
		return // only handle inbound user messages
	}

	ctx := context.Background()
	content := b.extractContent(ctx, msg)
	if content == "" {
		slog.Warn("wechat: received message with no usable content", "from_user_id", msg.FromUserID)
		return
	}

	if !b.allowedSender(msg.FromUserID) {
		slog.Warn("wechat: ignoring message from a user not allowed to control this agent (WECHAT_ALLOWED_USERS)", "from_user_id", msg.FromUserID)
		return
	}
	slog.Info("wechat: handling message", "from_user_id", msg.FromUserID, "content_len", len(content))

	userID := msg.FromUserID
	chatID := userID // use WeChat user ID as conversation key

	b.engine.WelcomeIfNeeded(context.Background(), chatID)

	// /wechat-login runs a channel-specific QR flow — handle before the gateway.
	if strings.EqualFold(strings.TrimSpace(content), "/wechat-login") {
		b.handleLogin(userID)
		return
	}

	// Route all other messages through the unified gateway.
	if b.gateway != nil {
		asyncSend := func(msg string) { b.sendText(context.Background(), userID, msg) }
		reset := func() { b.engine.ResetThread(chatID) }
		origin := botcommon.Origin{Chat: "wechat", UserID: userID, Thread: chatID}
		if reply, _, ok := botcommon.HandleFrom(b.gateway, origin, content, asyncSend, reset); ok {
			b.sendText(ctx, userID, reply)
			return
		}
	}

	conv := b.threadManager.GetOrCreate(chatID)
	conv.AddMessage("user", content)

	state := conv.GetState()
	slog.Info("wechat: conversation state", "user_id", userID, "state", state)

	if state == thread.StateExecuting {
		b.engine.HandleExecuting(ctx, userID, conv, content)
		return
	}

	// An open task (waiting for an answer, paused, or recently done) gets
	// the message first: an answer, a go-ahead or feedback continues it.
	if state == thread.StateGathering && b.engine.HandleTaskMessage(context.Background(), chatID, conv, content) {
		return
	}

	if state == thread.StateConfirming {
		if botcommon.IsConfirmation(content) {
			b.engine.HandleConfirmation(context.Background(), chatID, conv)
			return
		}
		if botcommon.IsDenial(content) {
			conv.SetState(thread.StateGathering)
			conv.AddMessage("assistant", "OK, what would you like to change?")
			b.sendText(ctx, userID, "OK, what would you like to change?")
			return
		}
	}

	b.sendText(ctx, userID, "Thinking...")
	b.engine.HandleAnalysis(context.Background(), chatID, conv)
}

// handleLogin runs the iLink QR login flow in a background goroutine and sends
// status updates back to the user. On success the new token (and optional
// region-specific base URL) are written to .env.local.
func (b *Bot) handleLogin(userID string) {
	if !b.loginMu.TryLock() {
		b.sendText(context.Background(), userID, "A login is already in progress. Please wait.")
		return
	}

	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer b.loginMu.Unlock()

		send := func(msg string) {
			b.sendText(context.Background(), userID, msg)
		}

		send("Starting WeChat login flow...")

		// sendQR attempts to generate a QR code PNG, upload it to the CDN, and
		// send it as an image message. Falls back to a tappable text link on error.
		sendQR := func(ctx context.Context, qrContent string) {
			pngBytes, err := qrcode.Encode(qrContent, qrcode.Medium, 256)
			if err != nil {
				slog.Warn("wechat: qr encode failed, using text fallback", "error", err)
				sendQRText(send, qrContent)
				return
			}
			uploaded, err := UploadImage(ctx, b.client, b.downloader.cdnBaseURL, userID, pngBytes)
			if err != nil {
				slog.Warn("wechat: qr image upload failed, using text fallback", "error", err)
				sendQRText(send, qrContent)
				return
			}
			ctxToken := b.getContextToken(userID)
			if err := b.client.SendImage(ctx, userID, uploaded.DownloadParam, uploaded.AESKeyHex, ctxToken, uploaded.CiphertextSize); err != nil {
				slog.Warn("wechat: qr send image failed, using text fallback", "error", err)
				sendQRText(send, qrContent)
				return
			}
			// Also send the text link as backup so the user can tap it if the image is unclear.
			send("Or tap this link to authorize:\n\n" + qrContent)
		}

		result, err := RunLoginFlow(context.Background(), b.client.baseURL, send, sendQR)
		if err != nil {
			slog.Error("wechat: login flow failed", "error", err)
			send("Login failed: " + err.Error())
			return
		}

		// Persist the new token to .env.local so it survives restarts.
		if err := config.SetEnvLocal("WECHAT_TOKEN", result.Token); err != nil {
			slog.Error("wechat: failed to save token to .env.local", "error", err)
			send("Login succeeded but could not save token: " + err.Error())
			return
		}
		if result.BaseURL != "" && result.BaseURL != b.client.baseURL {
			if err := config.SetEnvLocal("WECHAT_BASE_URL", result.BaseURL); err != nil {
				slog.Warn("wechat: failed to save base_url to .env.local", "error", err)
			}
		}

		slog.Info("wechat: login complete, token saved to .env.local")
		send("Login successful! Token saved to .env.local.\n\nRestart the server to connect with the new token.")
	}()
}

// wechatReporter adapts botcommon.PollAndReport's callbacks to WeChat
// message sends. WeChat reports progress per completed iteration, so
// OnIterationStart is unused. Every send uses a fresh context.Background(),
// matching this poll loop's previous behavior (WeChat's context-token
// routing doesn't carry across a parent request's cancellation).
type wechatReporter struct {
	bot    *Bot
	userID string
}

func (r *wechatReporter) OnIterationComplete(iter agent.IterationResult) {
	r.bot.sendText(context.Background(), r.userID, formatIteration(iter))
}
func (r *wechatReporter) OnIterationStart(current, max int) {}
func (r *wechatReporter) OnFinal(session *agent.Session, footer string) {
	r.bot.sendText(context.Background(), r.userID, botcommon.WithFooter(formatFinalResult(session), footer))
}
func (r *wechatReporter) OnNotFound() {
	r.bot.sendText(context.Background(), r.userID, "Session not found.")
}
func (r *wechatReporter) OnTimeout() {
	r.bot.sendText(context.Background(), r.userID, "Session timed out waiting for a response.")
}

// sendText sends a plain-text message to a WeChat user.
func (b *Bot) sendText(ctx context.Context, userID, text string) {
	if err := b.sendWithRetry(userID, func(token string) error {
		return b.client.SendMessage(ctx, userID, text, token)
	}); err != nil {
		slog.Error("wechat: failed to send message", "user_id", userID, "error", err)
	}
}

// sendOutputFiles delivers each agent output file to the WeChat user.
// Images are sent via SendImage; other files via SendFile.
func (b *Bot) sendOutputFiles(ctx context.Context, userID string, files []agent.OutputFile) {
	cdnBaseURL := b.downloader.cdnBaseURL

	for _, f := range files {
		if isImageContentType(f.ContentType) {
			uploaded, err := UploadImage(ctx, b.client, cdnBaseURL, userID, f.Data)
			if err != nil {
				slog.Warn("wechat: output image upload failed, falling back to text", "file", f.Name, "error", err)
				b.sendText(ctx, userID, fmt.Sprintf("[Image: %s — upload failed]", f.Name))
				continue
			}
			if err := b.sendWithRetry(userID, func(token string) error {
				return b.client.SendImage(ctx, userID, uploaded.DownloadParam, uploaded.AESKeyHex, token, uploaded.CiphertextSize)
			}); err != nil {
				slog.Error("wechat: failed to send output image", "file", f.Name, "error", err)
			}
		} else {
			uploaded, err := UploadFile(ctx, b.client, cdnBaseURL, userID, f.Data)
			if err != nil {
				slog.Warn("wechat: output file upload failed, falling back to text", "file", f.Name, "error", err)
				b.sendText(ctx, userID, fmt.Sprintf("[File: %s — upload failed]", f.Name))
				continue
			}
			if err := b.sendWithRetry(userID, func(token string) error {
				return b.client.SendFile(ctx, userID, f.Name, uploaded.DownloadParam, uploaded.AESKeyHex, uploaded.RawMD5Hex, token, uploaded.CiphertextSize)
			}); err != nil {
				slog.Error("wechat: failed to send output file", "file", f.Name, "error", err)
			}
		}
	}
}

// isImageContentType returns true for common image MIME types.
func isImageContentType(ct string) bool {
	return ct == "image/jpeg" || ct == "image/png" || ct == "image/gif" ||
		ct == "image/webp" || ct == "image/bmp" || ct == "image/tiff"
}

// extractContent assembles the full content of an inbound message. Text items
// are included as-is; media items are downloaded and represented as file-path
// annotations. Voice items with a transcript use the transcript directly.
// Returns "" if the message has no usable content.
func (b *Bot) extractContent(ctx context.Context, msg WeixinMessage) string {
	var parts []string
	for _, item := range msg.ItemList {
		switch item.Type {
		case MessageItemTypeText:
			if item.TextItem != nil && item.TextItem.Text != "" {
				parts = append(parts, item.TextItem.Text)
			}

		case MessageItemTypeImage:
			path, err := b.downloader.DownloadImage(ctx, item)
			if err != nil {
				slog.Warn("wechat: image download failed", "error", err)
				parts = append(parts, "[Image — could not download]")
			} else {
				parts = append(parts, fmt.Sprintf("[Image: %s]", path))
			}

		case MessageItemTypeVoice:
			if item.VoiceItem != nil && item.VoiceItem.Text != "" {
				// WeChat's iLink API performs server-side speech-to-text and
				// populates VoiceItem.Text. This is the normal path for WeChat
				// voice messages — no local audio processing needed.
				parts = append(parts, item.VoiceItem.Text)
			} else {
				// Fallback: no server-side transcript (unusual for WeChat; may
				// occur for other future clients). Download the raw SILK file
				// and pass the path so the agent can process it.
				// TODO: add bot-layer ffmpeg + Whisper transcription here when
				// a client that regularly omits transcripts is in scope.
				path, err := b.downloader.DownloadVoice(ctx, item)
				if err != nil {
					slog.Warn("wechat: voice download failed", "error", err)
					dur := ""
					if item.VoiceItem != nil && item.VoiceItem.Playtime > 0 {
						dur = fmt.Sprintf(" (%ds)", item.VoiceItem.Playtime/1000)
					}
					parts = append(parts, "[Voice message"+dur+" — could not download]")
				} else {
					dur := ""
					if item.VoiceItem != nil && item.VoiceItem.Playtime > 0 {
						dur = fmt.Sprintf(", %ds", item.VoiceItem.Playtime/1000)
					}
					parts = append(parts, fmt.Sprintf("[Voice%s (SILK format, requires ffmpeg to convert): %s]", dur, path))
				}
			}

		case MessageItemTypeFile:
			path, err := b.downloader.DownloadFile(ctx, item)
			if err != nil {
				slog.Warn("wechat: file download failed", "error", err)
				name := ""
				if item.FileItem != nil {
					name = item.FileItem.FileName
				}
				if name != "" {
					parts = append(parts, fmt.Sprintf("[File '%s' — could not download]", name))
				} else {
					parts = append(parts, "[File — could not download]")
				}
			} else {
				name := ""
				if item.FileItem != nil {
					name = item.FileItem.FileName
				}
				if name != "" {
					parts = append(parts, fmt.Sprintf("[File '%s': %s]", name, path))
				} else {
					parts = append(parts, fmt.Sprintf("[File: %s]", path))
				}
			}

		case MessageItemTypeVideo:
			path, err := b.downloader.DownloadVideo(ctx, item)
			if err != nil {
				slog.Warn("wechat: video download failed", "error", err)
				parts = append(parts, "[Video — could not download]")
			} else {
				parts = append(parts, fmt.Sprintf("[Video: %s]", path))
			}

		default:
			slog.Debug("wechat: unknown item type", "type", item.Type)
		}
	}
	return strings.Join(parts, "\n")
}

// formatIteration formats a single iteration result. Unlike telegram, WeChat
// has no Markdown rendering, so the commit hash isn't backtick-wrapped.
func formatIteration(iter agent.IterationResult) string {
	return botcommon.FormatIterationCore(iter, false)
}

func formatFinalResult(session *agent.Session) string {
	sb := botcommon.FormatStatusLine(session)
	if len(session.OutputFiles) > 0 {
		sb += fmt.Sprintf("\n\n%d file(s) sent", len(session.OutputFiles))
	}
	sb += botcommon.FormatWarningsSuffix(session)
	return sb
}

// allowedSender reports whether userID may control the agent: one of
// WECHAT_ALLOWED_USERS, or, with none set, the first user to message the
// bot (saved, so it stays theirs across restarts). Anyone else who finds
// the bot could otherwise run agents and use /config, /env and /repo.
func (b *Bot) allowedSender(userID string) bool {
	if userID == "" {
		return false
	}
	if len(b.allowed) > 0 {
		return slices.Contains(b.allowed, userID)
	}
	b.ownerMu.Lock()
	defer b.ownerMu.Unlock()
	if owner, err := os.ReadFile(b.ownerFile); err == nil {
		return strings.TrimSpace(string(owner)) == userID
	}
	if err := os.MkdirAll(filepath.Dir(b.ownerFile), 0o700); err != nil {
		return false
	}
	if err := os.WriteFile(b.ownerFile, []byte(userID+"\n"), 0o600); err != nil {
		return false
	}
	slog.Info("wechat: this agent now answers only this user (set WECHAT_ALLOWED_USERS to change)", "user_id", userID)
	return true
}
