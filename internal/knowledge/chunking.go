package knowledge

import (
	"fmt"
	"strings"
	"unicode"
)

type ChunkOptions struct {
	MaxCharacters int
	Overlap       int
}

func SplitDocument(document Document, options ChunkOptions) ([]Chunk, error) {
	if strings.TrimSpace(document.ID) == "" {
		return nil, fmt.Errorf("knowledge: document ID is required")
	}
	if strings.TrimSpace(document.Content) == "" && len(document.Pages) == 0 {
		return nil, fmt.Errorf("knowledge: document content is required")
	}
	max := options.MaxCharacters
	if max <= 0 {
		max = 1200
	}
	overlap := options.Overlap
	if overlap < 0 || overlap >= max {
		return nil, fmt.Errorf("knowledge: overlap must be between 0 and max characters")
	}
	source := document.Source
	if source == "" {
		source = document.Metadata["source"]
	}
	type pageContent struct {
		number  int
		content string
	}
	pages := make([]pageContent, 0, len(document.Pages))
	if len(document.Pages) == 0 {
		pages = append(pages, pageContent{content: document.Content})
	} else {
		for _, page := range document.Pages {
			if strings.TrimSpace(page.Content) != "" {
				pages = append(pages, pageContent{number: page.Number, content: page.Content})
			}
		}
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("knowledge: document content is required")
	}
	chunks := make([]Chunk, 0)
	ordinal := 0
	for _, page := range pages {
		runes := []rune(strings.TrimSpace(page.content))
		for start := 0; start < len(runes); {
			end := start + max
			if end > len(runes) {
				end = len(runes)
			}
			if end < len(runes) {
				if boundary := findBoundary(runes, start, end); boundary > start {
					end = boundary
				}
			}
			text := strings.TrimSpace(string(runes[start:end]))
			if text != "" {
				chunks = append(chunks, Chunk{
					ID: fmt.Sprintf("%s:%d", document.ID, ordinal), DocumentID: document.ID,
					Title: document.Title, Text: text, Ordinal: ordinal,
					Source: source, Page: page.number,
					Metadata: cloneMetadata(document.Metadata),
				})
				ordinal++
			}
			if end == len(runes) {
				break
			}
			// A sentence boundary can shorten the window below the overlap;
			// drop the overlap then so the next window always moves forward.
			next := end - overlap
			if next <= start {
				next = end
			}
			start = next
		}
	}
	return chunks, nil
}

// findBoundary returns the last whitespace or sentence-ending position in
// text[start:end], ignoring the first quarter of the window so chunks never
// become too short.
func findBoundary(text []rune, start, end int) int {
	for i := end; i > start+(end-start)/4; i-- {
		if unicode.IsSpace(text[i-1]) || strings.ContainsRune("。！？.!?", text[i-1]) {
			return i
		}
	}
	return end
}
