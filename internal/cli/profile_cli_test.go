package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tanaikech/gdocumentor/internal/profile"
)

func TestParseArgsProfileAdviseAndSingleDocGuard(t *testing.T) {
	opts, err := ParseArgs([]string{
		"profile", "-d", "docA,docB", "-d", "docC",
		"--max-revisions", "3", "--profile-format", "both",
		"--author", "Kanshi", "--exclude-ai-comments", "--fail-fast",
		"-o", "out.json", "-l", "ja",
	})
	if err != nil {
		t.Fatalf("ParseArgs(profile) failed: %v", err)
	}
	if opts.Command != "profile" || len(opts.DocIDs) != 3 || opts.MaxRevisions != 3 || !opts.HasMaxRevisions || !opts.ExcludeAIComments || !opts.FailFast {
		t.Fatalf("unexpected parsed profile opts: %+v", opts)
	}

	// `advise` maps to `proofread`
	advOpts, err := ParseArgs([]string{"advise", "--profile", "p.json", "-d", "t1,t2"})
	if err != nil || advOpts.Command != "proofread" || advOpts.ProfilePath != "p.json" || len(advOpts.DocIDs) != 2 {
		t.Fatalf("unexpected parsed advise opts: %+v err=%v", advOpts, err)
	}

	// Single-doc command (`inspect`) rejects multiple -d IDs
	inspectOpts, err := ParseArgs([]string{"inspect", "-d", "doc1,doc2"})
	if err != nil {
		t.Fatalf("ParseArgs(inspect) unexpected error: %v", err)
	}
	if _, execErr := ExecuteOptions(context.Background(), inspectOpts, nil); execErr == nil || !strings.Contains(execErr.Error(), "single --doc-id") {
		t.Fatalf("expected single-doc guard error on inspect -d doc1,doc2, got: %v", execErr)
	}
}

func TestPipeSafetyProfileStdinNoCollision(t *testing.T) {
	// Passing both -i - and --profile - must return an explicit conflict error
	var outBuf, errBuf bytes.Buffer
	err := Run(context.Background(), []string{"proofread", "--no-auth", "-i", "-", "--profile", "-"}, strings.NewReader("{}"), &outBuf, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "cannot read both target input") {
		t.Fatalf("expected stdin collision error when both -i - and --profile - are passed, got: %v", err)
	}

	// Piping `gdocumentor profile --json` output into `proofread --no-auth --profile - -i local.md`
	tmp := t.TempDir()
	draftPath := filepath.Join(tmp, "draft.md")
	_ = os.WriteFile(draftPath, []byte("This is basically very good work.\n"), 0o644)

	var seenPrompt string
	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenPrompt = string(b)
		respJSON := `{
			"overallFeedback": "Good draft with one recurring filler phrase.",
			"learningSummary": {
				"revisionsDigest": "Removed filler adverb.",
				"weakPointsAndHabits": ["Filler adverbs"],
				"actionableTips": ["Be concrete"],
				"selfCheckChecklist": ["Check for 'basically' before submitting"]
			},
			"existingSuggestionsNote": "",
			"suggestions": [{
				"originalText": "basically very good",
				"suggestedText": "solid",
				"category": "Conciseness",
				"reason": "Avoid vague filler words.",
				"learningPoint": "Use concrete adjectives.",
				"recurrenceRisk": "high",
				"profilePatternId": "RP-01",
				"historicalEvidence": "Flagged previously in Spec A."
			}],
			"elementSuggestions": []
		}`
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{"parts": []map[string]any{{"text": respJSON}}}},
			},
		})
	}))
	defer gemSrv.Close()

	pipedProfile := `{"success":true,"command":"profile","writingProfile":{"schemaVersion":"1.0","summary":"Test","recurrencePatterns":[{"id":"RP-01","category":"Conciseness","title":"Filler words","description":"Avoid basically","severity":"high","frequency":3,"docCount":2,"avoidanceRule":"Remove basically"}],"reviewerCriteria":[],"preservedAuthorStyle":[],"selfCheckChecklist":["Check filler words"]}}`
	outReport := filepath.Join(tmp, "report.md")
	outBuf.Reset()
	errBuf.Reset()

	err = Run(context.Background(), []string{
		"proofread", "--no-auth",
		"--profile", "-",
		"-i", draftPath,
		"-o", outReport,
		"--api-key", "test-key",
		"--gemini-base-url", gemSrv.URL,
		"--json",
	}, strings.NewReader(pipedProfile), &outBuf, &errBuf)
	if err != nil {
		t.Fatalf("piped --profile - run failed: %v (stderr: %s)", err, errBuf.String())
	}
	if !strings.Contains(seenPrompt, "<writing_profile") || !strings.Contains(seenPrompt, "RP-01") {
		t.Errorf("expected <writing_profile> with RP-01 in Gemini prompt")
	}
	if strings.Contains(seenPrompt, `"writingProfile":{"schemaVersion"`) && strings.Contains(seenPrompt, "<target_file path=\"stdin\"") {
		t.Errorf("piped profile JSON leaked into StdinContent as target manuscript!")
	}

	reportBytes, err := os.ReadFile(outReport)
	if err != nil {
		t.Fatalf("failed to read local report: %v", err)
	}
	if !strings.Contains(string(reportBytes), "RP-01") || !strings.Contains(string(reportBytes), "Pre-Submission Self-Check Checklist") {
		t.Errorf("expected recurrence badge & self-check checklist in local report, got:\n%s", string(reportBytes))
	}
}

