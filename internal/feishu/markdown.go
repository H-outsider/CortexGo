package feishu

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	imagePattern           = regexp.MustCompile(`(?s)!\[([^\]]*)\]\(([^)\s]+)\)`)
	linkPattern            = regexp.MustCompile(`(?s)\[([^\]]+)\]\(([^)\s]+)\)`)
	strikethroughPattern   = regexp.MustCompile(`(?s)~~(.+?)~~`)
	boldPattern            = regexp.MustCompile(`(?s)\*\*(.+?)\*\*`)
	boldUnderscorePattern  = regexp.MustCompile(`(?s)__(.+?)__`)
	inlineCodePattern      = regexp.MustCompile("`([^`\n]+)`")
	italicPattern          = regexp.MustCompile(`(^|[^\w*])\*([^*\n]+)\*([^\w*]|$)`)
	headingPattern         = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	blockquotePattern      = regexp.MustCompile(`(?m)^>\s?`)
	bulletPattern          = regexp.MustCompile(`(?m)^[-*+]\s+`)
	escapedPattern         = regexp.MustCompile(`\\([\\*_~\[\]()#>+])`)
	codePlaceholderPattern = regexp.MustCompile("\x00[0-9]+\x00")
)

const codePlaceholderDelim = "\x00"

// plainTextForChat converts common Markdown syntax to text that stays readable
// in Feishu's plain-text message bubbles. It keeps code content and only
// removes the markup around it.
func plainTextForChat(content string) string {
	content = strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(content, "\n")
	converted := make([]string, 0, len(lines))
	inFence := false
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			converted = append(converted, line)
			continue
		}
		if isMarkdownRule(line) || isTableSeparator(line) {
			continue
		}
		line = convertTableRow(line)
		line = convertInlineMarkdown(line)
		line = headingPattern.ReplaceAllString(line, "")
		line = blockquotePattern.ReplaceAllString(line, "")
		line = bulletPattern.ReplaceAllString(line, "• ")
		converted = append(converted, line)
	}
	return strings.TrimSpace(strings.Join(converted, "\n"))
}

// convertInlineMarkdown strips inline markup. Code span contents are kept
// verbatim: identifiers such as __init__, **kwargs or C:\\path must not be
// read as emphasis or escapes. Spans are swapped for NUL-delimited
// placeholders while the other rules run, so emphasis that wraps a code span
// ("**run `go test`**") is still removed.
func convertInlineMarkdown(line string) string {
	if !strings.ContainsAny(line, "*_~[\\`") {
		return line
	}
	var code []string
	if strings.Contains(line, "`") && !strings.Contains(line, codePlaceholderDelim) {
		line = inlineCodePattern.ReplaceAllStringFunc(line, func(span string) string {
			code = append(code, span[1:len(span)-1])
			return codePlaceholderDelim + strconv.Itoa(len(code)-1) + codePlaceholderDelim
		})
	}
	line = imagePattern.ReplaceAllString(line, "$1（$2）")
	line = linkPattern.ReplaceAllString(line, "$1（$2）")
	line = strikethroughPattern.ReplaceAllString(line, "$1")
	line = boldPattern.ReplaceAllString(line, "$1")
	line = boldUnderscorePattern.ReplaceAllString(line, "$1")
	// italicPattern consumes the character on each side of a match, so
	// adjacent spans such as "*a* *b*" need another pass.
	for strings.Contains(line, "*") {
		next := italicPattern.ReplaceAllString(line, "$1$2$3")
		if next == line {
			break
		}
		line = next
	}
	line = escapedPattern.ReplaceAllString(line, "$1")
	if len(code) == 0 {
		return line
	}
	return codePlaceholderPattern.ReplaceAllStringFunc(line, func(placeholder string) string {
		index, err := strconv.Atoi(strings.Trim(placeholder, codePlaceholderDelim))
		if err != nil || index < 0 || index >= len(code) {
			return placeholder
		}
		return code[index]
	})
}

func isMarkdownRule(line string) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 {
		return false
	}
	for _, r := range trimmed {
		switch r {
		case '-', '*', '_', ' ':
		default:
			return false
		}
	}
	return strings.Count(trimmed, "-")+strings.Count(trimmed, "*")+strings.Count(trimmed, "_") >= 3
}

func isTableSeparator(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.Contains(trimmed, "|") {
		return false
	}
	for _, r := range trimmed {
		switch r {
		case '|', '-', ':', ' ':
		default:
			return false
		}
	}
	return strings.Contains(trimmed, "-")
}

func convertTableRow(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "|") {
		return line
	}
	trimmed = strings.TrimSuffix(strings.TrimPrefix(trimmed, "|"), "|")
	cells := strings.Split(trimmed, "|")
	for i, cell := range cells {
		cells[i] = strings.TrimSpace(cell)
	}
	return strings.Join(cells, " | ")
}
