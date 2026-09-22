package feishu

import "testing"

func TestPlainTextForChatStripsMarkdown(t *testing.T) {
	input := "# 标题\n\n**加粗** 和 *斜体* 以及 `code`\n\n> 引用\n\n- 项目一\n- 项目二\n\n~~删除~~\n\n[链接](https://example.com)\n\n---\n"
	want := "标题\n\n加粗 和 斜体 以及 code\n\n引用\n\n• 项目一\n• 项目二\n\n删除\n\n链接（https://example.com）"
	if got := plainTextForChat(input); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestPlainTextForChatKeepsFencedCodeWithoutMarkers(t *testing.T) {
	input := "说明：\n```go\nfmt.Println(\"hi\")\n```\n结束"
	want := "说明：\nfmt.Println(\"hi\")\n结束"
	if got := plainTextForChat(input); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestPlainTextForChatSimplifiesTables(t *testing.T) {
	input := "| 名称 | 数值 |\n| --- | --- |\n| CPU | 90% |\n"
	want := "名称 | 数值\nCPU | 90%"
	if got := plainTextForChat(input); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestCleanAgentReplyConvertsMarkdown(t *testing.T) {
	if got := cleanAgentReply("**完成**：已处理。"); got != "完成：已处理。" {
		t.Fatalf("got %q", got)
	}
}

func TestPlainTextForChatHandlesDeepSeekStyleReply(t *testing.T) {
	input := "我可以帮你做这些事：\n\n- **查时间/日期**：比如现在几点、今天周几、本周安排参考\n- **信息整理**：把零散内容汇总成要点、提纲或表格\n- 查一下**现在时间/今天日期**"
	want := "我可以帮你做这些事：\n\n• 查时间/日期：比如现在几点、今天周几、本周安排参考\n• 信息整理：把零散内容汇总成要点、提纲或表格\n• 查一下现在时间/今天日期"
	if got := plainTextForChat(input); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}