func TestEndToEndProfileOneStepAndMCPZeroToken(t *testing.T) {
	var docsSrvURL string
	docsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/documents/") && strings.HasSuffix(r.URL.Path, ":batchUpdate"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"writeControl": map[string]any{"requiredRevisionId": "rev2"},
				"replies":      []map[string]any{{"createSuggestion": map[string]any{"suggestionId": "sug.new"}}},
			})
		case strings.HasPrefix(r.URL.Path, "/v1/documents/"):
			docID := strings.TrimPrefix(r.URL.Path, "/v1/documents/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"documentId": docID,
				"revisionId": "rev1",
				"title":      "Doc " + docID,
				"tabs": []map[string]any{
					{
						"tabProperties": map[string]any{"tabId": "t.0", "title": "Main"},
						"documentTab": map[string]any{
							"body": map[string]any{
								"content": []map[string]any{
									{
										"paragraph": map[string]any{
											"elements": []map[string]any{
												{"startIndex": 1, "endIndex": 46, "textRun": map[string]any{"content": "This approach is basically very effective.\n"}},
											},
										},
									},
								},
							},
						},
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/comments"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"comments": []map[string]any{
					{
						"id":       "c1",
						"author":   map[string]any{"displayName": "Reviewer"},
						"content":  "Avoid 'basically very'.",
						"resolved": true,
						"quotedFileContent": map[string]any{
							"value": "basically very",
						},
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/revisions"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"revisions": []map[string]any{
					{"id": "1", "exportLinks": map[string]string{"text/plain": docsSrvURL + "/exp/1"}},
					{"id": "2", "exportLinks": map[string]string{"text/plain": docsSrvURL + "/exp/2"}},
				},
			})
		case r.URL.Path == "/exp/1":
			_, _ = w.Write([]byte("This approach is basically very effective.\n"))
		case r.URL.Path == "/exp/2":
			_, _ = w.Write([]byte("This approach is measurably effective.\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer docsSrv.Close()
	docsSrvURL = docsSrv.URL

	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		rawReq, _ := json.Marshal(req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(rawReq), "<historical_documents>") {
			profJSON := `{
				"summary": "Recurring filler adverb pattern detected.",
				"recurrencePatterns": [{
					"id": "RP-01",
					"category": "Conciseness",
					"title": "Filler adverbs",
					"description": "Frequent use of 'basically very'.",
					"severity": "high",
					"frequency": 2,
					"docCount": 2,
					"avoidanceRule": "Replace with concrete evidence."
				}],
				"reviewerCriteria": [{"id": "RC-01", "focusArea": "Precision", "criterion": "Use measurable claims", "priority": "high"}],
				"preservedAuthorStyle": [{"id": "AS-01", "trait": "Direct structure", "description": "Clear short sentences", "doNotRewriteRule": "Keep concise sentence cadence."}],
				"selfCheckChecklist": ["Remove 'basically' and 'very'."]
			}`
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{"content": map[string]any{"parts": []map[string]any{{"text": profJSON}}}},
				},
			})
			return
		}
		proofJSON := `{
			"overallFeedback": "Profile-guided review complete.",
			"learningSummary": {
				"revisionsDigest": "Caught recurring filler phrase.",
				"weakPointsAndHabits": ["Filler adverbs"],
				"actionableTips": ["Quantify effectiveness"],
				"selfCheckChecklist": ["Scan for 'basically'"]
			},
			"existingSuggestionsNote": "",
			"suggestions": [{
				"originalText": "basically very effective",
				"suggestedText": "measurably effective",
				"category": "Conciseness",
				"reason": "Matches recurring habit RP-01.",
				"learningPoint": "Replace filler with concrete metrics.",
				"recurrenceRisk": "high",
				"profilePatternId": "RP-01",
				"historicalEvidence": "Previously revised in Doc hist1."
			}],
			"elementSuggestions": []
		}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{"parts": []map[string]any{{"text": proofJSON}}}},
			},
		})
	}))
	defer gemSrv.Close()

	tmp := t.TempDir()
	savedProfile := filepath.Join(tmp, "learned.json")

	// 1. One-step `--learn-from hist1,hist2 --save-profile learned.json -d target1,target2`
	opts := &Options{
		Command:         "proofread",
		DocIDs:          []string{"target1", "target2"},
		LearnFrom:       []string{"hist1", "hist2"},
		SaveProfilePath: savedProfile,
		Mode:            "suggest",
		Lang:            "en",
		APIKey:          "test-key",
		AccessToken:     "test-token",
		DocsBaseURL:     docsSrv.URL + "/v1",
		DriveBaseURL:    docsSrv.URL + "/drive/v3",
		GeminiBaseURL:   gemSrv.URL,
		JSONOutput:      true,
	}
	out, err := ExecuteOptions(context.Background(), opts, nil)
	if err != nil {
		t.Fatalf("1-step --learn-from multi-doc proofread failed: %v", err)
	}
	if len(out.BatchResults) != 2 {
		t.Fatalf("expected 2 batch results for target1,target2, got %d", len(out.BatchResults))
	}
	if _, statErr := os.Stat(savedProfile); statErr != nil {
		t.Fatalf("expected --save-profile file %q to exist: %v", savedProfile, statErr)
	}

	// 2. MCP Server: tools/list includes gdocumentor_profile (7 tools total) + 0-token Host-AI Phase 1 & Phase 2
	t.Setenv("GEMINI_API_KEY", "")
	mcpIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"gdocumentor_profile","arguments":{"docIds":["hist1","hist2"],"lang":"ja"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gdocumentor_profile","arguments":{"outputPath":"mcp_profile.json","workDir":` + mustJSONStr(tmp) + `,"aiProfileResult":{"summary":"Host AI profile","recurrencePatterns":[{"id":"RP-01","category":"Style","title":"Filler","description":"d","severity":"high","frequency":2,"docCount":2,"avoidanceRule":"r"}],"reviewerCriteria":[],"preservedAuthorStyle":[],"selfCheckChecklist":["c1"]}}}}`,
	}, "\n") + "\n"

	var mcpOut bytes.Buffer
	err = RunMCPServer(context.Background(), strings.NewReader(mcpIn), &mcpOut, &mcpServerOverrides{
		DocsBaseURL:  docsSrv.URL + "/v1",
		DriveBaseURL: docsSrv.URL + "/drive/v3",
		AccessToken:  "test-token",
		WorkDir:      tmp,
	})
	if err != nil {
		t.Fatalf("RunMCPServer failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(mcpOut.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON-RPC responses, got %d: %s", len(lines), mcpOut.String())
	}
	if !strings.Contains(lines[0], `"gdocumentor_profile"`) {
		t.Errorf("tools/list missing gdocumentor_profile: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"requiresAgentAI":true`) || !strings.Contains(lines[1], `phase1_prepared_for_agent_ai`) {
		t.Errorf("expected 0-token Phase 1 preparedContext for gdocumentor_profile, got: %s", lines[1])
	}
	if !strings.Contains(lines[2], `"isError":false`) {
		t.Errorf("expected Phase 2 aiProfileResult save to succeed without GEMINI_API_KEY, got: %s", lines[2])
	}
	loadedMCP, err := profile.LoadFromFile(filepath.Join(tmp, "mcp_profile.json"))
	if err != nil || loadedMCP.Structured == nil || loadedMCP.Structured.Summary != "Host AI profile" {
		t.Fatalf("failed to reload MCP Phase 2 saved profile: %+v err=%v", loadedMCP, err)
	}
}

func mustJSONStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestProfilePhase2ExportRulesAndMCPDispatch(t *testing.T) {
	tmp := t.TempDir()
	sampleProf := &profile.WritingProfile{
		SchemaVersion: "1.0",
		Summary:       "Recurring filler adverbs and missing metrics.",
		RecurrencePatterns: []profile.RecurrencePattern{
			{
				ID:            "RP-01",
				Category:      "Conciseness",
				Title:         "Filler adverbs",
				Description:   "Remove 'basically' and 'very'.",
				Severity:      "high",
				Frequency:     3,
				DocCount:      2,
				AvoidanceRule: "Replace vague adverbs with concrete metrics.",
			},
		},
		ReviewerCriteria: []profile.ReviewerCriterion{
			{
				ID:        "RC-01",
				Reviewer:  "Tech Reviewer",
				FocusArea: "Precision",
				Criterion: "Specify units and latency numbers.",
				Priority:  "high",
			},
		},
		PreservedAuthorStyle: []profile.PreservedStyleTrait{
			{
				ID:               "AS-01",
				Trait:            "Key takeaway bullets",
				Description:      "Short numbered takeaways.",
				DoNotRewriteRule: "Keep 'Key takeaway:' lead-in bullets intact.",
			},
		},
		SelfCheckChecklist: []string{"Remove filler adverbs before sharing."},
	}
	profBytes, err := json.Marshal(sampleProf)
	if err != nil {
		t.Fatal(err)
	}
	profFile := filepath.Join(tmp, "phase2_input.json")
	if err := os.WriteFile(profFile, profBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. CLI Phase 2: --ai-profile-result @file --export-rules team_rules.md -o saved_profile.json --json
	var stdout, stderr bytes.Buffer
	err = Run(context.Background(), []string{
		"profile",
		"--work-dir", tmp,
		"--ai-profile-result", "@" + profFile,
		"-o", "saved_profile.json",
		"--export-rules", "team_rules.md",
		"--json",
	}, nil, &stdout, &stderr)
	if err != nil {
		t.Fatalf("Phase 2 CLI --export-rules failed: %v (stderr: %s)", err, stderr.String())
	}
	var out CLIOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("failed to decode CLIOutput JSON: %v\n%s", err, stdout.String())
	}
	wantRulesPath := filepath.Join(tmp, "team_rules.md")
	wantProfPath := filepath.Join(tmp, "saved_profile.json")
	if !out.Success || out.RulesOutputPath != wantRulesPath || out.OutputFilePath != wantProfPath {
		t.Fatalf("unexpected CLIOutput paths: %+v", out)
	}
	if len(out.ProfileOutputPaths) != 2 {
		t.Fatalf("expected 2 ProfileOutputPaths, got %v", out.ProfileOutputPaths)
	}
	if !strings.Contains(out.RulesMarkdown, "RP-01") || !strings.Contains(out.RulesMarkdown, "AS-01") {
		t.Fatalf("expected RulesMarkdown to contain RP-01 and AS-01, got:\n%s", out.RulesMarkdown)
	}
	diskRules, err := os.ReadFile(wantRulesPath)
	if err != nil || !strings.Contains(string(diskRules), "RP-01") {
		t.Fatalf("expected exported rules file %q to contain RP-01 (err=%v)", wantRulesPath, err)
	}

	// Verify TUI report renders saved --rules rulebook line
	var tuiBuf bytes.Buffer
	RenderWritingProfileReport(&tuiBuf, &out)
	if !strings.Contains(tuiBuf.String(), wantRulesPath) || !strings.Contains(tuiBuf.String(), "--rules") {
		t.Fatalf("expected TUI report to show saved --rules path, got:\n%s", tuiBuf.String())
	}

	// 2. CLI Phase 2: --profile-format all -o bundle_out
	stdout.Reset()
	stderr.Reset()
	err = Run(context.Background(), []string{
		"profile",
		"--work-dir", tmp,
		"--ai-profile-result", "@" + profFile,
		"--profile-format", "all",
		"-o", "bundle_out",
		"--json",
	}, nil, &stdout, &stderr)
	if err != nil {
		t.Fatalf("Phase 2 --profile-format all failed: %v", err)
	}
	var allOut CLIOutput
	if err := json.Unmarshal(stdout.Bytes(), &allOut); err != nil {
		t.Fatalf("failed to decode allOut JSON: %v", err)
	}
	if len(allOut.ProfileOutputPaths) != 3 || !strings.HasSuffix(allOut.RulesOutputPath, ".rules.md") {
		t.Fatalf("expected 3 paths and .rules.md RulesOutputPath for format=all, got: paths=%v rulesOut=%q", allOut.ProfileOutputPaths, allOut.RulesOutputPath)
	}

	// 3. CLI Phase 2: --profile-format rules (no -o, no --export-rules) -> populates RulesMarkdown in JSON without writing files
	stdout.Reset()
	stderr.Reset()
	err = Run(context.Background(), []string{
		"profile",
		"--ai-profile-result", "@" + profFile,
		"--profile-format", "rules",
		"--json",
	}, nil, &stdout, &stderr)
	if err != nil {
		t.Fatalf("Phase 2 --profile-format rules (stdout JSON) failed: %v", err)
	}
	var rulesOnlyOut CLIOutput
	if err := json.Unmarshal(stdout.Bytes(), &rulesOnlyOut); err != nil {
		t.Fatalf("failed to decode rulesOnlyOut: %v", err)
	}
	if rulesOnlyOut.RulesOutputPath != "" || len(rulesOnlyOut.ProfileOutputPaths) != 0 || !strings.Contains(rulesOnlyOut.RulesMarkdown, "RP-01") {
		t.Fatalf("expected RulesMarkdown populated with no files written, got: %+v", rulesOnlyOut)
	}

	// 4. MCP Server: schema check + dispatch for exportRulesPath, profileFormat: "rules", and validation errors
	t.Setenv("GEMINI_API_KEY", "")
	mcpIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"gdocumentor_profile","arguments":{"workDir":` + mustJSONStr(tmp) + `,"outputPath":"mcp_p.json","exportRulesPath":"mcp_rules.md","aiProfileResult":` + string(profBytes) + `}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gdocumentor_profile","arguments":{"profileFormat":"rules","aiProfileResult":` + string(profBytes) + `}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"gdocumentor_profile","arguments":{"exportRulesPath":"-","aiProfileResult":` + string(profBytes) + `}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"gdocumentor_profile","arguments":{"profileFormat":"xml","aiProfileResult":` + string(profBytes) + `}}}`,
	}, "\n") + "\n"

	var mcpOut bytes.Buffer
	if err := RunMCPServer(context.Background(), strings.NewReader(mcpIn), &mcpOut, &mcpServerOverrides{WorkDir: tmp}); err != nil {
		t.Fatalf("RunMCPServer failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(mcpOut.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 MCP responses, got %d:\n%s", len(lines), mcpOut.String())
	}

	// Check tools/list schema for gdocumentor_profile
	var listResp struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &listResp); err != nil {
		t.Fatalf("failed to decode tools/list: %v", err)
	}
	foundProfileSchema := false
	for _, tool := range listResp.Result.Tools {
		if tool["name"] == "gdocumentor_profile" {
			foundProfileSchema = true
			schema, _ := tool["inputSchema"].(map[string]any)
			props, _ := schema["properties"].(map[string]any)
			if _, ok := props["exportRulesPath"]; !ok {
				t.Errorf("gdocumentor_profile schema missing exportRulesPath")
			}
			pf, _ := props["profileFormat"].(map[string]any)
			enumRaw, _ := json.Marshal(pf["enum"])
			for _, want := range []string{`"json"`, `"md"`, `"rules"`, `"both"`, `"all"`} {
				if !strings.Contains(string(enumRaw), want) {
					t.Errorf("gdocumentor_profile profileFormat enum missing %s: %s", want, string(enumRaw))
				}
			}
		}
	}
	if !foundProfileSchema {
		t.Fatalf("gdocumentor_profile not found in tools/list")
	}

	// Response 2: exportRulesPath + outputPath
	if !strings.Contains(lines[1], `"isError":false`) || !strings.Contains(lines[1], `"rulesOutputPath"`) || !strings.Contains(lines[1], `"rulesMarkdown"`) {
		t.Errorf("expected MCP exportRulesPath call to return rulesOutputPath & rulesMarkdown, got: %s", lines[1])
	}
	if _, err := os.Stat(filepath.Join(tmp, "mcp_rules.md")); err != nil {
		t.Errorf("expected mcp_rules.md to exist on disk: %v", err)
	}

	// Response 3: profileFormat: "rules" without outputPath returns rulesMarkdown
	if !strings.Contains(lines[2], `"isError":false`) || !strings.Contains(lines[2], `"rulesMarkdown"`) {
		t.Errorf("expected MCP profileFormat=rules call to return rulesMarkdown, got: %s", lines[2])
	}

	// Response 4 & 5: invalid "-" and "xml" return isError:true
	if !strings.Contains(lines[3], `"isError":true`) {
		t.Errorf("expected MCP exportRulesPath='-' to return isError:true, got: %s", lines[3])
	}
	if !strings.Contains(lines[4], `"isError":true`) {
		t.Errorf("expected MCP profileFormat='xml' to return isError:true, got: %s", lines[4])
	}
}
