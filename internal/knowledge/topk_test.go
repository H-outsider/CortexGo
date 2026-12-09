package knowledge

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"
)

func TestTopScoredMatchesFullSort(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for _, size := range []int{0, 1, 5, 40, 500} {
		for _, limit := range []int{0, 1, 3, 10, 600} {
			items := make([]scoredItem[int], size)
			for n := range items {
				// Few distinct scores so ID tie-breaking is exercised.
				items[n] = scoredItem[int]{score: float64(r.Intn(7)), id: fmt.Sprintf("id-%03d", r.Intn(1000)), item: n}
			}
			want := append([]scoredItem[int](nil), items...)
			sort.SliceStable(want, func(a, b int) bool { return rankedBefore(want[a], want[b]) })
			if limit < len(want) {
				want = want[:limit]
			}
			got := topScored(append([]scoredItem[int](nil), items...), limit)
			if len(got) != len(want) {
				t.Fatalf("size=%d limit=%d len=%d want %d", size, limit, len(got), len(want))
			}
			for n := range got {
				if got[n].score != want[n].score || got[n].id != want[n].id {
					t.Fatalf("size=%d limit=%d rank %d got %v/%s want %v/%s", size, limit, n, got[n].score, got[n].id, want[n].score, want[n].id)
				}
			}
		}
	}
}

func TestTokenizeWordsAndHanNGrams(t *testing.T) {
	tests := map[string][]string{
		"":                      nil,
		"  ,; ":                 nil,
		"Hello, World! abc123":  {"hello", "world", "abc123"},
		"Ünïcödé":               {"ünïcödé"},
		"一":                     {"一", "一"},
		"你好世":                   {"你好世", "你", "好", "世", "你好", "好世"},
		"ab一二cd":                {"ab", "一二", "一", "二", "一二", "cd"},
		"知识 base":               {"知识", "知", "识", "知识", "base"},
		"GPT-4o 模型\tagent_tool": {"gpt", "4o", "模型", "模", "型", "模型", "agent", "tool"},
	}
	for input, want := range tests {
		got := tokenize(input)
		if len(got) == 0 && len(want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("tokenize(%q)=%q want %q", input, got, want)
		}
	}
}
