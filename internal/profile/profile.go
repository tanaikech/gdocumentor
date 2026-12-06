package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tanaikech/gdocumentor/internal/gdocs"
	"github.com/tanaikech/gdocumentor/internal/utf16idx"
)

const (
	// SchemaVersion is the canonical WritingProfile schema version.
	SchemaVersion = "1.0"
	// MapReduceDocThreshold switches profile extraction from single-pass to Map-Reduce above this document count.
	MapReduceDocThreshold = 8
	// MapReduceByteThreshold switches profile extraction from single-pass to Map-Reduce above this distilled byte size.
	MapReduceByteThreshold = 200 * 1024
)

var (
	reLeadingFence       = regexp.MustCompile(`(?i)^` + "```" + `[a-z0-9_-]*\s*\n?`)
	reTrailingFence      = regexp.MustCompile(`\n?` + "```" + `\s*$`)
	reInlineWhitespace   = regexp.MustCompile(`[\r\n\t ]+`)
	reRulePersonaHeading = regexp.MustCompile(`(?i)^#{1,4}\s*(?:AIの?(?:位置づけ|立場|役割|ペルソナ)|推敲者の?(?:位置づけ|立場|役割)|ペルソナ|ロール|AI\s*(?:Persona|Role|Positioning|Identity)|(?:Reviewer|Coach)\s*(?:Persona|Role)|Persona|Role)\s*$`)
	reRulePersonaKV      = regexp.MustCompile(`(?i)^[-*]?\s*\**(?:AIの?(?:位置づけ|立場|役割|ペルソナ)|推敲者の?(?:位置づけ|立場|役割)|ペルソナ|ロール|AI\s*(?:Persona|Role|Positioning|Identity)|(?:Reviewer|Coach)\s*(?:Persona|Role)|Persona|Role)\**\s*[:：]\s*(.+)$`)
	reRulePersonaDirect  = regexp.MustCompile(`(?i)^(?:あなたは[^\n]+|あなたの(?:立場|役割|位置づけ)は[^\n]+|You\s+are\s+(?:a|an|the)\s+[^\n]+|Act\s+as\s+(?:a|an|the)\s+[^\n]+)$`)
)

// EvidenceRef anchors a pattern or criterion to a concrete historical review item.
type EvidenceRef struct {
	DocID      string `json:"docId"`
	DocTitle   string `json:"docTitle,omitempty"`
	SourceType string `json:"sourceType"` // "comment", "suggestion", "revision_diff", "decision_record"
	SourceID   string `json:"sourceId,omitempty"`
	Reviewer   string `json:"reviewer,omitempty"`
	Quote      string `json:"quote,omitempty"`
	Before     string `json:"before,omitempty"`
	After      string `json:"after,omitempty"`
	Outcome    string `json:"outcome,omitempty"` // "accepted", "edited", "rejected", "resolved", "open"
}

// SourceDocSummary records per-document metadata and extraction telemetry inside a WritingProfile.
type SourceDocSummary struct {
	DocID                string   `json:"docId"`
	Title                string   `json:"title"`
	URL                  string   `json:"url"`
	CommentCount         int      `json:"commentCount"`
	ResolvedCommentCount int      `json:"resolvedCommentCount"`
	SuggestionCount      int      `json:"suggestionCount"`
	RevisionDiffCount    int      `json:"revisionDiffCount"`
	Reviewers            []string `json:"reviewers,omitempty"`
	CommentsStatus       string   `json:"commentsStatus,omitempty"`
	RevisionsStatus      string   `json:"revisionsStatus,omitempty"`
}

// ExtractionStats captures aggregate counters and non-fatal warnings from profile extraction.
type ExtractionStats struct {
	DocumentsAnalyzed int      `json:"documentsAnalyzed"`
	TotalComments     int      `json:"totalComments"`
	TotalSuggestions  int      `json:"totalSuggestions"`
	TotalRevDiffs     int      `json:"totalRevisionDiffs"`
	TruncatedItems    int      `json:"truncatedItems,omitempty"`
	UsedMapReduce     bool     `json:"usedMapReduce,omitempty"`
	Warnings          []string `json:"warnings,omitempty"`
}

// RecurrencePattern represents Pillar 1: recurring writer habits/weaknesses to prevent.
type RecurrencePattern struct {
	ID             string        `json:"id"`       // e.g., "RP-01"
	Category       string        `json:"category"` // e.g., "Logic", "Conciseness", "Terminology"
	Title          string        `json:"title"`
	Description    string        `json:"description"`
	Severity       string        `json:"severity"` // "high", "medium", "low"
	Frequency      int           `json:"frequency"`
	DocCount       int           `json:"docCount"`
	TriggerSignals []string      `json:"triggerSignals,omitempty"`
	AvoidanceRule  string        `json:"avoidanceRule"`
	Evidence       []EvidenceRef `json:"evidence,omitempty"`
}

// ReviewerCriterion represents Pillar 2: reviewer evaluation standards and typical correction tendencies.
type ReviewerCriterion struct {
	ID                   string        `json:"id"` // e.g., "RC-01"
	Reviewer             string        `json:"reviewer,omitempty"`
	FocusArea            string        `json:"focusArea"`
	Criterion            string        `json:"criterion"`
	Priority             string        `json:"priority"` // "high", "medium", "low"
	TypicalFeedbackStyle string        `json:"typicalFeedbackStyle,omitempty"`
	Evidence             []EvidenceRef `json:"evidence,omitempty"`
}

// PreservedStyleTrait represents Pillar 3: author voice & stylistic traits to respect and NOT overwrite.
type PreservedStyleTrait struct {
	ID               string   `json:"id"` // e.g., "AS-01"
	Trait            string   `json:"trait"`
	Description      string   `json:"description"`
	DoNotRewriteRule string   `json:"doNotRewriteRule"`
	PositiveExamples []string `json:"positiveExamples,omitempty"`
}

