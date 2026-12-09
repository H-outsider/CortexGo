// Package feishu connects CortexGo agents to Feishu application bots.
package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
	"github.com/cortexgo/cortexgo/internal/tenant"
)

const unsupportedMessage = "目前只支持文本消息，请发送文字。"
const emptyTextMessage = "我在，请直接告诉我想让我帮你做什么。"
const emptyAgentReplyMessage = "我刚才没有生成出有效回复，请换个说法再试一次。"
const defaultBotName = "小龙虾工作助手"

var atTagPattern = regexp.MustCompile(`(?s)<at\b[^>]*>(.*?)</at>`)

// ChatAgent is the part of agent.Agent used by the Feishu adapter.
type ChatAgent interface {
	ChatWithResult(context.Context, string, string) (agent.ChatResult, error)
}

// Sender hides the Feishu SDK behind the two operations used by Bot.
type Sender interface {
	SendText(context.Context, string, string) error
	ReplyText(context.Context, string, string) error
}

// Message contains the small, transport-neutral subset of a Feishu message event.
type Message struct {
	ID       string
	ChatID   string
	ChatType string
	Type     string
	Content  string
	Mentions []Mention

	SenderID   string
	SenderName string
}

// Mention describes one Feishu mention embedded in a text message.
type Mention struct {
	Key  string
	Name string
	Type string
	ID   string
}

// Bot turns Feishu message events into CortexGo conversations.
type Bot struct {
	Agent  ChatAgent
	Sender Sender
	// TenantID identifies the Feishu application tenant. It defaults to
	// "feishu" when unset so its sessions cannot collide with API sessions.
	TenantID string
	History  *GroupHistory
	// HistorySource hydrates History when the bot has just started and has no
	// in-memory messages for a group yet.
	HistorySource GroupHistorySource
	// Logger, if set, records agent failures. Only IDs and the error are
	// logged, never message text.
	Logger *log.Logger

	lifecycleOnce sync.Once
	lifecycleMu   sync.Mutex
	draining      bool
	inflight      sync.WaitGroup
	hardStop      context.Context
	hardCancel    context.CancelFunc

	seenMu       sync.Mutex
	seenMessages map[string]struct{}
	seenOrder    []string // FIFO ring of seenMessages keys
	seenNext     int

	chatMu    sync.Mutex
	chatLocks map[string]*chatLock
}

// maxSeenMessages bounds the duplicate-delivery guard. Feishu redelivers an
// event within minutes, so remembering the most recent IDs is sufficient.
const maxSeenMessages = 4096

type chatLock struct {
	mu   sync.Mutex
	refs int
}

