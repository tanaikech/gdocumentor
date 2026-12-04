package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/tanaikech/gdocumentor/internal/gdocs"
	"github.com/tanaikech/gdocumentor/internal/profile"
)

// ProfilePromptOptions configures Feature A (WritingProfile extraction from historical Google Docs).
type ProfilePromptOptions struct {
	Histories      []*gdocs.DocumentHistorySnapshot
	Lang           string
	AuthorIdentity string
	ReviewerFilter string
	CustomPrompt   string
	Persona        string
}

// buildWritingProfileGuidanceSection builds the Feature B prompt addendum instructing the LLM
// to prioritize recurrence-risk detection, cite historical evidence, and respect preserved author style.
func buildWritingProfileGuidanceSection(lp *profile.LoadedProfile, lang string) string {
	if lp == nil {
		return ""
	}
	isJa := NormalizeLanguageCode(lang) == "ja"
	xmlBlock := profile.FormatProfileForPrompt(lp, isJa)
	if xmlBlock == "" {
		return ""
	}
	if isJa {
		return fmt.Sprintf(`### 🧭 過去の執筆・推敲プロファイル適用モード（再発防止＆個性尊重）
以下の <writing_profile> には、この書き手の過去ドキュメントのコメント・提案・修正履歴から抽出された「①再発防止パターン」「②推敲者の基準」「③維持すべき書き手の個性」が構造化されています。

【厳守ルール】
1. **再発リスク箇所の最優先検出**: 過去と同種の指摘・修正を受ける可能性が高い箇所を最優先で特定し、該当する suggestion には必ず `+"`recurrenceRisk`"+`（"high" / "medium" / "low"）、<writing_profile> に**実在する** `+"`profilePatternId`"+`（例: "RP-01"）、および過去の具体経緯を示す `+"`historicalEvidence`"+` を付与してください（架空のIDや存在しない過去文書は絶対に捏造しないこと）。
2. **書き手の個性の保護（上書き禁止）**: `+"`preservedAuthorStyle`"+` に記載された書き手固有の表現・語り口・意図的な文体は修正対象にせず尊重してください。
3. **事前セルフチェックの生成**: `+"`learningSummary.selfCheckChecklist`"+` に、書き手自身が次回から同じ癖を繰り返さないための具体的チェックリスト（3〜5項目）を出力してください。

%s`, xmlBlock)
	}
	return fmt.Sprintf(`### 🧭 Writing Profile Recurrence-Prevention Mode (Prioritize Past Habits & Preserve Author Voice)
The <writing_profile> below contains structured findings extracted from this author's past Google Docs comments, suggestions, and revision diffs across three pillars: (1) Recurrence Prevention Patterns, (2) Reviewer Criteria, and (3) Preserved Author Style.

[Strict Rules]
1. **Prioritize Recurrence Risk**: Actively scan for passages likely to trigger the same feedback/revisions recorded in <writing_profile>. For each matching suggestion, populate `+"`recurrenceRisk`"+` ("high" | "medium" | "low"), the exact existing `+"`profilePatternId`"+` (e.g., "RP-01" or "RC-01" — NEVER invent an ID not present in <writing_profile>), and `+"`historicalEvidence`"+` citing how this tendency was flagged or revised previously.
2. **Respect Preserved Author Style (Do Not Overwrite)**: Strictly honor every `+"`doNotRewriteRule`"+` under `+"`preservedAuthorStyle`"+`; do NOT flatten or rewrite intentional author voice traits.
3. **Pre-Submission Self-Check**: Populate `+"`learningSummary.selfCheckChecklist`"+` with 3–5 concrete self-check items tailored to this document so the author can catch recurring habits independently.

%s`, xmlBlock)
}

// BuildAgentProfilePrompt builds the distilled evidence prompt and JSON response schema for a Host AI Agent
// (0 internal Gemini tokens) to synthesize a WritingProfile from historical Google Docs.
func BuildAgentProfilePrompt(opts ProfilePromptOptions) (string, map[string]any, int) {
	lang := NormalizeLanguageCode(opts.Lang)
	distilled, truncated := profile.DistillHistoriesForPrompt(opts.Histories, 180*1024)
	promptText := buildProfileExtractionPrompt(distilled, lang, opts.AuthorIdentity, opts.ReviewerFilter, opts.CustomPrompt, opts.Persona, 12, 8, 6, 3)
	return promptText, buildProfileResponseSchema(lang), truncated
}

