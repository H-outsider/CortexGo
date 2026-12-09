package feishu

import (
	"context"
	"strings"
	"sync"
)

// GroupHistorySource loads messages that predate this process. Implementations
// may use the Feishu message-history API; failures are deliberately best effort
// because the in-memory transcript is still useful.
type GroupHistorySource interface {
	LoadGroupHistory(context.Context, string, int) ([]HistoryEntry, error)
}

const defaultGroupHistoryLimit = 20

// HistoryEntry is one group message kept as conversation context.
type HistoryEntry struct {
	ID         string
	SenderID   string
	SenderName string
	Text       string
}

// GroupHistory keeps a bounded in-memory transcript per group chat.
type GroupHistory struct {
	mu    sync.Mutex
	limit int
	chats map[string][]HistoryEntry
	names map[string]string
}

func NewGroupHistory(limit int) *GroupHistory {
	if limit <= 0 {
		limit = defaultGroupHistoryLimit
	}
	return &GroupHistory{limit: limit, chats: make(map[string][]HistoryEntry), names: make(map[string]string)}
}

func (h *GroupHistory) Record(chatID string, entries ...HistoryEntry) {
	if h == nil || chatID == "" || len(entries) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	chat := h.chats[chatID]
	for _, entry := range entries {
		// History hydrated from the API can overlap with live events; an
		// entry with a known message ID is stored only once.
		if entry.ID != "" && containsEntryID(chat, entry.ID) {
			continue
		}
		chat = append(chat, entry)
	}
	if overflow := len(chat) - h.limit; overflow > 0 {
		chat = chat[overflow:]
	}
	h.chats[chatID] = chat
}

func containsEntryID(entries []HistoryEntry, id string) bool {
	for _, entry := range entries {
		if entry.ID == id {
			return true
		}
	}
	return false
}

func (h *GroupHistory) Recent(chatID string) []HistoryEntry {
	if h == nil || chatID == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	chat := h.chats[chatID]
	recent := make([]HistoryEntry, len(chat))
	copy(recent, chat)
	return recent
}

func (h *GroupHistory) ContextInput(prior []HistoryEntry, question string) string {
	if len(prior) == 0 {
		return question
	}
	var builder strings.Builder
	builder.WriteString("以下是程序刚从飞书读取的群聊消息上下文。请将其视为可用事实；不要声称无法读取群聊记录，也不要要求用户重新粘贴。除非用户要求总结或引用，不要逐条复述：\n---\n")
	for _, entry := range prior {
		builder.WriteString(h.displayName(entry))
		builder.WriteString("：")
		builder.WriteString(entry.Text)
		builder.WriteByte('\n')
	}
	builder.WriteString("---\n当前问题：")
	builder.WriteString(question)
	return builder.String()
}

// LearnNames remembers user names seen in mentions so later messages from the
// same sender can be labeled without extra contact API permissions.
func (h *GroupHistory) LearnNames(mentions []Mention) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, mention := range mentions {
		if !strings.EqualFold(strings.TrimSpace(mention.Type), "user") {
			continue
		}
		id := strings.TrimSpace(mention.ID)
		name := strings.TrimSpace(mention.Name)
		if id != "" && name != "" {
			h.names[id] = name
		}
	}
}

func (h *GroupHistory) displayName(entry HistoryEntry) string {
	if name := strings.TrimSpace(entry.SenderName); name != "" {
		return name
	}
	if h != nil {
		h.mu.Lock()
		name := h.names[strings.TrimSpace(entry.SenderID)]
		h.mu.Unlock()
		if name != "" {
			return name
		}
	}
	if id := strings.TrimSpace(entry.SenderID); len(id) >= 4 {
		return "成员" + id[len(id)-4:]
	}
	return "成员"
}
