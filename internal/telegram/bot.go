package telegram

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-runner/agent-runner/internal/agent"
	"github.com/agent-runner/agent-runner/internal/botcommon"
	"github.com/agent-runner/agent-runner/internal/config"
	"github.com/agent-runner/agent-runner/internal/task"
	"github.com/agent-runner/agent-runner/internal/thread"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// AgentStarter is the interface for starting and polling agent sessions.
type AgentStarter = botcommon.AgentStarter

// Gateway routes incoming messages through command dispatch before any
// conversation or agent logic. It is the single entry point for all messages.
type Gateway = botcommon.Gateway

// Bot is a Telegram bot that bridges messages to the agent runner.
type Bot struct {
	token    string
	chatID   int64
	mediaDir string // directory for downloaded media files
	starter  AgentStarter
	gateway  Gateway

	threadManager *thread.Manager
	analyzer      *thread.Analyzer
	engine        *botcommon.Engine

	api    *tgbotapi.BotAPI
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New creates a new Telegram bot. Returns nil if the token is empty.
// tmpRoot is the base directory for downloaded media files.
// The actual API connection is deferred to Start().
func New(cfg config.TelegramConfig, starter AgentStarter, threadMgr *thread.Manager, analyzer *thread.Analyzer, tmpRoot string, gateway Gateway) *Bot {
	if cfg.BotToken == "" {
		return nil
	}

	b := &Bot{
		token:         cfg.BotToken,
		chatID:        cfg.ChatID,
		mediaDir:      filepath.Join(tmpRoot, "telegram-media"),
		starter:       starter,
		gateway:       gateway,
		threadManager: threadMgr,
		analyzer:      analyzer,
	}
	b.engine = &botcommon.Engine{
		QueueNewRequests:     true, // one task per chat: new requests wait their turn
		Starter:              starter,
		ThreadManager:        threadMgr,
		Analyzer:             analyzer,
		Sender:               (*telegramSender)(b),
		Source:               "telegram",
		Label:                "telegram",
		StartText:            "Starting agent...",
		SessionStartedFormat: "Agent session started: `%s`",
		AnnounceQueued:       true,
		OnSessionDone: func(_ context.Context, id string, session *agent.Session) {
			b.uploadOutputFiles(parseChatID(id), session)
		},
		NewReporter: func(id string) botcommon.Reporter {
			return &telegramReporter{bot: b, chatID: parseChatID(id)}
		},
		WG: &b.wg,
	}
	return b
}

// telegramSender adapts the engine's Sender to Telegram sends. The engine's
// conversation id is the decimal chat ID.
type telegramSender Bot

func (s *telegramSender) Status(_ context.Context, id, text string) {
	(*Bot)(s).send(parseChatID(id), text)
}
func (s *telegramSender) Reply(_ context.Context, id, text string) {
	(*Bot)(s).send(parseChatID(id), text)
}
func (s *telegramSender) Final(_ context.Context, id, text string) {
	(*Bot)(s).send(parseChatID(id), text)
}

// parseChatID converts the engine's string conversation id back to the
// native Telegram chat ID.
func parseChatID(id string) int64 {
	n, _ := strconv.ParseInt(id, 10, 64)
	return n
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

// Start connects to the Telegram API and begins long-polling. Non-blocking.
// Returns an error if the bot token is invalid.
func (b *Bot) Start(ctx context.Context) error {
	api, err := tgbotapi.NewBotAPI(b.token)
	if err != nil {
		return fmt.Errorf("failed to connect to Telegram: %w", err)
	}
	b.api = api

	ctx, b.cancel = context.WithCancel(ctx)

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 30

	updates := b.api.GetUpdatesChan(u)

	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case update, ok := <-updates:
				if !ok {
					return
				}
				if update.Message == nil {
					continue
				}
				b.handleMessage(update.Message)
			}
		}
	}()

	slog.Info("telegram bot started", "username", b.api.Self.UserName)
	return nil
}

// Stop gracefully shuts down the bot.
func (b *Bot) Stop() {
	if b.cancel != nil {
		b.cancel()
	}
	if b.api != nil {
		b.api.StopReceivingUpdates()
	}
	b.wg.Wait()
	slog.Info("telegram bot stopped")
}