// GenerateWritingProfile synthesizes a structured WritingProfile from one or more DocumentHistorySnapshots,
// automatically switching to Map-Reduce when the document count (>8) or distilled payload (>200 KB) exceeds
// single-pass thresholds, and retrying once with tighter caps if finishReason == MAX_TOKENS.
func (c *Client) GenerateWritingProfile(ctx context.Context, opts ProfilePromptOptions) (*profile.WritingProfile, bool, error) {
	if len(opts.Histories) == 0 {
		return nil, false, errors.New("at least one DocumentHistorySnapshot is required to generate a WritingProfile")
	}
	lang := NormalizeLanguageCode(opts.Lang)
	distilled, truncated := profile.DistillHistoriesForPrompt(opts.Histories, 240*1024)

	if profile.ShouldUseMapReduce(opts.Histories, len(distilled)) {
		prof, err := c.generateWritingProfileMapReduce(ctx, opts, lang)
		if err != nil {
			return nil, true, err
		}
		prof.ExtractionStats.TruncatedItems += truncated
		return prof, true, nil
	}

	prof, err := c.generateSinglePassProfile(ctx, distilled, opts, lang, 12, 8, 6, 3)
	if err != nil {
		if strings.Contains(err.Error(), "MAX_TOKENS") {
			// Automatic single retry with tighter item caps to prevent JSON truncation
			prof, err = c.generateSinglePassProfile(ctx, distilled, opts, lang, 7, 5, 4, 2)
		}
		if err != nil {
			return nil, false, err
		}
	}
	prof.ExtractionStats.TruncatedItems += truncated
	return prof, false, nil
}

func (c *Client) generateSinglePassProfile(
	ctx context.Context,
	distilledXML string,
	opts ProfilePromptOptions,
	lang string,
	maxPatterns, maxCriteria, maxStyle, maxEvidence int,
) (*profile.WritingProfile, error) {
	promptText := buildProfileExtractionPrompt(
		distilledXML,
		lang,
		opts.AuthorIdentity,
		opts.ReviewerFilter,
		opts.CustomPrompt,
		opts.Persona,
		maxPatterns,
		maxCriteria,
		maxStyle,
		maxEvidence,
	)

	genCfg := map[string]any{
		"responseMimeType": "application/json",
		"responseSchema":   buildProfileResponseSchema(lang),
	}
	if SupportsTemperature(c.model) {
		genCfg["temperature"] = 0.2
	}

	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]any{{"text": promptText}},
			},
		},
		"generationConfig": genCfg,
	}

	rawJSON, finishReason, err := c.callGenerateContentWithFinishReason(ctx, payload)
	if err != nil {
		return nil, err
	}

	var result profile.WritingProfile
	if err := json.Unmarshal([]byte(rawJSON), &result); err != nil {
		if finishReason == "MAX_TOKENS" {
			return nil, fmt.Errorf("Gemini WritingProfile JSON truncated at finishReason=MAX_TOKENS [model=%s]: %w", c.model, err)
		}
		return nil, fmt.Errorf("failed to parse Gemini WritingProfile JSON: %w (raw: %s)", err, rawJSON)
	}
	return &result, nil
}

