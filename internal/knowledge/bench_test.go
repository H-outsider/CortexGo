package knowledge

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

var benchWords = []string{
	"agent", "runtime", "vector", "index", "tenant", "workflow", "memory", "provider",
	"retrieval", "document", "citation", "embedding", "search", "score", "chunk", "loader",
	"知识", "检索", "向量", "文档", "租户", "智能体", "工具", "模型",
}

func benchText(r *rand.Rand, words int) string {
	var b strings.Builder
	for n := 0; n < words; n++ {
		if n > 0 {
			if n%12 == 0 {
				b.WriteString(". ")
			} else {
				b.WriteByte(' ')
			}
		}
		b.WriteString(benchWords[r.Intn(len(benchWords))])
		if r.Intn(5) == 0 {
			fmt.Fprintf(&b, "%d", r.Intn(1000))
		}
	}
	return b.String()
}

func benchLexicalIndex(b *testing.B, documents int) *InMemoryIndex {
	b.Helper()
	r := rand.New(rand.NewSource(1))
	index := NewInMemoryIndex()
	ctx := context.Background()
	for n := 0; n < documents; n++ {
		document := Document{
			ID: fmt.Sprintf("doc-%d", n), Title: benchText(r, 4), Content: benchText(r, 150),
			Metadata: map[string]string{"source": fmt.Sprintf("file-%d.md", n), "team": benchWords[n%4]},
		}
		if err := index.Add(ctx, document); err != nil {
			b.Fatal(err)
		}
	}
	return index
}

func BenchmarkInMemoryIndexSearch(b *testing.B) {
	for _, size := range []int{100, 2000} {
		b.Run(fmt.Sprintf("docs=%d", size), func(b *testing.B) {
			index := benchLexicalIndex(b, size)
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				if _, err := index.Search(ctx, "tenant vector 检索", 10); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkInMemoryIndexSearchWithFilter(b *testing.B) {
	index := benchLexicalIndex(b, 2000)
	ctx := context.Background()
	filter := MetadataFilter{"team": "agent"}
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, err := index.SearchWithFilter(ctx, "tenant vector 检索", 10, filter); err != nil {
			b.Fatal(err)
		}
	}
}

func benchVectors(r *rand.Rand, count, dimension int) [][]float64 {
	vectors := make([][]float64, count)
	for n := range vectors {
		vectors[n] = make([]float64, dimension)
		for d := range vectors[n] {
			vectors[n][d] = r.Float64()*2 - 1
		}
	}
	return vectors
}

func BenchmarkInMemoryVectorIndexSearch(b *testing.B) {
	const count, dimension = 5000, 256
	r := rand.New(rand.NewSource(2))
	chunks := make([]Chunk, count)
	for n := range chunks {
		chunks[n] = Chunk{ID: fmt.Sprintf("doc-%d:0", n), DocumentID: fmt.Sprintf("doc-%d", n), Text: "text", Metadata: map[string]string{"source": "s"}}
	}
	index := NewInMemoryVectorIndex()
	if err := index.Upsert(context.Background(), chunks, benchVectors(r, count, dimension)); err != nil {
		b.Fatal(err)
	}
	query := benchVectors(r, 1, dimension)[0]
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, err := index.SearchVector(ctx, query, 10); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkVectorDot measures the per-entry cost of vector search; entry
// norms are cached, so scoring one entry is a single dot product.
func BenchmarkVectorDot(b *testing.B) {
	r := rand.New(rand.NewSource(3))
	vectors := benchVectors(r, 2, 768)
	b.ReportAllocs()
	b.ResetTimer()
	var sink float64
	for n := 0; n < b.N; n++ {
		sink += dot(vectors[0], vectors[1])
	}
	_ = sink
}

func BenchmarkSplitDocument(b *testing.B) {
	r := rand.New(rand.NewSource(4))
	document := Document{ID: "large", Title: "Large", Content: benchText(r, 40000), Metadata: map[string]string{"source": "large.md"}}
	b.SetBytes(int64(len(document.Content)))
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, err := SplitDocument(document, ChunkOptions{MaxCharacters: 800, Overlap: 100}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTokenize(b *testing.B) {
	text := benchText(rand.New(rand.NewSource(5)), 150)
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		_ = tokenize(text)
	}
}

func BenchmarkHybridIndexSearch(b *testing.B) {
	r := rand.New(rand.NewSource(6))
	index, err := NewHybridIndex(benchEmbedder{}, .5)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for n := 0; n < 1000; n++ {
		if err := index.Add(ctx, Document{ID: fmt.Sprintf("doc-%d", n), Content: benchText(r, 150)}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, err := index.Search(ctx, "tenant vector 检索", 10); err != nil {
			b.Fatal(err)
		}
	}
}

// benchEmbedder derives a deterministic 64-dimension vector from the text.
type benchEmbedder struct{}

func (benchEmbedder) Embed(_ context.Context, texts []string) ([][]float64, error) {
	vectors := make([][]float64, len(texts))
	for n, text := range texts {
		vector := make([]float64, 64)
		vector[0] = 1
		for i, r := range text {
			vector[(i+int(r))%64] += 1
		}
		vectors[n] = vector
	}
	return vectors, nil
}