// Handle processes one Feishu message event and sends its response.
func (b *Bot) Handle(ctx context.Context, message Message) error {
	ctx = tenant.WithID(ctx, b.TenantIDOrDefault())
	if b.Agent == nil || b.Sender == nil {
		return errors.New("feishu: bot is not configured")
	}
	if message.ID == "" || message.ChatID == "" {
		return errors.New("feishu: message ID and chat ID are required")
	}
	if !b.claimMessage(message.ID) {
		// Feishu may redeliver an event while the first model request is still
		// running. A message must produce at most one response.
		return nil
	}
	// The SDK dispatches events concurrently. Messages of one chat share an
	// agent session and a history transcript, so handle them one at a time.
	unlock := b.lockChat(message.ChatID)
	defer unlock()
	private := strings.EqualFold(strings.TrimSpace(message.ChatType), "p2p")

	if message.Type != "text" {
		if !private {
			return nil
		}
		return b.Sender.SendText(ctx, message.ChatID, unsupportedMessage)
	}
	text, inputErr := textInput(message.Content, message.Mentions)
	if inputErr != nil {
		if !private {
			return nil
		}
		return b.Sender.SendText(ctx, message.ChatID, unsupportedMessage)
	}

	input := text
	if !private {
		// Group messages are deliberately passive: only an explicit @ mention
		// may reach the agent or produce a reply.
		mentioned := botMentionedInContent(message.Content, message.Mentions, defaultBotName)
		prior := b.History.Recent(message.ChatID)
		if len(prior) == 0 && b.History != nil && b.HistorySource != nil {
			limit := defaultGroupHistoryLimit
			if b.History.limit > 0 {
				limit = b.History.limit
			}
			if loaded, err := b.HistorySource.LoadGroupHistory(ctx, message.ChatID, limit); err == nil {
				for _, entry := range loaded {
					// The current event may already be visible to the history API.
					if entry.ID != "" && entry.ID == message.ID {
						continue
					}
					b.History.Record(message.ChatID, entry)
				}
				prior = b.History.Recent(message.ChatID)
			}
		}
		b.History.LearnNames(message.Mentions)
		if text != "" {
			b.History.Record(message.ChatID, HistoryEntry{
				ID:         message.ID,
				SenderID:   message.SenderID,
				SenderName: message.SenderName,
				Text:       text,
			})
		}
		if !mentioned {
			return nil
		}
		input = b.History.ContextInput(prior, text)
	}

	var reply string
	if text == "" {
		reply = emptyTextMessage
	} else if result, chatErr := b.Agent.ChatWithResult(ctx, "feishu:"+message.ChatID, input); chatErr != nil {
		if b.Logger != nil {
			b.Logger.Printf("feishu: agent failed for message %s in chat %s: %v", message.ID, message.ChatID, chatErr)
		}
		reply = "智能体暂时无法处理这条消息，请稍后再试。"
	} else {
		reply = cleanAgentReply(result.Content)
	}

	// The agent call may have ended because ctx was cancelled (for example at
	// shutdown). Send the reply on its own bounded context so the user still
	// gets an answer, or at least the fallback message.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replySendTimeout)
	defer cancel()
	if private {
		return b.Sender.SendText(sendCtx, message.ChatID, reply)
	}
	return b.Sender.ReplyText(sendCtx, message.ID, reply)
}

// replySendTimeout bounds the final reply, which is sent even when the
// handling context has already been cancelled.
const replySendTimeout = 10 * time.Second

// ErrShuttingDown is returned for events that arrive after Shutdown began.
// Feishu redelivers unacknowledged events, so another instance can take them.
var ErrShuttingDown = errors.New("feishu: bot is shutting down")

func (b *Bot) initLifecycle() {
	b.lifecycleOnce.Do(func() {
		b.hardStop, b.hardCancel = context.WithCancel(context.Background())
	})
}

// begin registers one in-flight event. It fails once Shutdown has started.
func (b *Bot) begin() error {
	b.initLifecycle()
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	if b.draining {
		return ErrShuttingDown
	}
	b.inflight.Add(1)
	return nil
}

// detach returns a context that keeps eventCtx's values but outlives its
// cancellation, ending only when Shutdown's grace period runs out. The SDK
// cancels eventCtx as soon as the connection stops, which would otherwise
// abort every message being answered at that moment.
func (b *Bot) detach(eventCtx context.Context) (context.Context, context.CancelFunc) {
	b.initLifecycle()
	ctx, cancel := context.WithCancel(context.WithoutCancel(eventCtx))
	stop := context.AfterFunc(b.hardStop, cancel)
	return ctx, func() { stop(); cancel() }
}

// Shutdown stops accepting events and waits for in-flight ones to finish. If
// ctx ends first, in-flight agent calls are cancelled; their fallback replies
// are still sent, bounded by replySendTimeout. It returns ctx.Err() when the
// grace period was exceeded.
func (b *Bot) Shutdown(ctx context.Context) error {
	b.initLifecycle()
	b.lifecycleMu.Lock()
	b.draining = true
	b.lifecycleMu.Unlock()

	done := make(chan struct{})
	go func() { b.inflight.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		b.hardCancel()
		select {
		case <-done:
		case <-time.After(replySendTimeout + time.Second):
		}
		return ctx.Err()
	}
}

func (b *Bot) TenantIDOrDefault() string {
	if strings.TrimSpace(b.TenantID) == "" {
		return "feishu"
	}
	return strings.TrimSpace(b.TenantID)
}

