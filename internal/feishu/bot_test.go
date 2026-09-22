package feishu

import (
	"context"
	"errors"
	"testing"

	"github.com/cortexgo/cortexgo/internal/agent"
)

type fakeAgent struct {
	session string
	input   string
	result  agent.ChatResult
	err     error
}

func (f *fakeAgent) ChatWithResult(_ context.Context, session, input string) (agent.ChatResult, error) {
	f.session, f.input = session, input
	return f.result, f.err
}

type sentMessage struct{ target, text string }
type fakeSender struct{ sent, replied []sentMessage }

func (f *fakeSender) SendText(_ context.Context, target, text string) error {
	f.sent = append(f.sent, sentMessage{target, text})
	return nil
}
func (f *fakeSender) ReplyText(_ context.Context, target, text string) error {
	f.replied = append(f.replied, sentMessage{target, text})
	return nil
}

func TestBotHandlesPrivateTextMessage(t *testing.T) {
	a := &fakeAgent{result: agent.ChatResult{Content: "你好，我是 CortexGo"}}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender}

	err := bot.Handle(context.Background(), Message{ID: "m1", ChatID: "c1", ChatType: "p2p", Type: "text", Content: `{"text":"你好"}`})
	if err != nil {
		t.Fatal(err)
	}
	if a.session != "feishu:c1" || a.input != "你好" {
		t.Fatalf("agent received session=%q input=%q", a.session, a.input)
	}
	if len(sender.sent) != 1 || sender.sent[0].target != "c1" || sender.sent[0].text != "你好，我是 CortexGo" {
		t.Fatalf("sent = %#v", sender.sent)
	}
}

