package knowledge

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestEvaluateCalculatesRetrievalMetrics(t *testing.T) {
	index := NewInMemoryIndex()
	if err := index.Add(context.Background(), Document{ID: "alpha", Source: "alpha.md", Content: "unique alpha answer"}); err != nil {
		t.Fatal(err)
	}
	if err := index.Add(context.Background(), Document{ID: "beta", Source: "beta.md", Content: "unique beta answer"}); err != nil {
		t.Fatal(err)
	}
	alpha, err := index.Search(context.Background(), "alpha", 1)
	if err != nil || len(alpha) != 1 {
		t.Fatalf("alpha=%#v err=%v", alpha, err)
	}
	cases := []EvaluationCase{
		{ID: "citation-hit", Query: "alpha", RelevantCitationIDs: []string{alpha[0].Citation.ID}},
		{ID: "document-miss", Query: "missing", RelevantDocumentIDs: []string{"beta"}},
	}
	report, err := Evaluate(context.Background(), index, cases, 2)
	if err != nil {
		t.Fatal(err)
	}
	if report.Cases != 2 || !closeMetric(report.Metrics.RecallAtK, .5) || !closeMetric(report.Metrics.PrecisionAtK, .25) || !closeMetric(report.Metrics.MRR, .5) || !closeMetric(report.Metrics.HitRateAtK, .5) {
		t.Fatalf("report=%#v", report)
	}
	if len(report.Results[0].Retrieved) != 1 || report.Results[0].Retrieved[0].Source != "alpha.md" {
		t.Fatalf("retrieved citations=%#v", report.Results[0].Retrieved)
	}
}

func TestLoadEvaluationSetJSONL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evaluation.jsonl")
	data := []byte("{\"id\":\"one\",\"query\":\"alpha\",\"relevant_document_ids\":[\"doc\"]}\n" +
		"{\"id\":\"two\",\"query\":\"beta\",\"relevant_citation_ids\":[\"cit_123\"]}\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cases, err := LoadEvaluationSet(path)
	if err != nil || len(cases) != 2 {
		t.Fatalf("cases=%#v err=%v", cases, err)
	}
}

func closeMetric(actual, expected float64) bool {
	return math.Abs(actual-expected) < 1e-9
}
