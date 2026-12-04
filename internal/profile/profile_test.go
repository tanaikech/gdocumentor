package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tanaikech/gdocumentor/internal/gdocs"
	"github.com/tanaikech/gdocumentor/internal/utf16idx"
)

func sampleWritingProfile() *WritingProfile {
	return &WritingProfile{
		SchemaVersion: SchemaVersion,
		GeneratedAt:   "2026-12-04T00:00:00Z",
		Language:      "ja",
		Summary:       "冗長表現の削減と主張の根拠明示が主な再発課題です。",
		RecurrencePatterns: []RecurrencePattern{
			{
				ID:            "RP-01",
				Category:      "冗長表現",
				Title:         "曖昧な修飾語（基本的に・非常に）の多用",
				Description:   "定量的な裏付けなしに「基本的に」「非常に」を多用する傾向があります。",
				Severity:      "high",
				Frequency:     4,
				DocCount:      2,
				AvoidanceRule: "「基本的に」「非常に」を削除し、具体的な条件や数値に置き換える。",
				Evidence: []EvidenceRef{
					{DocID: "doc1", DocTitle: "Spec A", SourceType: "comment", Quote: "基本的に非常に高速です", Outcome: "accepted"},
				},
			},
		},
		ReviewerCriteria: []ReviewerCriterion{
			{
				ID:        "RC-01",
				Reviewer:  "Editor Tanabe",
				FocusArea: "結論先行",
				Criterion: "段落の先頭文で結論を明示すること。",
				Priority:  "high",
			},
		},
		PreservedAuthorStyle: []PreservedStyleTrait{
			{
				ID:               "AS-01",
				Trait:            "丁寧な具体例提示",
				Description:      "読者に寄り添う実務ベースの比喩・具体例。",
				DoNotRewriteRule: "筆者の実務的な比喩表現を画一的な教科書調へ書き換えない。",
			},
		},
		SelfCheckChecklist: []string{
			"「基本的に」「非常に」などの曖昧修飾語が残っていないか確認する。",
		},
	}
}

func TestLoadFromBytesAllThreeFormats(t *testing.T) {
	prof := sampleWritingProfile()

	// Format 1: CLIOutput JSON envelope (piped from `gdocumentor profile --json`)
	envBytes, _ := json.Marshal(map[string]any{
		"success":        true,
		"command":        "profile",
		"writingProfile": prof,
	})
	lp1, err := LoadFromBytes(envBytes)
	if err != nil || lp1.Format != "json" || lp1.Structured == nil || len(lp1.Structured.RecurrencePatterns) != 1 {
		t.Fatalf("Format 1 (CLIOutput envelope) failed: lp=%+v err=%v", lp1, err)
	}

	// Format 2: Bare WritingProfile JSON
	bareBytes, _ := json.Marshal(prof)
	lp2, err := LoadFromBytes(bareBytes)
	if err != nil || lp2.Format != "json" || lp2.Structured == nil || lp2.Structured.RecurrencePatterns[0].ID != "RP-01" {
		t.Fatalf("Format 2 (bare JSON) failed: lp=%+v err=%v", lp2, err)
	}

	// Format 3: Markdown profile
	md := RenderMarkdown(prof, true)
	lp3, err := LoadFromBytes([]byte(md))
	if err != nil || lp3.Format != "markdown" || !strings.Contains(lp3.RawMarkdown, "RP-01") {
		t.Fatalf("Format 3 (Markdown) failed: lp=%+v err=%v", lp3, err)
	}

	// Empty input should error
	if _, err := LoadFromBytes([]byte("   ")); err == nil {
		t.Fatalf("expected error on empty profile bytes")
	}
}

func TestSaveToFileJSONMarkdownAndBoth(t *testing.T) {
	tmp := t.TempDir()
	prof := sampleWritingProfile()

	paths, err := SaveToFile(filepath.Join(tmp, "out.json"), prof, "both", true)
	if err != nil {
		t.Fatalf("SaveToFile(both) failed: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("expected 2 output files (json + md), got %v", paths)
	}
	for _, p := range paths {
		info, statErr := os.Stat(p)
		if statErr != nil || info.Size() == 0 {
			t.Fatalf("expected non-empty saved file at %q: err=%v", p, statErr)
		}
	}

	// Reload saved JSON file
	reloaded, err := LoadFromFile(filepath.Join(tmp, "out.json"))
	if err != nil || reloaded.Structured == nil || reloaded.Structured.PreservedAuthorStyle[0].ID != "AS-01" {
		t.Fatalf("LoadFromFile failed: %+v err=%v", reloaded, err)
	}
}

func TestValidateAndSanitizeSuggestionsAntiHallucination(t *testing.T) {
	prof := sampleWritingProfile()
	raw := []utf16idx.RawSuggestion{
		{OriginalText: "a", SuggestedText: "b", RecurrenceRisk: "high", ProfilePatternID: "rp-01"},
		{OriginalText: "c", SuggestedText: "d", RecurrenceRisk: "high", ProfilePatternID: "RP-99"},
	}
	clean := ValidateAndSanitizeSuggestions(prof, raw)
	if clean[0].ProfilePatternID != "RP-01" || clean[0].RecurrenceRisk != "high" {
		t.Errorf("valid pattern ID should be normalized & preserved, got %+v", clean[0])
	}
	if clean[1].ProfilePatternID != "" || clean[1].RecurrenceRisk != "medium" {
		t.Errorf("fabricated pattern ID RP-99 must be stripped and downgraded, got %+v", clean[1])
	}
}

func TestDistillNoiseFilterAndMapReduceThreshold(t *testing.T) {
	snaps := []*gdocs.DocumentHistorySnapshot{
		{
			DocumentID: "doc1",
			Title:      "Draft 1",
			Comments: []gdocs.DriveComment{
				{ID: "c1", Content: "LGTM"},
				{ID: "c2", Content: "Clarify the benchmark baseline.", QuotedText: "faster than before"},
			},
		},
	}
	xmlOut, truncated := DistillHistoriesForPrompt(snaps, 10000)
	if truncated != 0 {
		t.Fatalf("unexpected truncation: %d", truncated)
	}
	if strings.Contains(xmlOut, "LGTM") {
		t.Errorf("trivial noise comment 'LGTM' should be filtered out")
	}
	if !strings.Contains(xmlOut, "Clarify the benchmark baseline.") {
		t.Errorf("substantive comment missing from distilled XML")
	}

	if ShouldUseMapReduce(snaps, len(xmlOut)) {
		t.Errorf("1 small doc should not trigger Map-Reduce")
	}
	many := make([]*gdocs.DocumentHistorySnapshot, 9)
	if !ShouldUseMapReduce(many, 1000) {
		t.Errorf("9 docs (>8) should trigger Map-Reduce")
	}
	if !ShouldUseMapReduce(snaps, MapReduceByteThreshold+1) {
		t.Errorf(">200KB distilled payload should trigger Map-Reduce")
	}
}