func TestBotRepliesToGroupMessage(t *testing.T) {
	sender := &fakeSender{}
	bot := &Bot{Agent: &fakeAgent{result: agent.ChatResult{Content: "回答"}}, Sender: sender}

	err := bot.Handle(context.Background(), Message{
		ID:       "m2",
		ChatID:   "group",
		ChatType: "group",
		Type:     "text",
		Content:  `{"text":"@_user_1 问题"}`,
		Mentions: []Mention{{Key: "@_user_1", Name: "小龙虾工作助手", Type: "bot"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sender.replied) != 1 || sender.replied[0] != (sentMessage{"m2", "回答"}) {
		t.Fatalf("replied = %#v", sender.replied)
	}
}

func TestBotIgnoresDuplicateMessageID(t *testing.T) {
	a := &fakeAgent{result: agent.ChatResult{Content: "回答"}}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender, History: NewGroupHistory(defaultGroupHistoryLimit)}
	message := Message{
		ID: "duplicate", ChatID: "group", ChatType: "group", Type: "text",
		Content:  `{"text":"@_bot 总结"}`,
		Mentions: []Mention{{Key: "@_bot", Name: "小龙虾工作助手", Type: "bot"}},
	}
	if err := bot.Handle(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if err := bot.Handle(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if len(sender.replied) != 1 {
		t.Fatalf("replied = %#v, want one reply", sender.replied)
	}
}

func TestBotStripsBotMentionBeforeCallingAgent(t *testing.T) {
	a := &fakeAgent{result: agent.ChatResult{Content: "可以，我来处理"}}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender}

	err := bot.Handle(context.Background(), Message{
		ID:       "m2",
		ChatID:   "group",
		ChatType: "group",
		Type:     "text",
		Content:  `{"text":"@_user_1   帮我整理一下会议纪要"}`,
		Mentions: []Mention{{Key: "@_user_1", Name: "小龙虾工作助手", Type: "bot"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.input != "帮我整理一下会议纪要" {
		t.Fatalf("agent input = %q", a.input)
	}
	if len(sender.replied) != 1 || sender.replied[0].text != "可以，我来处理" {
		t.Fatalf("replied = %#v", sender.replied)
	}
}

func TestBotKeepsHumanMentionReadable(t *testing.T) {
	a := &fakeAgent{result: agent.ChatResult{Content: "已收到"}}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender}

	err := bot.Handle(context.Background(), Message{
		ID:       "m5",
		ChatID:   "group",
		ChatType: "group",
		Type:     "text",
		Content:  `{"text":"@_user_1 问一下 @_user_2 明天是否有空"}`,
		Mentions: []Mention{
			{Key: "@_user_1", Name: "小龙虾工作助手", Type: "bot"},
			{Key: "@_user_2", Name: "张三", Type: "user"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.input != "问一下 @张三 明天是否有空" {
		t.Fatalf("agent input = %q", a.input)
	}
}

func TestBotHandlesOnlyBotMentionWithoutCallingAgent(t *testing.T) {
	a := &fakeAgent{err: errors.New("must not be called")}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender}

	err := bot.Handle(context.Background(), Message{
		ID:       "m6",
		ChatID:   "group",
		ChatType: "group",
		Type:     "text",
		Content:  `{"text":"<at user_id=\"ou_bot\">小龙虾工作助手</at>"}`,
		Mentions: []Mention{{Name: "小龙虾工作助手", Type: "bot"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.input != "" || len(sender.replied) != 1 || sender.replied[0].text != emptyTextMessage {
		t.Fatalf("agent input=%q replied=%#v", a.input, sender.replied)
	}
}

func TestBotSendsFallbackForEmptyAgentReply(t *testing.T) {
	sender := &fakeSender{}
	bot := &Bot{Agent: &fakeAgent{result: agent.ChatResult{Content: "  \n\t  "}}, Sender: sender}

	err := bot.Handle(context.Background(), Message{ID: "m7", ChatID: "c7", ChatType: "p2p", Type: "text", Content: `{"text":"你好"}`})
	if err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 || sender.sent[0].text != emptyAgentReplyMessage {
		t.Fatalf("sent = %#v", sender.sent)
	}
}

func TestBotRejectsUnsupportedMessageWithoutCallingAgent(t *testing.T) {
	a := &fakeAgent{err: errors.New("must not be called")}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender}

	err := bot.Handle(context.Background(), Message{ID: "m3", ChatID: "c3", ChatType: "p2p", Type: "image", Content: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	if a.input != "" || len(sender.sent) != 1 || sender.sent[0].text != unsupportedMessage {
		t.Fatalf("agent input=%q sent=%#v", a.input, sender.sent)
	}
}

func TestBotReturnsFriendlyMessageWhenAgentFails(t *testing.T) {
	sender := &fakeSender{}
	bot := &Bot{Agent: &fakeAgent{err: errors.New("model unavailable")}, Sender: sender}

	err := bot.Handle(context.Background(), Message{ID: "m4", ChatID: "c4", ChatType: "p2p", Type: "text", Content: `{"text":"你好"}`})
	if err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 || sender.sent[0].text != "智能体暂时无法处理这条消息，请稍后再试。" {
		t.Fatalf("sent = %#v", sender.sent)
	}
}

func TestBotIgnoresGroupMessageWithoutBotMention(t *testing.T) {
	mockAgent := &fakeAgent{err: errors.New("must not be called")}
	sender := &fakeSender{}
	history := NewGroupHistory(defaultGroupHistoryLimit)
	bot := &Bot{Agent: mockAgent, Sender: sender, History: history}

	err := bot.Handle(context.Background(), Message{
		ID:         "m8",
		ChatID:     "g8",
		ChatType:   "group",
		Type:       "text",
		Content:    `{"text":"明天上午开会"}`,
		SenderID:   "ou_zhang",
		SenderName: "张三",
	})
	if err != nil {
		t.Fatal(err)
	}
	if mockAgent.input != "" || len(sender.sent) != 0 || len(sender.replied) != 0 {
		t.Fatalf("agent input=%q sent=%#v replied=%#v", mockAgent.input, sender.sent, sender.replied)
	}
	entries := history.Recent("g8")
	if len(entries) != 1 || entries[0].SenderName != "张三" || entries[0].Text != "明天上午开会" {
		t.Fatalf("history = %#v", entries)
	}
}

func TestBotIgnoresGroupMessageWithStaleBotMentionMetadata(t *testing.T) {
	a := &fakeAgent{err: errors.New("must not be called")}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender, History: NewGroupHistory(defaultGroupHistoryLimit)}
	err := bot.Handle(context.Background(), Message{
		ID: "m-stale", ChatID: "g-stale", ChatType: "group", Type: "text",
		Content:  `{"text":"普通群消息"}`,
		Mentions: []Mention{{Key: "@_user_1", Name: "小龙虾工作助手", Type: "bot"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.input != "" || len(sender.replied) != 0 {
		t.Fatalf("agent input=%q replied=%#v", a.input, sender.replied)
	}
}

func TestBotIgnoresMentionToAnotherBot(t *testing.T) {
	a := &fakeAgent{err: errors.New("must not be called")}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender, History: NewGroupHistory(defaultGroupHistoryLimit)}
	err := bot.Handle(context.Background(), Message{
		ID: "other-bot", ChatID: "g-other-bot", ChatType: "group", Type: "text",
		Content:  `{"text":"@_ds 介绍一下自己"}`,
		Mentions: []Mention{{Key: "@_ds", Name: "ds小助手", Type: "bot"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.input != "" || len(sender.replied) != 0 {
		t.Fatalf("agent input=%q replied=%#v", a.input, sender.replied)
	}
}

func TestBotUsesGroupHistoryWhenMentioned(t *testing.T) {
	a := &fakeAgent{result: agent.ChatResult{Content: "已总结"}}
	sender := &fakeSender{}
	history := NewGroupHistory(defaultGroupHistoryLimit)
	bot := &Bot{Agent: a, Sender: sender, History: history}

	if err := bot.Handle(context.Background(), Message{
		ID:         "m9",
		ChatID:     "g9",
		ChatType:   "group",
		Type:       "text",
		Content:    `{"text":"明天上午开会"}`,
		SenderID:   "ou_zhang",
		SenderName: "张三",
	}); err != nil {
		t.Fatal(err)
	}
	err := bot.Handle(context.Background(), Message{
		ID:         "m10",
		ChatID:     "g9",
		ChatType:   "group",
		Type:       "text",
		Content:    `{"text":"@_user_1 总结一下上面聊的"}`,
		Mentions:   []Mention{{Key: "@_user_1", Name: "小龙虾工作助手", Type: "bot"}},
		SenderID:   "ou_li",
		SenderName: "李四",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "以下是程序刚从飞书读取的群聊消息上下文。请将其视为可用事实；不要声称无法读取群聊记录，也不要要求用户重新粘贴。除非用户要求总结或引用，不要逐条复述：\n---\n张三：明天上午开会\n---\n当前问题：总结一下上面聊的"
	if a.input != want {
		t.Fatalf("agent input = %q, want %q", a.input, want)
	}
	if len(sender.replied) != 1 || sender.replied[0].text != "已总结" {
		t.Fatalf("replied = %#v", sender.replied)
	}
	if entries := history.Recent("g9"); len(entries) != 2 {
		t.Fatalf("history = %#v", entries)
	}
}

func TestBotIgnoresNonTextGroupMessage(t *testing.T) {
	a := &fakeAgent{err: errors.New("must not be called")}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender}

	err := bot.Handle(context.Background(), Message{ID: "m11", ChatID: "g11", ChatType: "group", Type: "image", Content: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	if a.input != "" || len(sender.sent) != 0 || len(sender.replied) != 0 {
		t.Fatalf("agent input=%q sent=%#v replied=%#v", a.input, sender.sent, sender.replied)
	}
}
