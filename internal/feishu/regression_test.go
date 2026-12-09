package feishu

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cortexgo/cortexgo/internal/agent"
)

type staticHistorySource struct {
	entries []HistoryEntry
	calls   int32
}

func (s *staticHistorySource) LoadGroupHistory(context.Context, string, int) ([]HistoryEntry, error) {
	atomic.AddInt32(&s.calls, 1)
	return append([]HistoryEntry(nil), s.entries...), nil
}

// Hydrated history may already contain a message that is delivered live
// afterwards; it must not appear twice in the prompt context.
func TestBotDoesNotDuplicateHydratedMessage(t *testing.T) {
	a := &fakeAgent{result: agent.ChatResult{Content: "ok"}}
	history := NewGroupHistory(defaultGroupHistoryLimit)
	source := &staticHistorySource{entries: []HistoryEntry{
		{ID: "h1", SenderName: "张三", Text: "早上好"},
		{ID: "m2", SenderName: "李四", Text: "明天开会"},
	}}
	bot := &Bot{Agent: a, Sender: &fakeSender{}, History: history, HistorySource: source}
	ctx := context.Background()
	if err := bot.Handle(ctx, Message{ID: "m1", ChatID: "g", ChatType: "group", Type: "text", Content: `{"text":"大家好"}`, SenderName: "王五"}); err != nil {
		t.Fatal(err)
	}
	if err := bot.Handle(ctx, Message{ID: "m2", ChatID: "g", ChatType: "group", Type: "text", Content: `{"text":"明天开会"}`, SenderName: "李四"}); err != nil {
		t.Fatal(err)
	}
	if err := bot.Handle(ctx, Message{
		ID: "m3", ChatID: "g", ChatType: "group", Type: "text",
		Content:  `{"text":"@_bot 总结"}`,
		Mentions: []Mention{{Key: "@_bot", Name: defaultBotName, Type: "bot"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(a.input, "明天开会"); got != 1 {
		t.Fatalf("message appears %d times in context:\n%s", got, a.input)
	}
	// h1, m2 (hydrated once), m1 and the @ message m3.
	if got := len(history.Recent("g")); got != 4 {
		t.Fatalf("history has %d entries, want 4: %#v", got, history.Recent("g"))
	}
}

// Without an in-memory History, hydration results cannot be stored, so the
// bot used to call the history API on every single group message.
func TestBotSkipsHydrationWithoutHistory(t *testing.T) {
	source := &staticHistorySource{entries: []HistoryEntry{{ID: "h1", Text: "x"}}}
	bot := &Bot{Agent: &fakeAgent{}, Sender: &fakeSender{}, HistorySource: source}
	for i := 0; i < 3; i++ {
		if err := bot.Handle(context.Background(), Message{ID: fmt.Sprint(i), ChatID: "g", ChatType: "group", Type: "text", Content: `{"text":"hi"}`}); err != nil {
			t.Fatal(err)
		}
	}
	if calls := atomic.LoadInt32(&source.calls); calls != 0 {
		t.Fatalf("history source called %d times", calls)
	}
}

func TestPlainTextForChatKeepsInlineCodeLiteral(t *testing.T) {
	cases := map[string]string{
		"调用 `__init__` 方法":      "调用 __init__ 方法",
		"使用 `**kwargs**` 参数":    "使用 **kwargs** 参数",
		"路径 `C:\\\\tmp` 不变":     "路径 C:\\\\tmp 不变",
		"链接 `[a](b)` 保持":        "链接 [a](b) 保持",
		"**粗体** 和 `~~x~~` 混合":   "粗体 和 ~~x~~ 混合",
		"未闭合 `code 与 **粗体**":    "未闭合 `code 与 粗体",
		"两段 `a_b` 与 `c*d*e` 代码": "两段 a_b 与 c*d*e 代码",
		"**运行 `go test`** 即可":   "运行 go test 即可",
		"`*a*` 与 *b*":           "*a* 与 b",
		"空的 `` 反引号":             "空的 `` 反引号",
	}
	for input, want := range cases {
		if got := plainTextForChat(input); got != want {
			t.Errorf("plainTextForChat(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestPlainTextForChatHandlesAdjacentItalics(t *testing.T) {
	if got, want := plainTextForChat("*a* *b* *c*"), "a b c"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A redelivered event must stay deduplicated while newer events arrive. The
// guard used to evict an arbitrary map key once full, so a just-seen message
// could be forgotten after a single newer event.
func TestClaimMessageKeepsRecentIDsWhenFull(t *testing.T) {
	const capacity = 4096
	bot := &Bot{}
	for i := 0; i < capacity; i++ {
		bot.claimMessage(fmt.Sprintf("old-%d", i))
	}
	recent := make([]string, 50)
	for i := range recent {
		recent[i] = fmt.Sprintf("recent-%d", i)
		if !bot.claimMessage(recent[i]) {
			t.Fatalf("first claim of %s failed", recent[i])
		}
	}
	for i := 0; i < capacity-len(recent); i++ {
		bot.claimMessage(fmt.Sprintf("new-%d", i))
	}
	for _, id := range recent {
		if bot.claimMessage(id) {
			t.Fatalf("%s was evicted before %d newer messages arrived", id, capacity)
		}
	}
	if len(bot.seenMessages) > capacity {
		t.Fatalf("seen set grew to %d", len(bot.seenMessages))
	}
	// FIFO eviction: the oldest IDs are the ones that were forgotten.
	if !bot.claimMessage("old-0") {
		t.Fatal("oldest message ID should have been evicted")
	}
}

type concurrencyAgent struct {
	mu      sync.Mutex
	active  map[string]int
	maxSeen int
}

func (a *concurrencyAgent) ChatWithResult(_ context.Context, session, _ string) (agent.ChatResult, error) {
	a.mu.Lock()
	if a.active == nil {
		a.active = map[string]int{}
	}
	a.active[session]++
	if a.active[session] > a.maxSeen {
		a.maxSeen = a.active[session]
	}
	a.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	a.mu.Lock()
	a.active[session]--
	a.mu.Unlock()
	return agent.ChatResult{Content: "ok"}, nil
}

type lockedSender struct {
	mu    sync.Mutex
	count int
}

func (s *lockedSender) SendText(context.Context, string, string) error  { return s.add() }
func (s *lockedSender) ReplyText(context.Context, string, string) error { return s.add() }
func (s *lockedSender) add() error {
	s.mu.Lock()
	s.count++
	s.mu.Unlock()
	return nil
}

// The SDK dispatches events concurrently. Messages in one chat share an agent
// session, so they must be processed one at a time to keep the conversation
// memory coherent. Different chats still run in parallel.
func TestBotSerializesMessagesPerChat(t *testing.T) {
	a := &concurrencyAgent{}
	sender := &lockedSender{}
	bot := &Bot{Agent: a, Sender: sender}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		for _, chat := range []string{"c1", "c2"} {
			wg.Add(1)
			go func(id, chat string) {
				defer wg.Done()
				if err := bot.Handle(context.Background(), Message{ID: id, ChatID: chat, ChatType: "p2p", Type: "text", Content: `{"text":"hi"}`}); err != nil {
					t.Error(err)
				}
			}(fmt.Sprintf("%s-%d", chat, i), chat)
		}
	}
	wg.Wait()
	if a.maxSeen != 1 {
		t.Fatalf("max concurrent calls per session = %d, want 1", a.maxSeen)
	}
	if sender.count != 8 {
		t.Fatalf("sent %d replies, want 8", sender.count)
	}
}