// WritingProfile is the canonical v1.0 output of Feature A (`profile`) and input of Feature B (`proofread --profile` / `advise`).
type WritingProfile struct {
	SchemaVersion        string                `json:"schemaVersion"`
	GeneratedAt          string                `json:"generatedAt"`
	Language             string                `json:"lang"`
	AuthorIdentity       string                `json:"authorIdentity,omitempty"`
	Summary              string                `json:"summary"`
	SourceDocuments      []SourceDocSummary    `json:"sourceDocuments"`
	ExtractionStats      ExtractionStats       `json:"extractionStats"`
	RecurrencePatterns   []RecurrencePattern   `json:"recurrencePatterns"`
	ReviewerCriteria     []ReviewerCriterion   `json:"reviewerCriteria"`
	PreservedAuthorStyle []PreservedStyleTrait `json:"preservedAuthorStyle"`
	SelfCheckChecklist   []string              `json:"selfCheckChecklist"`
}

// UnmarshalJSON allows WritingProfile to be unmarshaled from either a JSON object or a stringified/fenced JSON payload.
func (w *WritingProfile) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var rawStr string
		if err := json.Unmarshal(trimmed, &rawStr); err != nil {
			return err
		}
		cleaned := reLeadingFence.ReplaceAllString(strings.TrimSpace(rawStr), "")
		cleaned = reTrailingFence.ReplaceAllString(cleaned, "")
		trimmed = []byte(strings.TrimSpace(cleaned))
	}
	type plainWritingProfile WritingProfile
	var dst plainWritingProfile
	if err := json.Unmarshal(trimmed, &dst); err != nil {
		return err
	}
	*w = WritingProfile(dst)
	return nil
}

// LoadedProfile holds a profile loaded via --profile (either structured JSON or human-edited Markdown).
type LoadedProfile struct {
	Structured  *WritingProfile
	RawMarkdown string
	Format      string // "json" or "markdown"
	SourcePath  string
}

// LoadFromFile loads a WritingProfile from a local file path (supporting CLIOutput JSON, bare JSON, or Markdown).
func LoadFromFile(path string) (*LoadedProfile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read writing profile %q: %w", path, err)
	}
	lp, err := LoadFromBytes(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse writing profile %q: %w", path, err)
	}
	lp.SourcePath = path
	return lp, nil
}

// LoadFromBytes auto-detects and parses a WritingProfile in any of 3 formats:
//  1. CLIOutput JSON envelope (`{"writingProfile": {...}}` from `gdocumentor profile --json | ...`)
//  2. Bare WritingProfile JSON (`{"schemaVersion": "1.0", "recurrencePatterns": [...]}`)
//  3. Human-readable / hand-edited Markdown profile
func LoadFromBytes(data []byte) (*LoadedProfile, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("writing profile content is empty")
	}

	if trimmed[0] == '{' {
		// Try Format 1: CLIOutput envelope containing "writingProfile"
		var env struct {
			WritingProfile *WritingProfile `json:"writingProfile"`
		}
		if err := json.Unmarshal(trimmed, &env); err == nil && env.WritingProfile != nil && hasProfileContent(env.WritingProfile) {
			normalizeProfileDefaults(env.WritingProfile)
			return &LoadedProfile{
				Structured: env.WritingProfile,
				Format:     "json",
			}, nil
		}

		// Try Format 2: Bare WritingProfile JSON
		var bare WritingProfile
		if err := json.Unmarshal(trimmed, &bare); err == nil && hasProfileContent(&bare) {
			normalizeProfileDefaults(&bare)
			return &LoadedProfile{
				Structured: &bare,
				Format:     "json",
			}, nil
		}
		return nil, errors.New("JSON input does not contain a valid WritingProfile (expected recurrencePatterns, reviewerCriteria, or preservedAuthorStyle)")
	}

	// Format 3: Markdown / plain text profile
	return &LoadedProfile{
		RawMarkdown: string(trimmed),
		Format:      "markdown",
	}, nil
}

func hasProfileContent(p *WritingProfile) bool {
	if p == nil {
		return false
	}
	return p.SchemaVersion != "" ||
		len(p.RecurrencePatterns) > 0 ||
		len(p.ReviewerCriteria) > 0 ||
		len(p.PreservedAuthorStyle) > 0 ||
		strings.TrimSpace(p.Summary) != ""
}

func normalizeProfileDefaults(p *WritingProfile) {
	if p == nil {
		return
	}
	if strings.TrimSpace(p.SchemaVersion) == "" {
		p.SchemaVersion = SchemaVersion
	}
	if strings.TrimSpace(p.GeneratedAt) == "" {
		p.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	}
}

// EnrichMetadata populates deterministic metadata (schemaVersion, generatedAt, sourceDocuments, extractionStats)
// from the actual fetched DocumentHistorySnapshots so the LLM cannot fabricate document metadata.
func EnrichMetadata(p *WritingProfile, snaps []*gdocs.DocumentHistorySnapshot, lang, authorIdentity string, usedMapReduce bool, extraWarnings []string) {
	if p == nil {
		return
	}
	p.SchemaVersion = SchemaVersion
	p.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	if strings.TrimSpace(lang) != "" {
		p.Language = lang
	}
	if strings.TrimSpace(authorIdentity) != "" && strings.TrimSpace(p.AuthorIdentity) == "" {
		p.AuthorIdentity = strings.TrimSpace(authorIdentity)
	}

	stats := ExtractionStats{
		DocumentsAnalyzed: len(snaps),
		UsedMapReduce:     usedMapReduce,
	}
	var srcDocs []SourceDocSummary
	for _, s := range snaps {
		if s == nil {
			continue
		}
		resolvedCnt := 0
		for _, c := range s.Comments {
			if c.Resolved {
				resolvedCnt++
			}
		}
		srcDocs = append(srcDocs, SourceDocSummary{
			DocID:                s.DocumentID,
			Title:                s.Title,
			URL:                  s.DocumentURL,
			CommentCount:         len(s.Comments),
			ResolvedCommentCount: resolvedCnt,
			SuggestionCount:      len(s.PendingSuggestions),
			RevisionDiffCount:    len(s.RevisionDiffs),
			Reviewers:            s.Reviewers,
			CommentsStatus:       s.CommentsStatus,
			RevisionsStatus:      s.RevisionsStatus,
		})
		stats.TotalComments += len(s.Comments)
		stats.TotalSuggestions += len(s.PendingSuggestions)
		stats.TotalRevDiffs += len(s.RevisionDiffs)
		stats.Warnings = append(stats.Warnings, s.Warnings...)
	}
	stats.Warnings = append(stats.Warnings, extraWarnings...)
	p.SourceDocuments = srcDocs
	p.ExtractionStats = stats

	// Normalize canonical IDs if missing
	for i := range p.RecurrencePatterns {
		if strings.TrimSpace(p.RecurrencePatterns[i].ID) == "" {
			p.RecurrencePatterns[i].ID = fmt.Sprintf("RP-%02d", i+1)
		}
	}
	for i := range p.ReviewerCriteria {
		if strings.TrimSpace(p.ReviewerCriteria[i].ID) == "" {
			p.ReviewerCriteria[i].ID = fmt.Sprintf("RC-%02d", i+1)
		}
	}
	for i := range p.PreservedAuthorStyle {
		if strings.TrimSpace(p.PreservedAuthorStyle[i].ID) == "" {
			p.PreservedAuthorStyle[i].ID = fmt.Sprintf("AS-%02d", i+1)
		}
	}
}

