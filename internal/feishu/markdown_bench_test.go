package feishu

import (
	"strings"
	"testing"
)

var benchmarkReply = strings.Repeat("## 结论\n\n这是一个普通的段落，没有任何标记，只是一些中文说明文字。\n"+
	"- **要点一**：使用 `go test ./...` 验证\n- 要点二：参考 [文档](https://example.com/docs)\n\n"+
	"| 名称 | 数值 |\n| --- | --- |\n| CPU | 90% |\n\n```go\nfmt.Println(\"hi\")\n```\n", 8)

func BenchmarkPlainTextForChat(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(benchmarkReply)))
	for i := 0; i < b.N; i++ {
		_ = plainTextForChat(benchmarkReply)
	}
}