func (b *Bot) handleMessage(msg *tgbotapi.Message) {
	// Security: only the configured chat controls this agent. Without
	// TELEGRAM_CHAT_ID nobody does: anyone who found the bot could run
	// agents and use /config, /env and /repo. The operator learns the id
	// to set from the log.
	if b.chatID == 0 {
		slog.Warn("telegram: ignoring message: TELEGRAM_CHAT_ID is not set; to let this chat control the agent, set TELEGRAM_CHAT_ID="+strconv.FormatInt(msg.Chat.ID, 10), "chat_id", msg.Chat.ID)
		return
	}
	if msg.Chat.ID != b.chatID {
		slog.Warn("telegram: ignoring message from unauthorized chat", "chat_id", msg.Chat.ID)
		return
	}

	tgChatID := msg.Chat.ID
	chatID := strconv.FormatInt(tgChatID, 10)

	b.engine.WelcomeIfNeeded(context.Background(), chatID)

	// Handle /start command
	if msg.IsCommand() && msg.Command() == "start" {
		b.send(tgChatID, "Agent Runner bot ready. Send a message to start a conversation.")
		return
	}

	content := b.extractContent(msg)
	if content == "" {
		return
	}

	// Route through the unified gateway: /cancel, commands, slash-block.
	if b.gateway != nil {
		asyncSend := func(msg string) { b.send(tgChatID, msg) }
		reset := func() { b.engine.ResetThread(chatID) }
		origin := botcommon.Origin{Chat: "telegram", Thread: chatID}
		if msg.From != nil {
			origin.UserID = strconv.FormatInt(msg.From.ID, 10)
			origin.UserName = msg.From.UserName
		}
		if reply, _, ok := botcommon.HandleFrom(b.gateway, origin, content, asyncSend, reset); ok {
			b.send(tgChatID, reply)
			return
		}
	}

	// Get or create conversation
	conv := b.threadManager.GetOrCreate(chatID)
	conv.AddMessage("user", content)

	state := conv.GetState()

	// If currently executing, queue the message
	if state == thread.StateExecuting {
		b.engine.HandleExecuting(context.Background(), chatID, conv, content)
		return
	}

	// If confirming, check for yes/no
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
			b.send(tgChatID, "OK, what would you like to change?")
			return
		}
		// Not a clear yes/no — treat as continued conversation
	}

	// If no analyzer is configured, execute directly.
	if b.analyzer == nil {
		b.engine.HandleConfirmation(context.Background(), chatID, conv)
		return
	}

	// Analyze conversation via Claude (slow — acknowledge first)
	b.send(tgChatID, "Thinking...")
	b.engine.HandleAnalysis(context.Background(), chatID, conv)
}

// telegramReporter adapts botcommon.PollAndReport's callbacks to Telegram
// message sends. Telegram reports progress per completed iteration, so
// OnIterationStart is unused.
type telegramReporter struct {
	bot    *Bot
	chatID int64
}

func (r *telegramReporter) OnIterationComplete(iter agent.IterationResult) {
	r.bot.send(r.chatID, FormatIteration(iter))
}
func (r *telegramReporter) OnIterationStart(current, max int) {}
func (r *telegramReporter) OnFinal(session *agent.Session, footer string) {
	r.bot.send(r.chatID, botcommon.WithFooter(FormatFinalResult(session), footer))
}
func (r *telegramReporter) OnNotFound() { r.bot.send(r.chatID, "Session not found.") }
func (r *telegramReporter) OnTimeout() {
	r.bot.send(r.chatID, "Session timed out waiting for a response.")
}

