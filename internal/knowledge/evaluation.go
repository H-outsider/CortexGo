package knowledge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// EvaluationCase is one query and its fixed relevance judgments. A case uses
// either citation-level or document-level judgments, not both.
type EvaluationCase struct {
	ID                  string         `json:"id"`
	Query               string         `json:"query"`
	RelevantCitationIDs []string       `json:"relevant_citation_ids,omitempty"`
	RelevantDocumentIDs []string       `json:"relevant_document_ids,omitempty"`
	Metadata            MetadataFilter `json:"metadata,omitempty"`
}

type EvaluationMetrics struct {
	RecallAtK    float64 `json:"recall_at_k"`
	PrecisionAtK float64 `json:"precision_at_k"`
	MRR          float64 `json:"mrr"`
	HitRateAtK   float64 `json:"hit_rate_at_k"`
}

type EvaluationCaseResult struct {
	ID             string     `json:"id"`
	Query          string     `json:"query"`
	Retrieved      []Citation `json:"retrieved"`
	Relevant       int        `json:"relevant"`
	Hits           int        `json:"hits"`
	Recall         float64    `json:"recall"`
	Precision      float64    `json:"precision"`
	ReciprocalRank float64    `json:"reciprocal_rank"`
}

type EvaluationReport struct {
	K       int                    `json:"k"`
	Cases   int                    `json:"cases"`
	Metrics EvaluationMetrics      `json:"metrics"`
	Results []EvaluationCaseResult `json:"results"`
}

func LoadEvaluationSet(path string) ([]EvaluationCase, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("knowledge: evaluation set path is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("knowledge: read evaluation set: %w", err)
	}
	var cases []EvaluationCase
	if json.Unmarshal(data, &cases) != nil {
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for line := 1; scanner.Scan(); line++ {
			content := bytes.TrimSpace(scanner.Bytes())
			if len(content) == 0 {
				continue
			}
			var evaluation EvaluationCase
			if err := json.Unmarshal(content, &evaluation); err != nil {
				return nil, fmt.Errorf("knowledge: decode evaluation set line %d: %w", line, err)
			}
			cases = append(cases, evaluation)
		}
		if err := scanner.Err(); err != nil {
			return nil, fmt.Errorf("knowledge: scan evaluation set: %w", err)
		}
	}
	if err := validateEvaluationCases(cases); err != nil {
		return nil, err
	}
	return cases, nil
}

func Evaluate(ctx context.Context, index Index, cases []EvaluationCase, k int) (EvaluationReport, error) {
	if index == nil {
		return EvaluationReport{}, fmt.Errorf("knowledge: evaluation index is required")
	}
	if k <= 0 {
		return EvaluationReport{}, fmt.Errorf("knowledge: evaluation K must be positive")
	}
	if err := validateEvaluationCases(cases); err != nil {
		return EvaluationReport{}, err
	}
	report := EvaluationReport{K: k, Cases: len(cases), Results: make([]EvaluationCaseResult, 0, len(cases))}
	for _, evaluation := range cases {
		var results []Result
		var err error
		if filtered, ok := index.(FilteredIndex); ok {
			results, err = filtered.SearchWithFilter(ctx, evaluation.Query, k, evaluation.Metadata)
		} else {
			if len(evaluation.Metadata) > 0 {
				return EvaluationReport{}, fmt.Errorf("knowledge: evaluation case %q requires metadata filtering", evaluation.ID)
			}
			results, err = index.Search(ctx, evaluation.Query, k)
		}
		if err != nil {
			return EvaluationReport{}, fmt.Errorf("knowledge: evaluate case %q: %w", evaluation.ID, err)
		}
		caseResult := scoreEvaluationCase(evaluation, results, k)
		report.Results = append(report.Results, caseResult)
		report.Metrics.RecallAtK += caseResult.Recall
		report.Metrics.PrecisionAtK += caseResult.Precision
		report.Metrics.MRR += caseResult.ReciprocalRank
		if caseResult.Hits > 0 {
			report.Metrics.HitRateAtK++
		}
	}
	if report.Cases > 0 {
		count := float64(report.Cases)
		report.Metrics.RecallAtK /= count
		report.Metrics.PrecisionAtK /= count
		report.Metrics.MRR /= count
		report.Metrics.HitRateAtK /= count
	}
	return report, nil
}

func validateEvaluationCases(cases []EvaluationCase) error {
	if len(cases) == 0 {
		return fmt.Errorf("knowledge: evaluation set is empty")
	}
	seen := make(map[string]struct{}, len(cases))
	for index, evaluation := range cases {
		if strings.TrimSpace(evaluation.ID) == "" {
			return fmt.Errorf("knowledge: evaluation case %d has no ID", index)
		}
		if _, exists := seen[evaluation.ID]; exists {
			return fmt.Errorf("knowledge: duplicate evaluation case ID %q", evaluation.ID)
		}
		seen[evaluation.ID] = struct{}{}
		if strings.TrimSpace(evaluation.Query) == "" {
			return fmt.Errorf("knowledge: evaluation case %q has an empty query", evaluation.ID)
		}
		hasCitations := len(evaluation.RelevantCitationIDs) > 0
		hasDocuments := len(evaluation.RelevantDocumentIDs) > 0
		if hasCitations == hasDocuments {
			return fmt.Errorf("knowledge: evaluation case %q must use exactly one relevance target type", evaluation.ID)
		}
	}
	return nil
}

func scoreEvaluationCase(evaluation EvaluationCase, results []Result, k int) EvaluationCaseResult {
	relevant := evaluation.RelevantCitationIDs
	documentLevel := false
	if len(relevant) == 0 {
		relevant = evaluation.RelevantDocumentIDs
		documentLevel = true
	}
	relevantSet := make(map[string]struct{}, len(relevant))
	for _, id := range relevant {
		relevantSet[id] = struct{}{}
	}
	caseResult := EvaluationCaseResult{ID: evaluation.ID, Query: evaluation.Query, Relevant: len(relevantSet)}
	matched := make(map[string]struct{}, len(relevantSet))
	for rank, result := range results {
		if rank >= k {
			break
		}
		citation := result.Citation
		if citation.ID == "" {
			citation = CitationForChunk(result.Chunk)
		}
		caseResult.Retrieved = append(caseResult.Retrieved, citation)
		key := citation.ID
		if documentLevel {
			key = citation.DocumentID
		}
		if _, expected := relevantSet[key]; !expected {
			continue
		}
		if _, duplicate := matched[key]; duplicate {
			continue
		}
		matched[key] = struct{}{}
		caseResult.Hits++
		if caseResult.ReciprocalRank == 0 {
			caseResult.ReciprocalRank = 1 / float64(rank+1)
		}
	}
	caseResult.Recall = float64(caseResult.Hits) / float64(caseResult.Relevant)
	caseResult.Precision = float64(caseResult.Hits) / float64(k)
	return caseResult
}