func (c *Client) generateWritingProfileMapReduce(
	ctx context.Context,
	opts ProfilePromptOptions,
	lang string,
) (*profile.WritingProfile, error) {
	const batchSize = 4
	var batches [][]*gdocs.DocumentHistorySnapshot
	for i := 0; i < len(opts.Histories); i += batchSize {
		end := min(i+batchSize, len(opts.Histories))
		batches = append(batches, opts.Histories[i:end])
	}

	type mapRes struct {
		idx  int
		prof *profile.WritingProfile
		err  error
	}
	results := make([]mapRes, len(batches))
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup

	for i, b := range batches {
		wg.Add(1)
		go func(idx int, batch []*gdocs.DocumentHistorySnapshot) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			batchXML, _ := profile.DistillHistoriesForPrompt(batch, 160*1024)
			p, err := c.generateSinglePassProfile(ctx, batchXML, opts, lang, 8, 6, 4, 2)
			results[idx] = mapRes{idx: idx, prof: p, err: err}
		}(i, b)
	}
	wg.Wait()

	var partialJSONs []string
	for _, r := range results {
		if r.err != nil {
			return nil, fmt.Errorf("Map-Reduce batch %d failed: %w", r.idx+1, r.err)
		}
		if r.prof != nil {
			if b, err := json.Marshal(r.prof); err == nil {
				partialJSONs = append(partialJSONs, fmt.Sprintf("<batch_profile index=\"%d\">\n%s\n</batch_profile>", r.idx+1, string(b)))
			}
		}
	}
	if len(partialJSONs) == 0 {
		return nil, errors.New("Map-Reduce produced no partial writing profiles")
	}

	reduceInput := "<partial_writing_profiles>\n" + strings.Join(partialJSONs, "\n") + "\n</partial_writing_profiles>"
	reduceOpts := opts
	reduceNote := "Merge, deduplicate, and synthesize the partial writing profiles across all batches into one unified WritingProfile, aggregating frequency and docCount accurately and keeping the top 2–3 strongest evidence items per pattern."
	if strings.TrimSpace(reduceOpts.CustomPrompt) != "" {
		reduceOpts.CustomPrompt = reduceNote + "\n" + reduceOpts.CustomPrompt
	} else {
		reduceOpts.CustomPrompt = reduceNote
	}

	prof, err := c.generateSinglePassProfile(ctx, reduceInput, reduceOpts, lang, 12, 8, 6, 3)
	if err != nil && strings.Contains(err.Error(), "MAX_TOKENS") {
		prof, err = c.generateSinglePassProfile(ctx, reduceInput, reduceOpts, lang, 7, 5, 4, 2)
	}
	return prof, err
}

