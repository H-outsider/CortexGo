package feishu

import (
	"fmt"
	"strings"
	"testing"
)

func TestGroupHistoryKeepsRecentEntries(t *testing.T) {
	history := NewGroupHistory(3)
	for i := 0; i < 5; i++ {
		history.Record("chat", HistoryEntry{
			SenderID:   fmt.Sprintf("ou_%d", i),
			SenderName: fmt.Sprintf("成员%d", i),
			Text:       fmt.Sprintf("消息%d", i),
		})
	}
	entries := history.Recent("chat")
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}
	if entries[0].Text != "消息2" || entries[2].Text != "消息4" {
		t.Fatalf("entries = %#v", entries)
	}
}

func TestGroupHistoryNilIsSafe(t *testing.T) {
	var history *GroupHistory
	history.Record("chat", HistoryEntry{Text: "hello"})
	if entries := history.Recent("chat"); len(entries) != 0 {
		t.Fatalf("entries = %#v", entries)
	}
}

func TestGroupContextInputUsesFallbackName(t *testing.T) {
	history := NewGroupHistory(defaultGroupHistoryLimit)
	input := history.ContextInput([]HistoryEntry{{SenderID: "ou_ab12cd34", Text: "收到"}}, "总结")
	want := "以下是程序刚从飞书读取的群聊消息上下文。请将其视为可用事实；不要声称无法读取群聊记录，也不要要求用户重新粘贴。除非用户要求总结或引用，不要逐条复述：\n---\n成员cd34：收到\n---\n当前问题：总结"
	if input != want {
		t.Fatalf("input = %q, want %q", input, want)
	}
}

func TestGroupHistoryLearnsNamesFromMentions(t *testing.T) {
	history := NewGroupHistory(defaultGroupHistoryLimit)
	history.LearnNames([]Mention{{ID: "ou_zhang", Name: "张三", Type: "user"}})
	history.Record("chat", HistoryEntry{SenderID: "ou_zhang", Text: "明天见"})
	input := history.ContextInput(history.Recent("chat"), "总结")
	if !strings.Contains(input, "张三：明天见") {
		t.Fatalf("input = %q", input)
	}
}
