package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/tanaikech/gdocumentor/internal/gdocs"
	"github.com/tanaikech/gdocumentor/internal/gemini"
	"github.com/tanaikech/gdocumentor/internal/profile"
)

func collectDocIDs(primary string, list []string, fallbackInputs []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(raw string) {
		for _, part := range splitCommaOrKeep(raw) {
			id := gdocs.ExtractDocumentID(part)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	if strings.TrimSpace(primary) != "" {
		add(primary)
	}
	for _, d := range list {
		add(d)
	}
	for _, inp := range fallbackInputs {
		if strings.TrimSpace(inp) == "-" {
			continue
		}
		add(inp)
	}
	return out
}

func resolvePathInWorkDir(p, workDir string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || trimmed == "-" {
		return trimmed
	}
	if filepath.IsAbs(trimmed) || strings.TrimSpace(workDir) == "" {
		return trimmed
	}
	return filepath.Join(strings.TrimSpace(workDir), trimmed)
}

// executeProfileCommand implements Feature A (`gdocumentor profile`):
// extracts pending suggestions, open/resolved Drive comments, revision diffs, and Decision Record outcomes
// across one or more Google Docs and synthesizes a structured 3-pillar WritingProfile (JSON / Markdown).
func executeProfileCommand(
	ctx context.Context,
	opts *Options,
	docsClient *gdocs.Client,
	geminiClient *gemini.Client,
	spin *Spinner,
	resolvedModel string,
	hintOnly bool,
	isJa bool,
) (*CLIOutput, error) {
	docIDs := collectDocIDs(opts.DocID, opts.DocIDs, opts.Inputs)

	// Phase 2 Host-AI fast path: if aiProfileResult was already provided without requiring a re-fetch
	if opts.AIProfileResult != nil && len(docIDs) == 0 {
		prof := opts.AIProfileResult
		profile.EnrichMetadata(prof, nil, opts.Lang, opts.AuthorFilter, false, nil)
		var writtenPaths []string
		if outPath := resolvePathInWorkDir(opts.OutputPath, opts.WorkDir); outPath != "" {
			paths, err := profile.SaveToFile(outPath, prof, opts.ProfileFormat, isJa)
			if err != nil {
				return nil, err
			}
			writtenPaths = paths
		}
		outFile := ""
		if len(writtenPaths) > 0 {
			outFile = writtenPaths[0]
		}
		return &CLIOutput{
			Success:            true,
			Command:            "profile",
			Model:              resolvedModel,
			Mode:               opts.Mode,
			HintOnly:           hintOnly,
			Language:           opts.Lang,
			OutputFilePath:     outFile,
			ProfileOutputPaths: writtenPaths,
			WritingProfile:     prof,
		}, nil
	}

	if len(docIDs) == 0 {
		if isJa {
			return nil, errors.New("profile コマンドには1件以上の Google ドキュメント ID または URL（-d <docId1>,<docId2>）を指定してください")
		}
		return nil, errors.New("profile command requires at least one Google Document ID or URL (-d <docId1>,<docId2> or positional args)")
	}

	maxRevs := gdocs.DefaultMaxRevisions
	if opts.HasMaxRevisions {
		maxRevs = opts.MaxRevisions
	}

	if isJa {
		spin.Start(fmt.Sprintf("Step 1/2: %d件の Google ドキュメントからコメント・提案・版間差分を並列取得中...", len(docIDs)))
	} else {
		spin.Start(fmt.Sprintf("Step 1/2: Fetching comments, suggestions, and revision diffs across %d Google Document(s)...", len(docIDs)))
	}

	histories, docErrors, err := docsClient.FetchMultipleDocumentHistories(ctx, docIDs, gdocs.HistoryFetchOptions{
		TabID:             opts.TabID,
		MaxRevisions:      maxRevs,
		ExcludeAIComments: opts.ExcludeAIComments,
		FailFast:          opts.FailFast,
	})
	if err != nil {
		return nil, err
	}

	totalComments, totalSugs, totalDiffs := 0, 0, 0
	var warnings []string
	for _, h := range histories {
		totalComments += len(h.Comments)
		totalSugs += len(h.PendingSuggestions)
		totalDiffs += len(h.RevisionDiffs)
		warnings = append(warnings, h.Warnings...)
	}
	for _, de := range docErrors {
		warnings = append(warnings, fmt.Sprintf("skipped document %s: %s", de.DocumentID, de.Error))
	}

	if isJa {
		spin.Stop(fmt.Sprintf("Step 1/2: %d件のドキュメントを解析完了（コメント %d件 / 未解決提案 %d件 / 版間差分 %d件）",
			len(histories), totalComments, totalSugs, totalDiffs))
	} else {
		spin.Stop(fmt.Sprintf("Step 1/2: Collected history from %d document(s) (%d comments, %d pending suggestions, %d revision diffs)",
			len(histories), totalComments, totalSugs, totalDiffs))
	}

	var prof *profile.WritingProfile
	usedMapReduce := false

	if opts.AIProfileResult != nil {
		prof = opts.AIProfileResult
		profile.EnrichMetadata(prof, histories, opts.Lang, opts.AuthorFilter, false, nil)
		if isJa {
			spin.Stop(fmt.Sprintf("Step 2/2: エージェントAIが生成した執筆プロファイルを受領しました（再発防止パターン %d件）", len(prof.RecurrencePatterns)))
		} else {
			spin.Stop(fmt.Sprintf("Step 2/2: Received Host-AI WritingProfile (%d recurrence pattern(s))", len(prof.RecurrencePatterns)))
		}
	} else if opts.PrepareOnly || opts.UseAgentAI || geminiClient == nil {
		agentPrompt, schema, truncated := gemini.BuildAgentProfilePrompt(gemini.ProfilePromptOptions{
			Histories:      histories,
			Lang:           opts.Lang,
			AuthorIdentity: opts.AuthorFilter,
			ReviewerFilter: opts.ReviewerFilter,
			CustomPrompt:   opts.Prompt,
			Persona:        opts.Persona,
		})
		tmpProf := &profile.WritingProfile{}
		profile.EnrichMetadata(tmpProf, histories, opts.Lang, opts.AuthorFilter, false, nil)
		tmpProf.ExtractionStats.TruncatedItems = truncated
		return &CLIOutput{
			Success:         true,
			Command:         "profile",
			Model:           resolvedModel,
			Mode:            opts.Mode,
			HintOnly:        hintOnly,
			Language:        opts.Lang,
			RequiresAgentAI: true,
			DocumentID:      histories[0].DocumentID,
			DocumentURL:     histories[0].DocumentURL,
			DocumentTitle:   histories[0].Title,
			DocErrors:       docErrors,
			Warnings:        warnings,
			PreparedContext: &AgentPreparedContext{
				Phase:                "phase1_prepared_for_agent_ai",
				NextStepInstructions: "Synthesize the structured 3-pillar WritingProfile JSON yourself using your own LLM following coachingPrompt and expectedJsonSchema, then call gdocumentor_profile again with docIds and aiProfileResult (plus outputPath/profileFormat if saving locally), OR pass the resulting WritingProfile directly into gdocumentor_proofread as writingProfile.",
				DocumentID:           histories[0].DocumentID,
				DocumentURL:          histories[0].DocumentURL,
				SourceDocuments:      tmpProf.SourceDocuments,
				CoachingPrompt:       agentPrompt,
				ExpectedJSONSchema:   schema,
			},
		}, nil
	} else {
		if isJa {
			spin.Start(fmt.Sprintf("Step 2/2: %s で執筆・推敲プロファイル（3観点）を抽出・構造化中...", resolvedModel))
		} else {
			spin.Start(fmt.Sprintf("Step 2/2: Synthesizing 3-pillar WritingProfile with %s...", resolvedModel))
		}
		var genErr error
		prof, usedMapReduce, genErr = geminiClient.GenerateWritingProfile(ctx, gemini.ProfilePromptOptions{
			Histories:      histories,
			Lang:           opts.Lang,
			AuthorIdentity: opts.AuthorFilter,
			ReviewerFilter: opts.ReviewerFilter,
			CustomPrompt:   opts.Prompt,
			Persona:        opts.Persona,
		})
		if genErr != nil {
			return nil, genErr
		}
		profile.EnrichMetadata(prof, histories, opts.Lang, opts.AuthorFilter, usedMapReduce, nil)
		if isJa {
			spin.Stop(fmt.Sprintf("Step 2/2: 執筆プロファイルを抽出完了（再発防止 %d件 / 推敲者基準 %d件 / 書き手の個性 %d件）",
				len(prof.RecurrencePatterns), len(prof.ReviewerCriteria), len(prof.PreservedAuthorStyle)))
		} else {
			spin.Stop(fmt.Sprintf("Step 2/2: Synthesized WritingProfile (%d recurrence patterns, %d reviewer criteria, %d preserved style traits)",
				len(prof.RecurrencePatterns), len(prof.ReviewerCriteria), len(prof.PreservedAuthorStyle)))
		}
	}

	var writtenPaths []string
	if outPath := resolvePathInWorkDir(opts.OutputPath, opts.WorkDir); outPath != "" {
		paths, saveErr := profile.SaveToFile(outPath, prof, opts.ProfileFormat, isJa)
		if saveErr != nil {
			return nil, saveErr
		}
		writtenPaths = paths
	}
	outFile := ""
	if len(writtenPaths) > 0 {
		outFile = writtenPaths[0]
	}

	return &CLIOutput{
		Success:            true,
		Command:            "profile",
		Model:              resolvedModel,
		Mode:               opts.Mode,
		HintOnly:           hintOnly,
		Language:           opts.Lang,
		OutputFilePath:     outFile,
		ProfileOutputPaths: writtenPaths,
		DocumentID:         histories[0].DocumentID,
		DocumentURL:        histories[0].DocumentURL,
		DocumentTitle:      histories[0].Title,
		WritingProfile:     prof,
		DocErrors:          docErrors,
		Warnings:           warnings,
	}, nil
}

// resolveLoadedProfile resolves a WritingProfile for Feature B (`proofread` / `advise`) from:
// 1. Inline `opts.WritingProfile` (MCP / --input-json)
// 2. Stdin `opts.ProfileContent` (`--profile -`)
// 3. Local file `opts.ProfilePath` (`--profile <path>`)
// 4. One-step extraction via `--learn-from <doc1,doc2>` (optionally saving via `--save-profile`)
func resolveLoadedProfile(
	ctx context.Context,
	opts *Options,
	docsClient *gdocs.Client,
	geminiClient *gemini.Client,
	spin *Spinner,
	resolvedModel string,
	isJa bool,
) (*profile.LoadedProfile, string, []string, error) {
	if opts.WritingProfile != nil {
		return &profile.LoadedProfile{
			Structured: opts.WritingProfile,
			Format:     "json",
			SourcePath: "inline",
		}, "inline", nil, nil
	}
	if strings.TrimSpace(opts.ProfilePath) == "-" {
		lp, err := profile.LoadFromBytes([]byte(opts.ProfileContent))
		if err != nil {
			return nil, "", nil, fmt.Errorf("failed to parse --profile from stdin: %w", err)
		}
		lp.SourcePath = "stdin"
		return lp, "stdin", nil, nil
	}
	if strings.TrimSpace(opts.ProfilePath) != "" {
		resolved := resolvePathInWorkDir(opts.ProfilePath, opts.WorkDir)
		lp, err := profile.LoadFromFile(resolved)
		if err != nil {
			return nil, "", nil, err
		}
		return lp, resolved, nil, nil
	}
	if len(opts.LearnFrom) > 0 {
		if opts.NoAuth {
			return nil, "", nil, errors.New("--learn-from requires a Google OAuth2 Access Token to fetch historical Google Docs (cannot be combined with --no-auth; extract a profile first and pass --profile <file> with --no-auth)")
		}
		if geminiClient == nil {
			return nil, "", nil, errors.New("--learn-from in 1-step mode requires internal Gemini API (in MCP Host-AI mode, call gdocumentor_profile first and pass writingProfile to gdocumentor_proofread)")
		}
		profileOpts := *opts
		profileOpts.Command = "profile"
		profileOpts.DocID = ""
		profileOpts.DocIDs = opts.LearnFrom
		profileOpts.Inputs = nil
		profileOpts.OutputPath = opts.SaveProfilePath
		profOut, err := executeProfileCommand(ctx, &profileOpts, docsClient, geminiClient, spin, resolvedModel, false, isJa)
		if err != nil {
			return nil, "", nil, fmt.Errorf("failed during --learn-from profile extraction: %w", err)
		}
		if profOut == nil || profOut.WritingProfile == nil {
			return nil, "", nil, errors.New("--learn-from did not produce a WritingProfile")
		}
		src := fmt.Sprintf("learn-from(%d docs)", len(opts.LearnFrom))
		return &profile.LoadedProfile{
			Structured: profOut.WritingProfile,
			Format:     "json",
			SourcePath: src,
		}, src, profOut.ProfileOutputPaths, nil
	}
	return nil, "", nil, nil
}

// RenderWritingProfileReport prints the rich TUI report for `gdocumentor profile`.
func RenderWritingProfileReport(w io.Writer, out *CLIOutput) {
	if w == nil || out == nil || out.WritingProfile == nil {
		return
	}
	p := out.WritingProfile
	isJa := out.Language == "ja"
	sep := strings.Repeat("─", 74)

	fmt.Fprintf(w, "\n%s%s%s\n", ansiCyan, sep, ansiReset)
	if isJa {
		fmt.Fprintf(w, "%s🧭 執筆・推敲プロファイル抽出完了 (Writing Profile v%s)%s\n", ansiBold+ansiCyan, p.SchemaVersion, ansiReset)
		fmt.Fprintf(w, "   解析文書: %s%d件%s │ コメント: %s%d件%s │ 未解決提案: %s%d件%s │ 版間差分: %s%d件%s\n",
			ansiGreen, p.ExtractionStats.DocumentsAnalyzed, ansiReset,
			ansiYellow, p.ExtractionStats.TotalComments, ansiReset,
			ansiMagenta, p.ExtractionStats.TotalSuggestions, ansiReset,
			ansiCyan, p.ExtractionStats.TotalRevDiffs, ansiReset)
	} else {
		fmt.Fprintf(w, "%s🧭 Writing & Review Profile Synthesized (v%s)%s\n", ansiBold+ansiCyan, p.SchemaVersion, ansiReset)
		fmt.Fprintf(w, "   Documents: %s%d%s │ Comments: %s%d%s │ Pending Suggestions: %s%d%s │ Revision Diffs: %s%d%s\n",
			ansiGreen, p.ExtractionStats.DocumentsAnalyzed, ansiReset,
			ansiYellow, p.ExtractionStats.TotalComments, ansiReset,
			ansiMagenta, p.ExtractionStats.TotalSuggestions, ansiReset,
			ansiCyan, p.ExtractionStats.TotalRevDiffs, ansiReset)
	}

	if strings.TrimSpace(p.Summary) != "" {
		fmt.Fprintf(w, "\n%s\n", p.Summary)
	}

	if len(p.RecurrencePatterns) > 0 {
		hdr := "⚠️ 1. Recurrence Prevention Patterns:"
		if isJa {
			hdr = "⚠️ 1. 再発防止パターン（書き手の弱点・修正されやすい癖）:"
		}
		fmt.Fprintf(w, "\n%s%s%s\n", ansiBold+ansiRed, hdr, ansiReset)
		for _, rp := range p.RecurrencePatterns {
			fmt.Fprintf(w, "   %s[%s]%s %s%s%s (%s, freq=%d, docs=%d)\n",
				ansiBold+ansiYellow, rp.ID, ansiReset, ansiBold, rp.Title, ansiReset, rp.Severity, rp.Frequency, rp.DocCount)
			fmt.Fprintf(w, "      → %s\n", rp.AvoidanceRule)
		}
	}

	if len(p.ReviewerCriteria) > 0 {
		hdr := "🔍 2. Reviewer Criteria:"
		if isJa {
			hdr = "🔍 2. 推敲者の指摘・修正基準:"
		}
		fmt.Fprintf(w, "\n%s%s%s\n", ansiBold+ansiMagenta, hdr, ansiReset)
		for _, rc := range p.ReviewerCriteria {
			fmt.Fprintf(w, "   %s[%s]%s %s — %s\n", ansiBold+ansiCyan, rc.ID, ansiReset, rc.FocusArea, rc.Criterion)
		}
	}

	if len(p.PreservedAuthorStyle) > 0 {
		hdr := "✨ 3. Preserved Author Style (Do Not Overwrite):"
		if isJa {
			hdr = "✨ 3. 維持すべき書き手の個性・スタイル:"
		}
		fmt.Fprintf(w, "\n%s%s%s\n", ansiBold+ansiGreen, hdr, ansiReset)
		for _, as := range p.PreservedAuthorStyle {
			fmt.Fprintf(w, "   %s[%s]%s %s — %s\n", ansiBold+ansiGreen, as.ID, ansiReset, as.Trait, as.DoNotRewriteRule)
		}
	}

	if len(p.SelfCheckChecklist) > 0 {
		hdr := "✅ 4. Pre-Submission Self-Check Checklist:"
		if isJa {
			hdr = "✅ 4. 執筆・提出前のセルフチェックリスト:"
		}
		fmt.Fprintf(w, "\n%s%s%s\n", ansiBold+ansiCyan, hdr, ansiReset)
		for _, item := range p.SelfCheckChecklist {
			fmt.Fprintf(w, "   [ ] %s\n", item)
		}
	}

	if len(out.Warnings) > 0 {
		fmt.Fprintf(w, "\n%s⚠️ Warnings (%d):%s\n", ansiYellow, len(out.Warnings), ansiReset)
		for _, warn := range out.Warnings {
			fmt.Fprintf(w, "   • %s\n", warn)
		}
	}

	for _, savedPath := range out.ProfileOutputPaths {
		RenderLocalOutputBox(w, savedPath, false, isJa)
	}
	fmt.Fprintf(w, "%s%s%s\n", ansiCyan, sep, ansiReset)
}

// RenderMultiDocProofreadReport prints a consolidated TUI summary when multiple target Google Docs were reviewed.
func RenderMultiDocProofreadReport(w io.Writer, out *CLIOutput) {
	if w == nil || out == nil {
		return
	}
	isJa := out.Language == "ja"
	sep := strings.Repeat("═", 74)
	fmt.Fprintf(w, "\n%s%s%s\n", ansiCyan, sep, ansiReset)
	if isJa {
		fmt.Fprintf(w, "%s📚 複数 Google ドキュメント一括推敲完了 (%d件成功 / %d件エラー)%s\n",
			ansiBold+ansiCyan, len(out.BatchResults), len(out.DocErrors), ansiReset)
	} else {
		fmt.Fprintf(w, "%s📚 Multi-Document Proofreading Complete (%d succeeded / %d failed)%s\n",
			ansiBold+ansiCyan, len(out.BatchResults), len(out.DocErrors), ansiReset)
	}
	for i, res := range out.BatchResults {
		fmt.Fprintf(w, "\n%s--- [%d/%d] %s (%s) ---%s\n", ansiBold+ansiYellow, i+1, len(out.BatchResults), res.DocumentTitle, res.DocumentID, ansiReset)
		RenderCoachingReport(w, res)
	}
	for _, de := range out.DocErrors {
		fmt.Fprintf(w, "%s✖ [%s] %s%s\n", ansiRed, de.DocumentID, de.Error, ansiReset)
	}
}