// ValidateAndSanitizeSuggestions enforces a deterministic post-LLM anti-hallucination guardrail:
// any suggestion whose ProfilePatternID does not exist in the loaded WritingProfile is stripped so
// fabricated pattern IDs are never surfaced to the user or written to Google Docs.
func ValidateAndSanitizeSuggestions(p *WritingProfile, suggestions []utf16idx.RawSuggestion) []utf16idx.RawSuggestion {
	if p == nil || len(suggestions) == 0 {
		return suggestions
	}
	validPatternIDs := make(map[string]bool, len(p.RecurrencePatterns)+len(p.ReviewerCriteria))
	for _, rp := range p.RecurrencePatterns {
		if id := strings.ToUpper(strings.TrimSpace(rp.ID)); id != "" {
			validPatternIDs[id] = true
		}
	}
	for _, rc := range p.ReviewerCriteria {
		if id := strings.ToUpper(strings.TrimSpace(rc.ID)); id != "" {
			validPatternIDs[id] = true
		}
	}

	out := make([]utf16idx.RawSuggestion, len(suggestions))
	copy(out, suggestions)
	for i := range out {
		pid := strings.ToUpper(strings.TrimSpace(out[i].ProfilePatternID))
		if pid != "" {
			if !validPatternIDs[pid] {
				out[i].ProfilePatternID = ""
				if strings.EqualFold(strings.TrimSpace(out[i].RecurrenceRisk), "high") {
					out[i].RecurrenceRisk = "medium"
				}
			} else {
				out[i].ProfilePatternID = pid
			}
		}
		risk := strings.ToLower(strings.TrimSpace(out[i].RecurrenceRisk))
		switch risk {
		case "high", "medium", "low", "":
			out[i].RecurrenceRisk = risk
		default:
			out[i].RecurrenceRisk = ""
		}
	}
	return out
}

// ShouldUseMapReduce determines whether multi-document profile extraction should use Map-Reduce aggregation.
func ShouldUseMapReduce(snaps []*gdocs.DocumentHistorySnapshot, distilledBytes int) bool {
	return len(snaps) > MapReduceDocThreshold || distilledBytes > MapReduceByteThreshold
}

// DistillHistoriesForPrompt builds a compact XML-tagged evidence dossier from DocumentHistorySnapshots
// (excluding unchanged full document bodies and filtering trivial noise replies) within maxBytes.
func DistillHistoriesForPrompt(snaps []*gdocs.DocumentHistorySnapshot, maxBytes int) (string, int) {
	if maxBytes <= 0 {
		maxBytes = 180 * 1024
	}
	var sb strings.Builder
	sb.WriteString("<historical_documents>\n")
	truncated := 0

	for _, s := range snaps {
		if s == nil {
			continue
		}
		var docBuf strings.Builder
		docBuf.WriteString(fmt.Sprintf("<document id=%q title=%q tabs=\"%d\" comments_status=%q revisions_status=%q>\n",
			s.DocumentID, s.Title, s.TabCount, s.CommentsStatus, s.RevisionsStatus))

		if len(s.PendingSuggestions) > 0 {
			docBuf.WriteString("  <pending_suggestions>\n")
			for _, sug := range s.PendingSuggestions {
				prov := "human"
				if sug.IsAIGenerated {
					prov = "ai"
				}
				docBuf.WriteString(fmt.Sprintf("    <suggestion id=%q provenance=%q delete=%q insert=%q />\n",
					sug.ID, prov, clipRunes(sug.DeletedText, 180), clipRunes(sug.InsertedText, 180)))
			}
			docBuf.WriteString("  </pending_suggestions>\n")
		}

		if len(s.Comments) > 0 {
			docBuf.WriteString("  <comments>\n")
			for _, c := range s.Comments {
				if isTrivialNoiseComment(c) {
					continue
				}
				prov := "human"
				if c.IsAIGenerated {
					prov = "ai"
				}
				author := strings.TrimSpace(c.Author.DisplayName)
				if c.Author.Me && author != "" {
					author += " (author/me)"
				}
				docBuf.WriteString(fmt.Sprintf("    <comment id=%q type=%q resolved=\"%v\" resolution=%q provenance=%q author=%q quote=%q>\n",
					c.ID, c.ThreadType, c.Resolved, c.Resolution, prov, author, clipRunes(c.QuotedText, 180)))
				docBuf.WriteString("      " + clipRunes(c.Content, 320) + "\n")
				for _, r := range c.Replies {
					if strings.TrimSpace(r.Content) == "" && strings.TrimSpace(r.Action) == "" {
						continue
					}
					rAuth := strings.TrimSpace(r.Author.DisplayName)
					if r.Author.Me && rAuth != "" {
						rAuth += " (me)"
					}
					docBuf.WriteString(fmt.Sprintf("      <reply author=%q action=%q>%s</reply>\n",
						rAuth, r.Action, clipRunes(r.Content, 240)))
				}
				docBuf.WriteString("    </comment>\n")
			}
			docBuf.WriteString("  </comments>\n")
		}

		if len(s.RevisionDiffs) > 0 {
			docBuf.WriteString("  <revision_diffs>\n")
			for _, h := range s.RevisionDiffs {
				docBuf.WriteString(fmt.Sprintf("    <diff from=%q to=%q by=%q at=%q>\n",
					h.FromRevisionID, h.ToRevisionID, h.ModifiedBy, h.ModifiedTime))
				if h.Before != "" {
					docBuf.WriteString("      <before>" + clipRunes(h.Before, 300) + "</before>\n")
				}
				if h.After != "" {
					docBuf.WriteString("      <after>" + clipRunes(h.After, 300) + "</after>\n")
				}
				docBuf.WriteString("    </diff>\n")
			}
			docBuf.WriteString("  </revision_diffs>\n")
		}

		if s.DecisionRecord != nil && len(s.DecisionRecord.RecentDecisions) > 0 {
			docBuf.WriteString("  <decision_record_outcomes>\n")
			for _, d := range s.DecisionRecord.RecentDecisions {
				docBuf.WriteString(fmt.Sprintf("    <decision id=%q status=%q category=%q orig=%q suggested=%q final=%q />\n",
					d.SuggestionID, d.Status, d.Category, d.OrigSnippet, d.SugSnippet, d.FinalSnippet))
			}
			docBuf.WriteString("  </decision_record_outcomes>\n")
		}

		if len(s.SampleParagraphs) > 0 {
			docBuf.WriteString("  <author_style_samples>\n")
			for _, p := range s.SampleParagraphs {
				docBuf.WriteString("    <sample>" + clipRunes(p, 450) + "</sample>\n")
			}
			docBuf.WriteString("  </author_style_samples>\n")
		}

		docBuf.WriteString("</document>\n")

		entry := docBuf.String()
		if sb.Len()+len(entry) > maxBytes {
			truncated++
			continue
		}
		sb.WriteString(entry)
	}
	sb.WriteString("</historical_documents>")
	return sb.String(), truncated
}