// extractContent assembles a text representation of a Telegram message.
// Text and caption are included as-is. Photos, voice, audio, documents, and
// video are downloaded to b.mediaDir and represented as path annotations so
// the agent can reference them (same format WeChat uses: [Image: /path], etc.).
func (b *Bot) extractContent(msg *tgbotapi.Message) string {
	var parts []string

	// Plain text or caption attached to a media message.
	// For bot commands, normalize "/cmd@BotName args" → "/cmd args" so the
	// gateway receives clean text regardless of whether we're in a group chat.
	text := msg.Text
	if text == "" {
		text = msg.Caption
	}
	if msg.IsCommand() {
		text = "/" + msg.Command()
		if args := msg.CommandArguments(); args != "" {
			text += " " + args
		}
	}
	if text != "" {
		parts = append(parts, text)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Photos — use the highest-resolution variant.
	if len(msg.Photo) > 0 {
		photo := msg.Photo[len(msg.Photo)-1]
		path, err := b.downloadFile(ctx, photo.FileID, "photo-"+photo.FileUniqueID+".jpg")
		if err != nil {
			slog.Warn("telegram: photo download failed", "error", err)
			parts = append(parts, "[Image — could not download]")
		} else {
			parts = append(parts, fmt.Sprintf("[Image: %s]", path))
		}
	}

	// Voice messages (OGG/Opus — can be transcribed with Whisper if needed).
	if msg.Voice != nil {
		path, err := b.downloadFile(ctx, msg.Voice.FileID, "voice-"+msg.Voice.FileUniqueID+".ogg")
		if err != nil {
			slog.Warn("telegram: voice download failed", "error", err)
			parts = append(parts, fmt.Sprintf("[Voice, %ds — could not download]", msg.Voice.Duration))
		} else {
			parts = append(parts, fmt.Sprintf("[Voice, %ds (OGG/Opus): %s]", msg.Voice.Duration, path))
		}
	}

	// Audio files.
	if msg.Audio != nil {
		name := msg.Audio.FileName
		if name == "" {
			name = "audio-" + msg.Audio.FileUniqueID
		}
		path, err := b.downloadFile(ctx, msg.Audio.FileID, name)
		if err != nil {
			slog.Warn("telegram: audio download failed", "error", err)
			parts = append(parts, fmt.Sprintf("[Audio '%s', %ds — could not download]", msg.Audio.Title, msg.Audio.Duration))
		} else {
			parts = append(parts, fmt.Sprintf("[Audio '%s', %ds: %s]", msg.Audio.Title, msg.Audio.Duration, path))
		}
	}

	// Documents / arbitrary files.
	if msg.Document != nil {
		name := msg.Document.FileName
		if name == "" {
			name = "file-" + msg.Document.FileUniqueID
		}
		path, err := b.downloadFile(ctx, msg.Document.FileID, name)
		if err != nil {
			slog.Warn("telegram: document download failed", "file", name, "error", err)
			parts = append(parts, fmt.Sprintf("[File '%s' — could not download]", name))
		} else {
			parts = append(parts, fmt.Sprintf("[File '%s': %s]", name, path))
		}
	}

	// Video.
	if msg.Video != nil {
		name := "video-" + msg.Video.FileUniqueID + ".mp4"
		path, err := b.downloadFile(ctx, msg.Video.FileID, name)
		if err != nil {
			slog.Warn("telegram: video download failed", "error", err)
			parts = append(parts, fmt.Sprintf("[Video, %ds — could not download]", msg.Video.Duration))
		} else {
			parts = append(parts, fmt.Sprintf("[Video, %ds: %s]", msg.Video.Duration, path))
		}
	}

	return strings.Join(parts, "\n")
}

// downloadFile downloads a Telegram file by FileID and saves it to b.mediaDir.
// Returns the absolute path to the saved file.
func (b *Bot) downloadFile(ctx context.Context, fileID, filename string) (string, error) {
	file, err := b.api.GetFile(tgbotapi.FileConfig{FileID: fileID})
	if err != nil {
		return "", fmt.Errorf("get file info: %w", err)
	}
	downloadURL, err := b.api.GetFileDirectURL(file.FilePath)
	if err != nil {
		return "", fmt.Errorf("get download url: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download: status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}

	if err := os.MkdirAll(b.mediaDir, 0755); err != nil {
		return "", fmt.Errorf("create media dir: %w", err)
	}
	savePath := filepath.Join(b.mediaDir, filepath.Base(filename))
	if err := os.WriteFile(savePath, data, 0644); err != nil {
		return "", fmt.Errorf("save file: %w", err)
	}

	absPath, err := filepath.Abs(savePath)
	if err != nil {
		return savePath, nil
	}
	return absPath, nil
}

// SendNotification implements the api.Notifier interface by sending to the
// configured default chat ID. Returns an error if no chat ID is set or the bot
// is not connected.
func (b *Bot) SendNotification(_ context.Context, message string) error {
	if b.chatID == 0 {
		return fmt.Errorf("telegram: no default chat ID configured")
	}
	if b.api == nil {
		return fmt.Errorf("telegram: bot not connected")
	}
	b.send(b.chatID, message)
	return nil
}

// OpenProactiveThread posts a proactive check's message in the chat
// (TELEGRAM_CHAT_ID; target is "telegram"). A Telegram chat is one thread,
// so a chat that is running something or waiting on a yes is not
// interrupted: the check fails and its items come back after the cooldown.
func (b *Bot) OpenProactiveThread(_ context.Context, _ string, report, message string, plan bool) error {
	if b.chatID == 0 {
		return fmt.Errorf("telegram: no default chat ID configured")
	}
	if b.api == nil {
		return fmt.Errorf("telegram: bot not connected")
	}
	chatID := strconv.FormatInt(b.chatID, 10)
	conv := b.threadManager.GetOrCreate(chatID)
	if st := conv.GetState(); st == thread.StateExecuting || st == thread.StateConfirming {
		return fmt.Errorf("telegram: the chat is busy (%s)", st)
	}
	b.send(b.chatID, message)
	conv.AddAlertMessage(report)
	conv.AddMessage("assistant", message)
	if plan {
		conv.SetPlan(message)
	}
	return nil
}

// StartProactiveRun posts intro in the chat and runs message as a session
// at once (the weekly retrospective), reporting there. A busy chat is not
// interrupted.
func (b *Bot) StartProactiveRun(_ context.Context, _ string, intro, message string) (string, string, error) {
	if b.chatID == 0 {
		return "", "", fmt.Errorf("telegram: no default chat ID configured")
	}
	if b.api == nil {
		return "", "", fmt.Errorf("telegram: bot not connected")
	}
	chatID := strconv.FormatInt(b.chatID, 10)
	conv := b.threadManager.GetOrCreate(chatID)
	if st := conv.GetState(); st == thread.StateExecuting || st == thread.StateConfirming {
		return "", "", fmt.Errorf("telegram: the chat is busy (%s)", st)
	}
	b.send(b.chatID, intro)
	conv.AddMessage("assistant", intro)
	conv.AddMessage("user", message)
	if id := b.engine.RunNow(context.Background(), chatID, conv); id != "" {
		return id, "", nil
	}
	return "", "", fmt.Errorf("the run did not start (see the chat)")
}

// OpenProposalThread posts a proposal for review in the chat. A Telegram
// chat has no threads to answer in: it is decided with /proposal.
func (b *Bot) OpenProposalThread(_ context.Context, _ string, message string) (string, error) {
	if b.chatID == 0 {
		return "", fmt.Errorf("telegram: no default chat ID configured")
	}
	if b.api == nil {
		return "", fmt.Errorf("telegram: bot not connected")
	}
	b.send(b.chatID, strings.Replace(message, "Reply **yes** to apply it, or **no** and why to reject it (", "Decide it with (", 1))
	return "", nil
}

func (b *Bot) send(chatID int64, text string) {
	if b.api == nil {
		return
	}
	// Telegram refuses a message over 4096 characters: send it in parts.
	if parts := splitMessage(text, telegramMaxLen); len(parts) > 1 {
		for _, p := range parts {
			b.send(chatID, p)
		}
		return
	}
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = tgbotapi.ModeMarkdown
	_, err := b.api.Send(msg)
	if err != nil && isParseError(err) {
		// Legacy Markdown rejects a stray _ or * (GH_TOKEN, a path, a
		// model's reply): send it as plain text rather than not at all.
		plain := tgbotapi.NewMessage(chatID, plainText(text))
		_, err = b.api.Send(plain)
	}
	if err != nil {
		slog.Error("telegram: failed to send message", "error", err)
	}
}

const telegramMaxLen = 4000 // under Telegram's 4096, leaving room for markup

// splitMessage cuts s into parts of at most max runes, at a line break
// where there is one.
func splitMessage(s string, max int) []string {
	r := []rune(s)
	if len(r) <= max {
		return []string{s}
	}
	var parts []string
	for len(r) > max {
		cut := max
		for i := max; i > max/2; i-- {
			if r[i] == '\n' {
				cut = i
				break
			}
		}
		parts = append(parts, string(r[:cut]))
		r = r[cut:]
		if len(r) > 0 && r[0] == '\n' {
			r = r[1:]
		}
	}
	return append(parts, string(r))
}

// isParseError reports Telegram refusing a message's Markdown.
func isParseError(err error) bool {
	return strings.Contains(err.Error(), "can't parse entities") || strings.Contains(err.Error(), "can't find end of the entity")
}

// plainText is a Markdown reply without its markup, for a plain-text resend.
func plainText(s string) string {
	return strings.NewReplacer("**", "", "\\_", "_", "\\*", "*", "`", "").Replace(s)
}

// uploadOutputFiles sends _send/ files as Telegram documents.
func (b *Bot) uploadOutputFiles(chatID int64, session *agent.Session) {
	for _, f := range session.OutputFiles {
		fileBytes := tgbotapi.FileBytes{Name: f.Name, Bytes: f.Data}
		doc := tgbotapi.NewDocument(chatID, fileBytes)
		doc.Caption = f.Name
		if _, err := b.api.Send(doc); err != nil {
			slog.Error("telegram: failed to send file", "file", f.Name, "error", err)
		} else {
			slog.Info("telegram: sent file", "file", f.Name)
		}
	}
}

// FormatIteration formats a single iteration result for Telegram. Commit
// hashes are wrapped in Markdown backticks since telegram sends with
// ParseMode = tgbotapi.ModeMarkdown.
func FormatIteration(iter agent.IterationResult) string {
	return botcommon.FormatIterationCore(iter, true)
}

// FormatFinalResult formats the final session summary for Telegram.
func FormatFinalResult(session *agent.Session) string {
	sb := botcommon.FormatStatusLine(session)
	if len(session.OutputFiles) > 0 {
		sb += fmt.Sprintf("\n\n%d file(s) attached", len(session.OutputFiles))
	}
	sb += botcommon.FormatWarningsSuffix(session)
	return sb
}