func (b *Bot) claimMessage(messageID string) bool {
	b.seenMu.Lock()
	defer b.seenMu.Unlock()
	if b.seenMessages == nil {
		b.seenMessages = make(map[string]struct{}, maxSeenMessages)
		b.seenOrder = make([]string, 0, maxSeenMessages)
	}
	if _, exists := b.seenMessages[messageID]; exists {
		return false
	}
	// Keep memory bounded over a long-running connection by forgetting the
	// oldest ID. Evicting an arbitrary key could drop a message that is still
	// inside Feishu's redelivery window.
	if len(b.seenOrder) < maxSeenMessages {
		b.seenOrder = append(b.seenOrder, messageID)
	} else {
		delete(b.seenMessages, b.seenOrder[b.seenNext])
		b.seenOrder[b.seenNext] = messageID
		b.seenNext = (b.seenNext + 1) % maxSeenMessages
	}
	b.seenMessages[messageID] = struct{}{}
	return true
}

// lockChat serializes work for one chat and returns the matching unlock. The
// lock entry is removed once no handler holds or waits for it, so the map only
// contains chats with in-flight messages.
func (b *Bot) lockChat(chatID string) func() {
	b.chatMu.Lock()
	if b.chatLocks == nil {
		b.chatLocks = make(map[string]*chatLock)
	}
	lock := b.chatLocks[chatID]
	if lock == nil {
		lock = &chatLock{}
		b.chatLocks[chatID] = lock
	}
	lock.refs++
	b.chatMu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		b.chatMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(b.chatLocks, chatID)
		}
		b.chatMu.Unlock()
	}
}

// botMentionedInContent requires both Feishu's mention metadata and the
// corresponding marker in the raw message body. Some event payloads include
// stale/over-broad mention metadata; checking the body prevents ordinary group
// messages from reaching the agent.
func botMentionedInContent(raw string, mentions []Mention, expectedName string) bool {
	for _, mention := range mentions {
		if !strings.EqualFold(strings.TrimSpace(mention.Type), "bot") {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(mention.Name), strings.TrimSpace(expectedName)) {
			continue
		}
		key := strings.TrimSpace(mention.Key)
		if key != "" && strings.Contains(raw, key) {
			return true
		}
		if key == "" && strings.Contains(raw, "<at") {
			return true
		}
	}
	return false
}

func textInput(raw string, mentions []Mention) (string, error) {
	var content struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &content); err != nil {
		return "", err
	}
	return cleanFeishuText(content.Text, mentions), nil
}

func cleanFeishuText(text string, mentions []Mention) string {
	text = html.UnescapeString(text)
	for _, mention := range mentions {
		key := strings.TrimSpace(mention.Key)
		if key == "" {
			continue
		}
		text = strings.ReplaceAll(text, key, mentionReplacement(mention))
	}
	text = atTagPattern.ReplaceAllStringFunc(text, func(raw string) string {
		parts := atTagPattern.FindStringSubmatch(raw)
		if len(parts) < 2 {
			return " "
		}
		name := strings.TrimSpace(html.UnescapeString(parts[1]))
		if name == "" || isBotMentionName(name, mentions) {
			return " "
		}
		return "@" + name
	})
	return normalizeChatWhitespace(text)
}

func mentionReplacement(mention Mention) string {
	if strings.EqualFold(mention.Type, "bot") {
		return " "
	}
	name := strings.TrimSpace(mention.Name)
	if name == "" {
		return " "
	}
	return "@" + name
}

func isBotMentionName(name string, mentions []Mention) bool {
	for _, mention := range mentions {
		if strings.EqualFold(mention.Type, "bot") && strings.TrimSpace(mention.Name) == name {
			return true
		}
	}
	return false
}

func normalizeChatWhitespace(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	normalized := lines[:0]
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			normalized = append(normalized, line)
		}
	}
	return strings.Join(normalized, "\n")
}

func cleanAgentReply(content string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return emptyAgentReplyMessage
	}
	return plainTextForChat(content)
}

func textContent(text string) (string, error) {
	content, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return "", fmt.Errorf("feishu: encode text: %w", err)
	}
	return string(content), nil
}