func isTrivialNoiseComment(c gdocs.DriveComment) bool {
	if len(c.Replies) > 0 || strings.TrimSpace(c.QuotedText) != "" {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(c.Content))
	switch lower {
	case "", "done", "ok", "okay", "lgtm", "thanks", "thank you", "fixed", "了解", "対応しました", "修正しました", "ありがとう", "ありがとうございます":
		return true
	default:
		return false
	}
}

// FormatProfileForPrompt formats a LoadedProfile into an XML `<writing_profile>` block for Feature B prompts.
func FormatProfileForPrompt(lp *LoadedProfile, isJa bool) string {
	if lp == nil {
		return ""
	}
	if lp.Structured != nil {
		b, err := json.MarshalIndent(lp.Structured, "", "  ")
		if err == nil {
			return fmt.Sprintf("<writing_profile format=\"json\" schema_version=%q>\n%s\n</writing_profile>", lp.Structured.SchemaVersion, string(b))
		}
	}
	if strings.TrimSpace(lp.RawMarkdown) != "" {
		return fmt.Sprintf("<writing_profile format=\"markdown\">\n%s\n</writing_profile>", strings.TrimSpace(lp.RawMarkdown))
	}
	return ""
}

// RenderMarkdown renders a WritingProfile into a structured, human-readable Markdown report.
func RenderMarkdown(p *WritingProfile, isJa bool) string {
	if p == nil {
		return ""
	}
	var sb strings.Builder
	if isJa {
		sb.WriteString("# 🧭 執筆・推敲プロファイル (Writing Profile v" + firstNonEmpty(p.SchemaVersion, SchemaVersion) + ")\n\n")
		sb.WriteString(fmt.Sprintf("- **生成日時**: %s\n", p.GeneratedAt))
		if p.AuthorIdentity != "" {
			sb.WriteString(fmt.Sprintf("- **対象執筆者**: %s\n", p.AuthorIdentity))
		}
		sb.WriteString(fmt.Sprintf("- **解析ドキュメント数**: %d件（コメント %d件 / 未解決提案 %d件 / 版間差分 %d件）\n\n",
			p.ExtractionStats.DocumentsAnalyzed, p.ExtractionStats.TotalComments, p.ExtractionStats.TotalSuggestions, p.ExtractionStats.TotalRevDiffs))
		if strings.TrimSpace(p.Summary) != "" {
			sb.WriteString("## 📋 総合サマリー\n\n" + strings.TrimSpace(p.Summary) + "\n\n")
		}

		sb.WriteString("## 1. ⚠️ 再発防止パターン（書き手の弱点・修正されやすい癖）\n\n")
		if len(p.RecurrencePatterns) == 0 {
			sb.WriteString("（抽出された再発防止パターンはありません）\n\n")
		}
		for _, rp := range p.RecurrencePatterns {
			sb.WriteString(fmt.Sprintf("### [%s] %s（重要度: `%s` / カテゴリ: `%s` / 出現: %d回・%d文書）\n",
				rp.ID, rp.Title, rp.Severity, rp.Category, rp.Frequency, rp.DocCount))
			sb.WriteString(rp.Description + "\n\n")
			sb.WriteString("- **回避ルール**: " + rp.AvoidanceRule + "\n")
			if len(rp.TriggerSignals) > 0 {
				sb.WriteString("- **検出シグナル**: " + strings.Join(rp.TriggerSignals, " / ") + "\n")
			}
			for _, ev := range rp.Evidence {
				sb.WriteString(fmt.Sprintf("- **根拠** (`%s` / `%s`): ", firstNonEmpty(ev.DocTitle, ev.DocID), ev.SourceType))
				if ev.Before != "" || ev.After != "" {
					sb.WriteString(fmt.Sprintf("`%s` → `%s`", ev.Before, ev.After))
				} else if ev.Quote != "" {
					sb.WriteString(fmt.Sprintf("「%s」", ev.Quote))
				}
				if ev.Outcome != "" {
					sb.WriteString(fmt.Sprintf("（結果: %s）", ev.Outcome))
				}
				sb.WriteString("\n")
			}
			sb.WriteString("\n")
		}

		sb.WriteString("## 2. 🔍 推敲者の指摘・修正基準（レビューアの観点）\n\n")
		if len(p.ReviewerCriteria) == 0 {
			sb.WriteString("（抽出された推敲者基準はありません）\n\n")
		}
		for _, rc := range p.ReviewerCriteria {
			revLabel := ""
			if rc.Reviewer != "" {
				revLabel = " / レビューア: " + rc.Reviewer
			}
			sb.WriteString(fmt.Sprintf("### [%s] %s（優先度: `%s`%s）\n", rc.ID, rc.FocusArea, rc.Priority, revLabel))
			sb.WriteString("- **判断基準**: " + rc.Criterion + "\n")
			if rc.TypicalFeedbackStyle != "" {
				sb.WriteString("- **典型的な指摘スタイル**: " + rc.TypicalFeedbackStyle + "\n")
			}
			sb.WriteString("\n")
		}

		sb.WriteString("## 3. ✨ 維持すべき書き手の個性・スタイル（上書き禁止）\n\n")
		if len(p.PreservedAuthorStyle) == 0 {
			sb.WriteString("（抽出された書き手の個性・スタイルはありません）\n\n")
		}
		for _, as := range p.PreservedAuthorStyle {
			sb.WriteString(fmt.Sprintf("### [%s] %s\n", as.ID, as.Trait))
			sb.WriteString(as.Description + "\n\n")
			sb.WriteString("- **尊重ルール（修正しない基準）**: " + as.DoNotRewriteRule + "\n")
			for _, ex := range as.PositiveExamples {
				sb.WriteString(fmt.Sprintf("- **表現例**: 「%s」\n", ex))
			}
			sb.WriteString("\n")
		}

		if len(p.SelfCheckChecklist) > 0 {
			sb.WriteString("## 4. ✅ 執筆・提出前のセルフチェックリスト\n\n")
			for _, item := range p.SelfCheckChecklist {
				sb.WriteString("- [ ] " + item + "\n")
			}
			sb.WriteString("\n")
		}

		if len(p.SourceDocuments) > 0 {
			sb.WriteString("## 📚 解析対象ドキュメント一覧\n\n")
			sb.WriteString("| Document | Comments (Resolved) | Pending Suggestions | Revision Diffs | Status |\n")
			sb.WriteString("| :--- | :---: | :---: | :---: | :--- |\n")
			for _, d := range p.SourceDocuments {
				sb.WriteString(fmt.Sprintf("| [%s](%s) | %d (%d) | %d | %d | comments:`%s`, rev:`%s` |\n",
					firstNonEmpty(d.Title, d.DocID), d.URL, d.CommentCount, d.ResolvedCommentCount, d.SuggestionCount, d.RevisionDiffCount, d.CommentsStatus, d.RevisionsStatus))
			}
			sb.WriteString("\n")
		}
		return sb.String()
	}

	// English Markdown rendering
	sb.WriteString("# 🧭 Writing & Review Profile (v" + firstNonEmpty(p.SchemaVersion, SchemaVersion) + ")\n\n")
	sb.WriteString(fmt.Sprintf("- **Generated At**: %s\n", p.GeneratedAt))
	if p.AuthorIdentity != "" {
		sb.WriteString(fmt.Sprintf("- **Author**: %s\n", p.AuthorIdentity))
	}
	sb.WriteString(fmt.Sprintf("- **Source Documents**: %d (Comments: %d / Pending Suggestions: %d / Revision Diffs: %d)\n\n",
		p.ExtractionStats.DocumentsAnalyzed, p.ExtractionStats.TotalComments, p.ExtractionStats.TotalSuggestions, p.ExtractionStats.TotalRevDiffs))
	if strings.TrimSpace(p.Summary) != "" {
		sb.WriteString("## 📋 Executive Summary\n\n" + strings.TrimSpace(p.Summary) + "\n\n")
	}

	sb.WriteString("## 1. ⚠️ Recurrence Prevention Patterns (Writer Habits & Weaknesses)\n\n")
	if len(p.RecurrencePatterns) == 0 {
		sb.WriteString("*(No recurring patterns extracted.)*\n\n")
	}
	for _, rp := range p.RecurrencePatterns {
		sb.WriteString(fmt.Sprintf("### [%s] %s (Severity: `%s` | Category: `%s` | Freq: %d across %d doc(s))\n",
			rp.ID, rp.Title, rp.Severity, rp.Category, rp.Frequency, rp.DocCount))
		sb.WriteString(rp.Description + "\n\n")
		sb.WriteString("- **Avoidance Rule**: " + rp.AvoidanceRule + "\n")
		if len(rp.TriggerSignals) > 0 {
			sb.WriteString("- **Trigger Signals**: " + strings.Join(rp.TriggerSignals, " / ") + "\n")
		}
		for _, ev := range rp.Evidence {
			sb.WriteString(fmt.Sprintf("- **Evidence** (`%s` / `%s`): ", firstNonEmpty(ev.DocTitle, ev.DocID), ev.SourceType))
			if ev.Before != "" || ev.After != "" {
				sb.WriteString(fmt.Sprintf("`%s` → `%s`", ev.Before, ev.After))
			} else if ev.Quote != "" {
				sb.WriteString(fmt.Sprintf("%q", ev.Quote))
			}
			if ev.Outcome != "" {
				sb.WriteString(fmt.Sprintf(" (Outcome: %s)", ev.Outcome))
			}
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}

	sb.WriteString("## 2. 🔍 Reviewer Criteria & Evaluation Standards\n\n")
	if len(p.ReviewerCriteria) == 0 {
		sb.WriteString("*(No reviewer criteria extracted.)*\n\n")
	}
	for _, rc := range p.ReviewerCriteria {
		revLabel := ""
		if rc.Reviewer != "" {
			revLabel = " | Reviewer: " + rc.Reviewer
		}
		sb.WriteString(fmt.Sprintf("### [%s] %s (Priority: `%s`%s)\n", rc.ID, rc.FocusArea, rc.Priority, revLabel))
		sb.WriteString("- **Criterion**: " + rc.Criterion + "\n")
		if rc.TypicalFeedbackStyle != "" {
			sb.WriteString("- **Typical Feedback Style**: " + rc.TypicalFeedbackStyle + "\n")
		}
		sb.WriteString("\n")
	}

	sb.WriteString("## 3. ✨ Preserved Author Style & Voice (Do Not Overwrite)\n\n")
	if len(p.PreservedAuthorStyle) == 0 {
		sb.WriteString("*(No preserved style traits extracted.)*\n\n")
	}
	for _, as := range p.PreservedAuthorStyle {
		sb.WriteString(fmt.Sprintf("### [%s] %s\n", as.ID, as.Trait))
		sb.WriteString(as.Description + "\n\n")
		sb.WriteString("- **Do-Not-Rewrite Rule**: " + as.DoNotRewriteRule + "\n")
		for _, ex := range as.PositiveExamples {
			sb.WriteString(fmt.Sprintf("- **Example**: %q\n", ex))
		}
		sb.WriteString("\n")
	}

	if len(p.SelfCheckChecklist) > 0 {
		sb.WriteString("## 4. ✅ Pre-Submission Self-Check Checklist\n\n")
		for _, item := range p.SelfCheckChecklist {
			sb.WriteString("- [ ] " + item + "\n")
		}
		sb.WriteString("\n")
	}

	if len(p.SourceDocuments) > 0 {
		sb.WriteString("## 📚 Source Documents\n\n")
		sb.WriteString("| Document | Comments (Resolved) | Pending Suggestions | Revision Diffs | Status |\n")
		sb.WriteString("| :--- | :---: | :---: | :---: | :--- |\n")
		for _, d := range p.SourceDocuments {
			sb.WriteString(fmt.Sprintf("| [%s](%s) | %d (%d) | %d | %d | comments:`%s`, rev:`%s` |\n",
				firstNonEmpty(d.Title, d.DocID), d.URL, d.CommentCount, d.ResolvedCommentCount, d.SuggestionCount, d.RevisionDiffCount, d.CommentsStatus, d.RevisionsStatus))
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// RenderRulesMarkdown compiles a WritingProfile into concise, imperative Markdown suitable for
// `--rules` / `--rules-dir` ingestion across proofread, draft, summary, and local `--no-auth` modes.
// Template labels and all LLM-generated content lines are sanitized so that workspace.ExtractPersonaFromRagRules
// never extracts an accidental persona override.
func RenderRulesMarkdown(p *WritingProfile, isJa bool) string {
	if p == nil {
		return ""
	}

	var sb strings.Builder
	docCount := p.ExtractionStats.DocumentsAnalyzed
	if docCount == 0 {
		docCount = len(p.SourceDocuments)
	}
	var docTitles []string
	for _, d := range p.SourceDocuments {
		if title := sanitizeRuleInline(firstNonEmpty(d.Title, d.DocID)); title != "" {
			docTitles = append(docTitles, title)
		}
	}

	if isJa {
		sb.WriteString("# 執筆・推敲ルールブック\n\n")
		if ts := sanitizeRuleInline(p.GeneratedAt); ts != "" {
			sb.WriteString("- **生成日時**: " + ts + "\n")
		}
		if author := sanitizeRuleInline(p.AuthorIdentity); author != "" {
			sb.WriteString("- **対象執筆者**: " + author + "\n")
		}
		if docCount > 0 {
			if len(docTitles) > 0 {
				sb.WriteString(fmt.Sprintf("- **参照ドキュメント**: %d件（%s）\n", docCount, strings.Join(docTitles, " / ")))
			} else {
				sb.WriteString(fmt.Sprintf("- **参照ドキュメント**: %d件\n", docCount))
			}
		}
		if summary := sanitizeRuleInline(p.Summary); summary != "" {
			sb.WriteString("- **概要**: " + summary + "\n")
		}
		sb.WriteString("\n")

		sb.WriteString("## 1. 再発防止ルール（必須）\n\n")
		if len(p.RecurrencePatterns) == 0 {
			sb.WriteString("（抽出された再発防止ルールはありません）\n\n")
		}
		for i, rp := range p.RecurrencePatterns {
			id := firstNonEmpty(sanitizeRuleInline(rp.ID), fmt.Sprintf("RP-%02d", i+1))
			title := firstNonEmpty(sanitizeRuleInline(rp.Title), id)
			sev := firstNonEmpty(sanitizeRuleInline(rp.Severity), "medium")
			cat := sanitizeRuleInline(rp.Category)
			if cat != "" {
				sb.WriteString(fmt.Sprintf("### [%s] %s（重要度: `%s` / カテゴリ: `%s`）\n", id, title, sev, cat))
			} else {
				sb.WriteString(fmt.Sprintf("### [%s] %s（重要度: `%s`）\n", id, title, sev))
			}
			if rule := sanitizeRuleInline(rp.AvoidanceRule); rule != "" {
				sb.WriteString("- **必須ルール（回避・修正）**: " + rule + "\n")
			}
			if desc := sanitizeRuleInline(rp.Description); desc != "" && desc != sanitizeRuleInline(rp.AvoidanceRule) {
				sb.WriteString("- **背景・傾向**: " + desc + "\n")
			}
			if sigs := sanitizeRuleSlice(rp.TriggerSignals); len(sigs) > 0 {
				sb.WriteString("- **検出シグナル**: " + strings.Join(sigs, " / ") + "\n")
			}
			for _, ev := range rp.Evidence {
				before := sanitizeRuleInline(ev.Before)
				after := sanitizeRuleInline(ev.After)
				quote := sanitizeRuleInline(ev.Quote)
				if before != "" || after != "" {
					sb.WriteString(fmt.Sprintf("- **修正例（Before -> After）**: `%s` -> `%s`", before, after))
					if outcome := sanitizeRuleInline(ev.Outcome); outcome != "" {
						sb.WriteString(fmt.Sprintf("（%s）", outcome))
					}
					sb.WriteString("\n")
				} else if quote != "" {
					sb.WriteString(fmt.Sprintf("- **指摘例**: 「%s」", quote))
					if outcome := sanitizeRuleInline(ev.Outcome); outcome != "" {
						sb.WriteString(fmt.Sprintf("（%s）", outcome))
					}
					sb.WriteString("\n")
				}
			}
			sb.WriteString("\n")
		}

		sb.WriteString("## 2. レビュー評価基準\n\n")
		if len(p.ReviewerCriteria) == 0 {
			sb.WriteString("（抽出されたレビュー評価基準はありません）\n\n")
		}
		for i, rc := range p.ReviewerCriteria {
			id := firstNonEmpty(sanitizeRuleInline(rc.ID), fmt.Sprintf("RC-%02d", i+1))
			focus := firstNonEmpty(sanitizeRuleInline(rc.FocusArea), id)
			prio := firstNonEmpty(sanitizeRuleInline(rc.Priority), "medium")
			revLabel := ""
			if rev := sanitizeRuleInline(rc.Reviewer); rev != "" {
				revLabel = " / 評価者: " + rev
			}
			sb.WriteString(fmt.Sprintf("### [%s] %s（優先度: `%s`%s）\n", id, focus, prio, revLabel))
			if crit := sanitizeRuleInline(rc.Criterion); crit != "" {
				sb.WriteString("- **評価基準**: " + crit + "\n")
			}
			if style := sanitizeRuleInline(rc.TypicalFeedbackStyle); style != "" {
				sb.WriteString("- **典型的な指摘スタイル**: " + style + "\n")
			}
			sb.WriteString("\n")
		}

		sb.WriteString("## 3. 維持すべき執筆スタイル（上書き禁止ガードレール）\n\n")
		if len(p.PreservedAuthorStyle) == 0 {
			sb.WriteString("（抽出された維持スタイルはありません）\n\n")
		}
		for i, as := range p.PreservedAuthorStyle {
			id := firstNonEmpty(sanitizeRuleInline(as.ID), fmt.Sprintf("AS-%02d", i+1))
			trait := firstNonEmpty(sanitizeRuleInline(as.Trait), id)
			sb.WriteString(fmt.Sprintf("### [%s] %s\n", id, trait))
			if rule := sanitizeRuleInline(as.DoNotRewriteRule); rule != "" {
				sb.WriteString("- **上書き禁止ルール**: " + rule + "\n")
			}
			if desc := sanitizeRuleInline(as.Description); desc != "" && desc != sanitizeRuleInline(as.DoNotRewriteRule) {
				sb.WriteString("- **スタイル特徴**: " + desc + "\n")
			}
			for _, ex := range sanitizeRuleSlice(as.PositiveExamples) {
				sb.WriteString(fmt.Sprintf("- **良い表現例**: 「%s」\n", ex))
			}
			sb.WriteString("\n")
		}

		if items := sanitizeRuleSlice(p.SelfCheckChecklist); len(items) > 0 {
			sb.WriteString("## 4. 提出前チェックリスト\n\n")
			for _, item := range items {
				sb.WriteString("- [ ] " + item + "\n")
			}
			sb.WriteString("\n")
		}

		return sanitizeRenderedRulesMarkdown(sb.String())
	}

	// English rulebook rendering
	sb.WriteString("# Writing & Review Rulebook\n\n")
	if ts := sanitizeRuleInline(p.GeneratedAt); ts != "" {
		sb.WriteString("- **Generated At**: " + ts + "\n")
	}
	if author := sanitizeRuleInline(p.AuthorIdentity); author != "" {
		sb.WriteString("- **Author**: " + author + "\n")
	}
	if docCount > 0 {
		if len(docTitles) > 0 {
			sb.WriteString(fmt.Sprintf("- **Source Documents**: %d (%s)\n", docCount, strings.Join(docTitles, ", ")))
		} else {
			sb.WriteString(fmt.Sprintf("- **Source Documents**: %d\n", docCount))
		}
	}
	if summary := sanitizeRuleInline(p.Summary); summary != "" {
		sb.WriteString("- **Summary**: " + summary + "\n")
	}
	sb.WriteString("\n")

	sb.WriteString("## 1. Mandatory Recurrence Prevention Rules\n\n")
	if len(p.RecurrencePatterns) == 0 {
		sb.WriteString("*(No mandatory recurrence prevention rules recorded.)*\n\n")
	}
	for i, rp := range p.RecurrencePatterns {
		id := firstNonEmpty(sanitizeRuleInline(rp.ID), fmt.Sprintf("RP-%02d", i+1))
		title := firstNonEmpty(sanitizeRuleInline(rp.Title), id)
		sev := firstNonEmpty(sanitizeRuleInline(rp.Severity), "medium")
		cat := sanitizeRuleInline(rp.Category)
		if cat != "" {
			sb.WriteString(fmt.Sprintf("### [%s] %s (Severity: `%s` | Category: `%s`)\n", id, title, sev, cat))
		} else {
			sb.WriteString(fmt.Sprintf("### [%s] %s (Severity: `%s`)\n", id, title, sev))
		}
		if rule := sanitizeRuleInline(rp.AvoidanceRule); rule != "" {
			sb.WriteString("- **MUST / AVOID**: " + rule + "\n")
		}
		if desc := sanitizeRuleInline(rp.Description); desc != "" && desc != sanitizeRuleInline(rp.AvoidanceRule) {
			sb.WriteString("- **Rationale**: " + desc + "\n")
		}
		if sigs := sanitizeRuleSlice(rp.TriggerSignals); len(sigs) > 0 {
			sb.WriteString("- **Trigger Signals**: " + strings.Join(sigs, " / ") + "\n")
		}
		for _, ev := range rp.Evidence {
			before := sanitizeRuleInline(ev.Before)
			after := sanitizeRuleInline(ev.After)
			quote := sanitizeRuleInline(ev.Quote)
			if before != "" || after != "" {
				sb.WriteString(fmt.Sprintf("- **Example (Before -> After)**: `%s` -> `%s`", before, after))
				if outcome := sanitizeRuleInline(ev.Outcome); outcome != "" {
					sb.WriteString(fmt.Sprintf(" (%s)", outcome))
				}
				sb.WriteString("\n")
			} else if quote != "" {
				sb.WriteString(fmt.Sprintf("- **Observed Example**: %q", quote))
				if outcome := sanitizeRuleInline(ev.Outcome); outcome != "" {
					sb.WriteString(fmt.Sprintf(" (%s)", outcome))
				}
				sb.WriteString("\n")
			}
		}
		sb.WriteString("\n")
	}

	sb.WriteString("## 2. Reviewer Evaluation Criteria\n\n")
	if len(p.ReviewerCriteria) == 0 {
		sb.WriteString("*(No reviewer evaluation criteria recorded.)*\n\n")
	}
	for i, rc := range p.ReviewerCriteria {
		id := firstNonEmpty(sanitizeRuleInline(rc.ID), fmt.Sprintf("RC-%02d", i+1))
		focus := firstNonEmpty(sanitizeRuleInline(rc.FocusArea), id)
		prio := firstNonEmpty(sanitizeRuleInline(rc.Priority), "medium")
		revLabel := ""
		if rev := sanitizeRuleInline(rc.Reviewer); rev != "" {
			revLabel = " | Reviewer: " + rev
		}
		sb.WriteString(fmt.Sprintf("### [%s] %s (Priority: `%s`%s)\n", id, focus, prio, revLabel))
		if crit := sanitizeRuleInline(rc.Criterion); crit != "" {
			sb.WriteString("- **Evaluation Standard**: " + crit + "\n")
		}
		if style := sanitizeRuleInline(rc.TypicalFeedbackStyle); style != "" {
			sb.WriteString("- **Typical Feedback Style**: " + style + "\n")
		}
		sb.WriteString("\n")
	}

	sb.WriteString("## 3. Preserved Author Style (Do-Not-Rewrite Guardrails)\n\n")
	if len(p.PreservedAuthorStyle) == 0 {
		sb.WriteString("*(No preserved author style guardrails recorded.)*\n\n")
	}
	for i, as := range p.PreservedAuthorStyle {
		id := firstNonEmpty(sanitizeRuleInline(as.ID), fmt.Sprintf("AS-%02d", i+1))
		trait := firstNonEmpty(sanitizeRuleInline(as.Trait), id)
		sb.WriteString(fmt.Sprintf("### [%s] %s\n", id, trait))
		if rule := sanitizeRuleInline(as.DoNotRewriteRule); rule != "" {
			sb.WriteString("- **DO NOT OVERWRITE**: " + rule + "\n")
		}
		if desc := sanitizeRuleInline(as.Description); desc != "" && desc != sanitizeRuleInline(as.DoNotRewriteRule) {
			sb.WriteString("- **Style Note**: " + desc + "\n")
		}
		for _, ex := range sanitizeRuleSlice(as.PositiveExamples) {
			sb.WriteString(fmt.Sprintf("- **Positive Example**: %q\n", ex))
		}
		sb.WriteString("\n")
	}

	if items := sanitizeRuleSlice(p.SelfCheckChecklist); len(items) > 0 {
		sb.WriteString("## 4. Pre-Submission Verification Checklist\n\n")
		for _, item := range items {
			sb.WriteString("- [ ] " + item + "\n")
		}
		sb.WriteString("\n")
	}

	return sanitizeRenderedRulesMarkdown(sb.String())
}

func sanitizeRuleInline(s string) string {
	cleaned := strings.TrimSpace(reInlineWhitespace.ReplaceAllString(s, " "))
	return cleaned
}

func sanitizeRuleSlice(items []string) []string {
	var out []string
	for _, item := range items {
		if clean := sanitizeRuleInline(item); clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func sanitizeRenderedRulesMarkdown(md string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if reRulePersonaHeading.MatchString(trimmed) || reRulePersonaKV.MatchString(trimmed) || reRulePersonaDirect.MatchString(trimmed) {
			lines[i] = "> " + trimmed
		}
	}
	return strings.Join(lines, "\n")
}

// SaveRulesFile renders a WritingProfile as a `--rules`-compatible Markdown rulebook and writes it
// as UTF-8 to outputPath, creating parent directories as needed. Rejects empty paths and "-".
func SaveRulesFile(outputPath string, p *WritingProfile, isJa bool) (string, error) {
	if p == nil {
		return "", errors.New("writing profile is nil")
	}
	trimmed := strings.TrimSpace(outputPath)
	if trimmed == "" {
		return "", errors.New("rules output path is empty")
	}
	if trimmed == "-" {
		return "", errors.New(`stdout ("-") is not supported for rules file output; specify a file path or use --json and read "rulesMarkdown"`)
	}
	if dir := filepath.Dir(trimmed); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", fmt.Errorf("failed to create rules output directory %q: %w", dir, err)
		}
	}
	content := RenderRulesMarkdown(p, isJa)
	if err := os.WriteFile(trimmed, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("failed to write rules file %q: %w", trimmed, err)
	}
	return trimmed, nil
}

// SaveToFile writes a WritingProfile to disk in JSON, Markdown, rules Markdown, both (json+md), or all (json+md+rules) formats.
// Returns the list of written file paths.
func SaveToFile(outputPath string, p *WritingProfile, format string, isJa bool) ([]string, error) {
	trimmedOut := strings.TrimSpace(outputPath)
	if p == nil || trimmedOut == "" {
		return nil, nil
	}
	if trimmedOut == "-" {
		return nil, errors.New(`stdout ("-") is not supported for profile file output; specify a file path or use --json (and read "writingProfile" / "rulesMarkdown")`)
	}
	fmtNorm := strings.ToLower(strings.TrimSpace(format))
	ext := strings.ToLower(filepath.Ext(trimmedOut))
	if fmtNorm == "" {
		switch ext {
		case ".md", ".markdown":
			fmtNorm = "md"
		default:
			fmtNorm = "json"
		}
	}

	if dir := filepath.Dir(trimmedOut); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create output directory %q: %w", dir, err)
		}
	}

	writeJSON := func(target string) error {
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(target, append(b, '\n'), 0o644)
	}
	writeMD := func(target string) error {
		return os.WriteFile(target, []byte(RenderMarkdown(p, isJa)), 0o644)
	}

	var written []string
	switch fmtNorm {
	case "json":
		if err := writeJSON(trimmedOut); err != nil {
			return nil, err
		}
		written = append(written, trimmedOut)
	case "md", "markdown":
		if err := writeMD(trimmedOut); err != nil {
			return nil, err
		}
		written = append(written, trimmedOut)
	case "rules", "rulebook":
		saved, err := SaveRulesFile(trimmedOut, p, isJa)
		if err != nil {
			return nil, err
		}
		written = append(written, saved)
	case "both":
		stem := strings.TrimSuffix(trimmedOut, ext)
		jsonPath := stem + ".json"
		mdPath := stem + ".md"
		if err := writeJSON(jsonPath); err != nil {
			return nil, err
		}
		if err := writeMD(mdPath); err != nil {
			return nil, err
		}
		written = append(written, jsonPath, mdPath)
	case "all":
		stem := strings.TrimSuffix(trimmedOut, ext)
		stem = strings.TrimSuffix(stem, ".rules")
		jsonPath := stem + ".json"
		mdPath := stem + ".md"
		rulesPath := stem + ".rules.md"
		if err := writeJSON(jsonPath); err != nil {
			return nil, err
		}
		if err := writeMD(mdPath); err != nil {
			return nil, err
		}
		if _, err := SaveRulesFile(rulesPath, p, isJa); err != nil {
			return nil, err
		}
		written = append(written, jsonPath, mdPath, rulesPath)
	default:
		return nil, fmt.Errorf("invalid --profile-format %q: must be 'json', 'md', 'rules', 'both', or 'all'", format)
	}
	return written, nil
}

func clipRunes(s string, maxLen int) string {
	r := []rune(strings.TrimSpace(s))
	if maxLen <= 0 || len(r) <= maxLen {
		return string(r)
	}
	return string(r[:maxLen]) + "…"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