func buildProfileExtractionPrompt(
	distilledXML, lang, authorIdentity, reviewerFilter, customPrompt, persona string,
	maxPatterns, maxCriteria, maxStyle, maxEvidence int,
) string {
	isJa := lang == "ja"
	filters := ""
	if strings.TrimSpace(authorIdentity) != "" {
		filters += fmt.Sprintf("\n- Target Author Identity: %s", strings.TrimSpace(authorIdentity))
	}
	if strings.TrimSpace(reviewerFilter) != "" {
		filters += fmt.Sprintf("\n- Focus Reviewer Filter: %s", strings.TrimSpace(reviewerFilter))
	}
	if strings.TrimSpace(customPrompt) != "" {
		filters += fmt.Sprintf("\n- Custom Instructions: %s", strings.TrimSpace(customPrompt))
	}

	if isJa {
		personaHeader := "あなたは多様な文章（技術書・論文・ブログ・小説・ビジネス文書）の推敲履歴を分析し、書き手の成長を支援するシニアエディター兼ライティングコーチ（DocuMentor AI）です。"
		if strings.TrimSpace(persona) != "" {
			personaHeader = fmt.Sprintf("【カスタムペルソナ】\n%s\n\n上記の立場・専門性を保ちつつ、推敲履歴から執筆プロファイルを抽出してください。", strings.TrimSpace(persona))
		}
		return fmt.Sprintf(`%s

以下の Google Docs 履歴データ（未解決の提案、解決済みを含むコメント・返信、版間差分、採否履歴、および書き手の文体サンプル）を精査し、「どのような指摘・提案がなされ、結果としてどう修正・採否されたか」を客観的に評価してください。
そして、次の**3つの観点を明確に分離・構造化**した JSON（WritingProfile）を生成してください。
※すべての説明文・タイトル・ルール・チェックリストは**100%%自然な日本語**で記述してください。%s

### 抽出の3本柱と厳格ルール:
1. **`+"`recurrencePatterns`"+`（再発防止パターン — 最大 %d 件）**:
   - 繰り返し指摘・修正されやすい書き手の癖・弱点（表現の冗長性、論理の飛躍、構成・用語・トーンの揺れ等）を抽出。
   - 各項目に連番 ID（`+"`RP-01`"+`, `+"`RP-02`"+`, ...）、`+"`frequency`"+`（出現回数）、`+"`docCount`"+`（出現文書数）、具体的な `+"`triggerSignals`"+`、`+"`avoidanceRule`"+`、および提供データ内に実在する根拠 `+"`evidence`"+`（最大 %d 件）を必ず付与。
2. **`+"`reviewerCriteria`"+`（推敲者の指摘・修正基準 — 最大 %d 件）**:
   - 推敲側（レビューア）が重視しているチェックポイント、厳格に見る観点、典型的な修正スタイルを `+"`RC-01`"+`, `+"`RC-02`"+`, ... として整理。
3. **`+"`preservedAuthorStyle`"+`（維持すべき書き手の個性・スタイル — 最大 %d 件）**:
   - 採否履歴で却下・維持された表現や、文体サンプルから読み取れる書き手固有の魅力・語り口を `+"`AS-01`"+`, `+"`AS-02`"+`, ... として抽出し、「修正対象とせず尊重すべき基準（`+"`doNotRewriteRule`"+`）」を明記。
4. **`+"`selfCheckChecklist`"+`（執筆・提出前のセルフチェック項目 — 3〜7件）**:
   - 書き手が次回執筆時に自力で再発を防げる具体的な確認リスト。
5. **捏造禁止（認識論的厳密性）**:
   - 提供データに含まれない文書ID・引用・修正履歴は一切創作しないでください。データが乏しい場合は件数を無理に水増しせず、確認できた事実のみを出力してください。

### 解析対象の履歴データ:
%s`, personaHeader, filters, maxPatterns, maxEvidence, maxCriteria, maxStyle, distilledXML)
	}

	langDisplay := LanguageDisplayName(lang)
	personaHeader := "You are a senior editor and writing coach (DocuMentor AI) specializing in analyzing historical review feedback across technical writing, academic papers, blogs, fiction, and business prose."
	if strings.TrimSpace(persona) != "" {
		personaHeader = fmt.Sprintf("[Custom Persona]\n%s\n\nEmbodying the persona above, synthesize the WritingProfile from the historical review data.", strings.TrimSpace(persona))
	}
	return fmt.Sprintf(`%s

Analyze the historical Google Docs data below (pending suggestions, open & resolved comments/replies, actual revision diffs, decision outcomes, and author prose samples). Evaluate what feedback was given and how it was revised, accepted, or rejected, and output a structured JSON WritingProfile separating **three distinct pillars** (write all descriptions, rules, and checklist items in natural %s):%s

### Three Pillars & Strict Rules:
1. **`+"`recurrencePatterns`"+` (Recurrence Prevention Patterns — max %d items)**:
   - Recurring writer habits/weaknesses (wordiness, logic gaps, structure/terminology/tone drift, etc.).
   - Assign sequential IDs (`+"`RP-01`"+`, `+"`RP-02`"+`, ...), `+"`frequency`"+`, `+"`docCount`"+`, `+"`triggerSignals`"+`, concrete `+"`avoidanceRule`"+`, and grounded `+"`evidence`"+` (max %d refs each) strictly from the provided data.
2. **`+"`reviewerCriteria`"+` (Reviewer Criteria & Standards — max %d items)**:
   - Evaluation checkpoints and typical correction standards emphasized by reviewers (`+"`RC-01`"+`, `+"`RC-02`"+`, ...).
3. **`+"`preservedAuthorStyle`"+` (Preserved Author Style & Voice — max %d items)**:
   - Author-specific stylistic traits and intentional choices (including rejected suggestions or consistent voice in samples) that future coaching MUST respect (`+"`AS-01`"+`, `+"`AS-02`"+`, ..., with explicit `+"`doNotRewriteRule`"+`).
4. **`+"`selfCheckChecklist`"+` (Pre-Submission Self-Check Checklist — 3–7 items)**:
   - Actionable self-review questions so the author prevents recurring issues before submitting.
5. **Zero Fabrication**:
   - NEVER invent document IDs, quotes, or revision diffs not present in the provided data. If evidence is sparse, emit fewer, strictly factual items.

### Historical Review Data:
%s`, personaHeader, langDisplay, filters, maxPatterns, maxEvidence, maxCriteria, maxStyle, distilledXML)
}

func buildProfileResponseSchema(lang string) map[string]any {
	isJa := NormalizeLanguageCode(lang) == "ja"
	evidenceSchema := map[string]any{
		"type": "OBJECT",
		"properties": map[string]any{
			"docId":      map[string]any{"type": "STRING"},
			"docTitle":   map[string]any{"type": "STRING"},
			"sourceType": map[string]any{"type": "STRING"},
			"sourceId":   map[string]any{"type": "STRING"},
			"reviewer":   map[string]any{"type": "STRING"},
			"quote":      map[string]any{"type": "STRING"},
			"before":     map[string]any{"type": "STRING"},
			"after":      map[string]any{"type": "STRING"},
			"outcome":    map[string]any{"type": "STRING"},
		},
		"required": []string{"docId", "sourceType"},
	}

	descSummary := "Executive summary of the author's recurring patterns, reviewer focus areas, and stylistic strengths."
	if isJa {
		descSummary = "【必ず日本語で記述】書き手の再発傾向・推敲者の重視観点・維持すべき個性の総合サマリー。"
	}

	return map[string]any{
		"type": "OBJECT",
		"properties": map[string]any{
			"summary": map[string]any{
				"type":        "STRING",
				"description": descSummary,
			},
			"authorIdentity": map[string]any{
				"type": "STRING",
			},
			"recurrencePatterns": map[string]any{
				"type": "ARRAY",
				"items": map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"id":             map[string]any{"type": "STRING"},
						"category":       map[string]any{"type": "STRING"},
						"title":          map[string]any{"type": "STRING"},
						"description":    map[string]any{"type": "STRING"},
						"severity":       map[string]any{"type": "STRING"},
						"frequency":      map[string]any{"type": "INTEGER"},
						"docCount":       map[string]any{"type": "INTEGER"},
						"triggerSignals": map[string]any{"type": "ARRAY", "items": map[string]any{"type": "STRING"}},
						"avoidanceRule":  map[string]any{"type": "STRING"},
						"evidence":       map[string]any{"type": "ARRAY", "items": evidenceSchema},
					},
					"required": []string{"id", "category", "title", "description", "severity", "frequency", "docCount", "avoidanceRule"},
				},
			},
			"reviewerCriteria": map[string]any{
				"type": "ARRAY",
				"items": map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"id":                   map[string]any{"type": "STRING"},
						"reviewer":             map[string]any{"type": "STRING"},
						"focusArea":            map[string]any{"type": "STRING"},
						"criterion":            map[string]any{"type": "STRING"},
						"priority":             map[string]any{"type": "STRING"},
						"typicalFeedbackStyle": map[string]any{"type": "STRING"},
						"evidence":             map[string]any{"type": "ARRAY", "items": evidenceSchema},
					},
					"required": []string{"id", "focusArea", "criterion", "priority"},
				},
			},
			"preservedAuthorStyle": map[string]any{
				"type": "ARRAY",
				"items": map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"id":               map[string]any{"type": "STRING"},
						"trait":            map[string]any{"type": "STRING"},
						"description":      map[string]any{"type": "STRING"},
						"doNotRewriteRule": map[string]any{"type": "STRING"},
						"positiveExamples": map[string]any{"type": "ARRAY", "items": map[string]any{"type": "STRING"}},
					},
					"required": []string{"id", "trait", "description", "doNotRewriteRule"},
				},
			},
			"selfCheckChecklist": map[string]any{
				"type":  "ARRAY",
				"items": map[string]any{"type": "STRING"},
			},
		},
		"required": []string{"summary", "recurrencePatterns", "reviewerCriteria", "preservedAuthorStyle", "selfCheckChecklist"},
	}
}
