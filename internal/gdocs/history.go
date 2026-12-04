package gdocs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
)

const (
	// DefaultMaxCommentPages bounds Drive API v3 comments.list pagination (10 * 100 = 1,000 comments/doc).
	DefaultMaxCommentPages = 10
	// DefaultMaxRevisions bounds how many historical revisions are exported per Google Doc.
	DefaultMaxRevisions = 5
	// MaxRevisionExportBytes caps a single historical revision text/plain export (5 MB) for memory safety.
	MaxRevisionExportBytes = 5 * 1024 * 1024
	// MaxDiffHunksPerDoc caps how many revision diff hunks are retained per document.
	MaxDiffHunksPerDoc = 30
	// MaxDiffHunkRunes caps each before/after snippet inside a RevisionDiffHunk.
	MaxDiffHunkRunes = 400
	// MaxSampleParagraphsPerDoc bounds positive author-style sample paragraphs extracted per document.
	MaxSampleParagraphsPerDoc = 3
	// MaxSampleCharsPerDoc bounds total runes of author-style sample prose extracted per document.
	MaxSampleCharsPerDoc = 1500
)

// DriveCommentAuthor represents the author metadata of a Drive API v3 comment or reply.
type DriveCommentAuthor struct {
	DisplayName  string `json:"displayName,omitempty"`
	EmailAddress string `json:"emailAddress,omitempty"`
	Me           bool   `json:"me,omitempty"`
}

// DriveCommentReply represents a single reply in a Drive API v3 comment thread.
type DriveCommentReply struct {
	ID          string             `json:"id"`
	Author      DriveCommentAuthor `json:"author"`
	Content     string             `json:"content"`
	Action      string             `json:"action,omitempty"` // "resolve" or "reopen"
	Deleted     bool               `json:"deleted,omitempty"`
	CreatedTime string             `json:"createdTime,omitempty"`
	ModifiedTime string            `json:"modifiedTime,omitempty"`
}

// DriveComment represents a comment thread retrieved via Google Drive API v3 `comments.list`
// (and optionally merged with Docs API v1 ActiveComment / ResolvedReview data).
type DriveComment struct {
	ID            string              `json:"id"`
	Author        DriveCommentAuthor  `json:"author"`
	Content       string              `json:"content"`
	QuotedText    string              `json:"quotedText,omitempty"`
	Resolved      bool                `json:"resolved"`
	Deleted       bool                `json:"deleted,omitempty"`
	CreatedTime   string              `json:"createdTime,omitempty"`
	ModifiedTime  string              `json:"modifiedTime,omitempty"`
	SuggestionID  string              `json:"suggestionId,omitempty"`
	ThreadType    string              `json:"threadType,omitempty"` // "COMMENT" or "SUGGESTION"
	Resolution    string              `json:"resolution,omitempty"` // "OPEN", "RESOLVED", "ACCEPTED", "REJECTED"
	IsAIGenerated bool                `json:"isAiGenerated,omitempty"`
	Replies       []DriveCommentReply `json:"replies,omitempty"`
}

// DriveRevision represents a revision metadata entry from Drive API v3 `revisions.list`.
type DriveRevision struct {
	ID                string             `json:"id"`
	ModifiedTime      string             `json:"modifiedTime,omitempty"`
	LastModifyingUser DriveCommentAuthor `json:"lastModifyingUser,omitempty"`
	ExportLinks       map[string]string  `json:"exportLinks,omitempty"`
}

// RevisionDiffHunk represents a compact before/after textual change between two sampled revisions.
type RevisionDiffHunk struct {
	FromRevisionID string `json:"fromRevisionId"`
	ToRevisionID   string `json:"toRevisionId"`
	ModifiedTime   string `json:"modifiedTime,omitempty"`
	ModifiedBy     string `json:"modifiedBy,omitempty"`
	Before         string `json:"before"`
	After          string `json:"after"`
}

// HistoryFetchOptions controls how FetchDocumentHistory and FetchMultipleDocumentHistories collect data.
type HistoryFetchOptions struct {
	TabID             string
	MaxRevisions      int  // <= 0 skips Drive revision export; default 5 when unset via caller
	MaxCommentPages   int  // default DefaultMaxCommentPages (10)
	ExcludeAIComments bool // if true, filters out DocuMentor AI's own signature comments/suggestions
	MaxConcurrency    int  // default 3 concurrent documents
	FailFast          bool // if true, abort multi-doc fetch on first error; default false (warn + continue)
}

// DocumentHistorySnapshot aggregates all extractable review, suggestion, comment, decision, and revision signals
// from a single Google Document without mutating any local Decision Record state.
type DocumentHistorySnapshot struct {
	DocumentID           string                 `json:"documentId"`
	DocumentURL          string                 `json:"documentUrl"`
	Title                string                 `json:"title"`
	TabCount             int                    `json:"tabCount"`
	CharCount            int                    `json:"charCount"`
	PendingSuggestions   []ExistingSuggestion   `json:"pendingSuggestions,omitempty"`
	Comments             []DriveComment         `json:"comments,omitempty"`
	ResolvedReviews      []ResolvedReview       `json:"resolvedReviews,omitempty"`
	RevisionDiffs        []RevisionDiffHunk     `json:"revisionDiffs,omitempty"`
	SampleParagraphs     []string               `json:"sampleParagraphs,omitempty"`
	DecisionRecord       *DecisionRecordSummary `json:"decisionRecord,omitempty"`
	Reviewers            []string               `json:"reviewers,omitempty"`
	CommentsStatus       string                 `json:"commentsStatus"`  // "ok", "permission_denied", "truncated", "error"
	RevisionsStatus      string                 `json:"revisionsStatus"` // "ok", "skipped", "permission_denied", "no_export_links", "export_limit_exceeded", "insufficient_revisions", "error"
	Warnings             []string               `json:"warnings,omitempty"`
	TotalRevisionsListed int                    `json:"totalRevisionsListed,omitempty"`
	SampledRevisions     int                    `json:"sampledRevisions,omitempty"`
}

// MultiDocHistoryError records a non-fatal per-document fetch error when FailFast is false.
type MultiDocHistoryError struct {
	DocumentID string `json:"documentId"`
	Error      string `json:"error"`
}

// FetchDriveComments retrieves open and resolved comments (with replies and quotedFileContent)
// via Google Drive API v3 `comments.list`, enforcing the mandatory `fields` query parameter and page cap.
func (c *Client) FetchDriveComments(ctx context.Context, docID string, maxPages int) ([]DriveComment, string, error) {
	cleanID := ExtractDocumentID(docID)
	if cleanID == "" {
		return nil, "error", errors.New("invalid Google Document ID")
	}
	if maxPages <= 0 {
		maxPages = DefaultMaxCommentPages
	}

	const fields = "nextPageToken,comments(id,author(displayName,emailAddress,me),content,quotedFileContent(value,mimeType),resolved,deleted,createdTime,modifiedTime,replies(id,author(displayName,emailAddress,me),content,action,deleted,createdTime,modifiedTime))"

	var out []DriveComment
	pageToken := ""
	statusLabel := "ok"

	for page := 0; page < maxPages; page++ {
		q := url.Values{}
		q.Set("fields", fields)
		q.Set("pageSize", "100")
		q.Set("includeDeleted", "false")
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := fmt.Sprintf("%s/files/%s/comments?%s", c.driveBaseURL, url.PathEscape(cleanID), q.Encode())

		status, body, _, err := c.authMgr.DoGoogleGetWithRetry(ctx, endpoint)
		if err != nil {
			return out, "error", err
		}
		if status == http.StatusForbidden || status == http.StatusUnauthorized {
			return out, "permission_denied", fmt.Errorf("Drive comments.list permission denied (%d): %s", status, strings.TrimSpace(string(body)))
		}
		if status != http.StatusOK {
			return out, "error", fmt.Errorf("Drive comments.list error (%d): %s", status, strings.TrimSpace(string(body)))
		}

		var resp struct {
			NextPageToken string `json:"nextPageToken"`
			Comments      []struct {
				ID                string             `json:"id"`
				Author            DriveCommentAuthor `json:"author"`
				Content           string             `json:"content"`
				Resolved          bool               `json:"resolved"`
				Deleted           bool               `json:"deleted"`
				CreatedTime       string             `json:"createdTime"`
				ModifiedTime      string             `json:"modifiedTime"`
				QuotedFileContent *struct {
					Value    string `json:"value"`
					MimeType string `json:"mimeType"`
				} `json:"quotedFileContent"`
				Replies []DriveCommentReply `json:"replies"`
			} `json:"comments"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return out, "error", fmt.Errorf("failed to parse Drive comments.list response: %w", err)
		}

		for _, raw := range resp.Comments {
			if raw.Deleted {
				continue
			}
			var cleanReplies []DriveCommentReply
			for _, r := range raw.Replies {
				if r.Deleted {
					continue
				}
				cleanReplies = append(cleanReplies, r)
			}
			quoted := ""
			if raw.QuotedFileContent != nil {
				quoted = strings.TrimSpace(raw.QuotedFileContent.Value)
			}
			resState := "OPEN"
			if raw.Resolved {
				resState = "RESOLVED"
			}
			dc := DriveComment{
				ID:           strings.TrimSpace(raw.ID),
				Author:       raw.Author,
				Content:      strings.TrimSpace(raw.Content),
				QuotedText:   quoted,
				Resolved:     raw.Resolved,
				CreatedTime:  raw.CreatedTime,
				ModifiedTime: raw.ModifiedTime,
				ThreadType:   "COMMENT",
				Resolution:   resState,
				Replies:      cleanReplies,
			}
			dc.IsAIGenerated = isDriveCommentAIGenerated(dc)
			out = append(out, dc)
		}

		if strings.TrimSpace(resp.NextPageToken) == "" {
			break
		}
		pageToken = strings.TrimSpace(resp.NextPageToken)
		if page == maxPages-1 {
			statusLabel = "truncated"
		}
	}

	return out, statusLabel, nil
}

// FetchDriveRevisionsAndDiffs lists revisions via Drive API v3 `revisions.list`, samples up to maxRevisions
// (earliest + evenly spaced + latest), downloads each revision's `exportLinks["text/plain"]` with bounded
// concurrency and a 5 MB safety cap, and computes compact paragraph/line-level RevisionDiffHunks.
func (c *Client) FetchDriveRevisionsAndDiffs(ctx context.Context, docID string, maxRevisions int) ([]RevisionDiffHunk, int, int, string, []string) {
	if maxRevisions <= 0 {
		return nil, 0, 0, "skipped", nil
	}
	cleanID := ExtractDocumentID(docID)
	if cleanID == "" {
		return nil, 0, 0, "error", []string{"invalid Google Document ID"}
	}

	const fields = "nextPageToken,revisions(id,modifiedTime,lastModifyingUser(displayName,emailAddress,me),exportLinks)"
	var allRevs []DriveRevision
	pageToken := ""
	for page := 0; page < 5; page++ {
		q := url.Values{}
		q.Set("fields", fields)
		q.Set("pageSize", "200")
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := fmt.Sprintf("%s/files/%s/revisions?%s", c.driveBaseURL, url.PathEscape(cleanID), q.Encode())
		status, body, _, err := c.authMgr.DoGoogleGetWithRetry(ctx, endpoint)
		if err != nil {
			return nil, 0, 0, "error", []string{fmt.Sprintf("revisions.list failed for %s: %v", cleanID, err)}
		}
		if status == http.StatusForbidden || status == http.StatusUnauthorized {
			return nil, 0, 0, "permission_denied", []string{fmt.Sprintf("revisions.list skipped for %s (HTTP %d — requires Editor/Owner role and Drive scope)", cleanID, status)}
		}
		if status != http.StatusOK {
			return nil, 0, 0, "error", []string{fmt.Sprintf("revisions.list returned HTTP %d for %s", status, cleanID)}
		}

		var resp struct {
			NextPageToken string          `json:"nextPageToken"`
			Revisions     []DriveRevision `json:"revisions"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, 0, 0, "error", []string{fmt.Sprintf("failed to parse revisions.list for %s: %v", cleanID, err)}
		}
		allRevs = append(allRevs, resp.Revisions...)
		if strings.TrimSpace(resp.NextPageToken) == "" {
			break
		}
		pageToken = strings.TrimSpace(resp.NextPageToken)
	}

	totalListed := len(allRevs)
	if totalListed < 2 {
		return nil, totalListed, totalListed, "insufficient_revisions", nil
	}

	sampled := sampleRevisions(allRevs, maxRevisions)

	type exportedRev struct {
		idx      int
		rev      DriveRevision
		text     string
		err      error
		tooLarge bool
	}

	results := make([]exportedRev, len(sampled))
	sem := make(chan struct{}, 2) // max 2 concurrent revision exports per doc
	var wg sync.WaitGroup

	for i, rev := range sampled {
		exportURL := strings.TrimSpace(rev.ExportLinks["text/plain"])
		if exportURL == "" {
			results[i] = exportedRev{idx: i, rev: rev, err: errors.New("missing text/plain exportLink")}
			continue
		}
		wg.Add(1)
		go func(idx int, r DriveRevision, dlURL string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			status, body, _, err := c.authMgr.DoGoogleGetWithRetry(ctx, dlURL)
			if err != nil {
				results[idx] = exportedRev{idx: idx, rev: r, err: err}
				return
			}
			if status == http.StatusForbidden && strings.Contains(strings.ToLower(string(body)), "exportsizelimitexceeded") {
				results[idx] = exportedRev{idx: idx, rev: r, tooLarge: true, err: errors.New("exportSizeLimitExceeded (>10MB)")}
				return
			}
			if status != http.StatusOK {
				results[idx] = exportedRev{idx: idx, rev: r, err: fmt.Errorf("revision export HTTP %d", status)}
				return
			}
			if len(body) > MaxRevisionExportBytes {
				body = body[:MaxRevisionExportBytes]
			}
			results[idx] = exportedRev{
				idx:  idx,
				rev:  r,
				text: strings.TrimPrefix(string(body), "\uFEFF"),
			}
		}(i, rev, exportURL)
	}
	wg.Wait()

	var valid []exportedRev
	var warnings []string
	hadTooLarge := false
	for _, r := range results {
		if r.tooLarge {
			hadTooLarge = true
		}
		if r.err == nil && strings.TrimSpace(r.text) != "" {
			valid = append(valid, r)
		}
	}

	if len(valid) < 2 {
		if hadTooLarge {
			warnings = append(warnings, fmt.Sprintf("revision export exceeded 10 MB Google Drive export limit for %s", cleanID))
			return nil, totalListed, len(valid), "export_limit_exceeded", warnings
		}
		return nil, totalListed, len(valid), "no_export_links", warnings
	}

	var hunks []RevisionDiffHunk
	for i := 1; i < len(valid); i++ {
		prev := valid[i-1]
		curr := valid[i]
		pairHunks := computeParagraphDiffHunks(prev.rev, curr.rev, prev.text, curr.text, MaxDiffHunksPerDoc-len(hunks))
		hunks = append(hunks, pairHunks...)
		if len(hunks) >= MaxDiffHunksPerDoc {
			break
		}
	}

	return hunks, totalListed, len(valid), "ok", warnings
}

// FetchDocumentHistory collects all available review, suggestion, comment, decision, and revision signals
// for a single Google Document without mutating local Decision Record files.
func (c *Client) FetchDocumentHistory(ctx context.Context, docID string, opts HistoryFetchOptions) (*DocumentHistorySnapshot, error) {
	cleanID := ExtractDocumentID(docID)
	if cleanID == "" {
		return nil, fmt.Errorf("invalid Google Document ID or URL: %q", docID)
	}

	rawDocJSON, err := c.FetchRawDocumentJSONWithRetry(ctx, cleanID)
	if err != nil {
		return nil, err
	}

	snap := &DocumentHistorySnapshot{
		DocumentID:      cleanID,
		DocumentURL:     DocumentURL(cleanID),
		Title:           strings.TrimSpace(getString(rawDocJSON, "title")),
		CommentsStatus:  "ok",
		RevisionsStatus: "skipped",
	}

	// Parse target tab or all non-summary tabs without mutating Decision Record state
	var tabsToParse []string
	if strings.TrimSpace(opts.TabID) != "" {
		tabsToParse = []string{strings.TrimSpace(opts.TabID)}
	} else {
		allTabs := flattenDocumentTabs(getSlice(rawDocJSON, "tabs"))
		for _, t := range allTabs {
			if len(allTabs) > 1 && IsDocuMentorSummaryTab(t, "") {
				continue
			}
			tid := strings.TrimSpace(getString(getMap(t, "tabProperties"), "tabId"))
			if tid != "" {
				tabsToParse = append(tabsToParse, tid)
			}
		}
		if len(tabsToParse) == 0 {
			tabsToParse = []string{""}
		}
	}
	snap.TabCount = len(tabsToParse)

	var (
		docsActiveComments []ActiveComment
		docsResolved       []ResolvedReview
		seenSugIDs         = make(map[string]bool)
		seenActiveIDs      = make(map[string]bool)
		seenResolvedIDs    = make(map[string]bool)
		sampleChars        = 0
	)

	for _, tid := range tabsToParse {
		parsed := ParseDocumentStructure(rawDocJSON, ParseOptions{
			PreferredTabID:        tid,
			SelectionOnly:         false,
			SkipDecisionReconcile: true,
		})
		if snap.Title == "" && parsed.Title != "" {
			snap.Title = parsed.Title
		}
		snap.CharCount += parsed.CharCount

		for _, s := range parsed.ExistingSuggestions {
			if opts.ExcludeAIComments && s.IsAIGenerated {
				continue
			}
			if s.ID != "" && seenSugIDs[s.ID] {
				continue
			}
			if s.ID != "" {
				seenSugIDs[s.ID] = true
			}
			snap.PendingSuggestions = append(snap.PendingSuggestions, s)
		}
		for _, ac := range parsed.ExistingComments {
			if ac.CommentID != "" && seenActiveIDs[ac.CommentID] {
				continue
			}
			if ac.CommentID != "" {
				seenActiveIDs[ac.CommentID] = true
			}
			docsActiveComments = append(docsActiveComments, ac)
		}
		for _, rr := range parsed.ResolvedReviews {
			if opts.ExcludeAIComments && HasDocuMentorAISignatureOnResolved(rr) {
				continue
			}
			key := firstNonEmpty(rr.CommentID, rr.SuggestionID)
			if key != "" && seenResolvedIDs[key] {
				continue
			}
			if key != "" {
				seenResolvedIDs[key] = true
			}
			docsResolved = append(docsResolved, rr)
		}

		// Extract 2-3 clean representative prose paragraphs for Pillar 3 (Preserved Author Style)
		for _, blk := range parsed.EditableBlocks {
			if len(snap.SampleParagraphs) >= MaxSampleParagraphsPerDoc || sampleChars >= MaxSampleCharsPerDoc {
				break
			}
			txt := strings.TrimSpace(blk.Text)
			runes := []rune(txt)
			if len(runes) < 30 {
				continue
			}
			rem := MaxSampleCharsPerDoc - sampleChars
			if len(runes) > rem {
				txt = string(runes[:rem]) + "…"
			}
			snap.SampleParagraphs = append(snap.SampleParagraphs, txt)
			sampleChars += len([]rune(txt))
		}
	}

	// Read-only load of local Decision Record (if any AI suggestions were previously tracked)
	if dr := LoadDecisionRecordSummary(cleanID); dr != nil && (dr.Cumulative.Issued > 0 || len(dr.RecentDecisions) > 0) {
		snap.DecisionRecord = dr
	}

	// Fetch Drive API v3 comments & revisions in parallel
	var (
		driveComments []DriveComment
		cStatus       string
		cErr          error
		revDiffs      []RevisionDiffHunk
		totalRevs     int
		sampledRevs   int
		rStatus       string
		rWarnings     []string
		wg            sync.WaitGroup
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		driveComments, cStatus, cErr = c.FetchDriveComments(ctx, cleanID, opts.MaxCommentPages)
	}()

	if opts.MaxRevisions > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			revDiffs, totalRevs, sampledRevs, rStatus, rWarnings = c.FetchDriveRevisionsAndDiffs(ctx, cleanID, opts.MaxRevisions)
		}()
	} else {
		rStatus = "skipped"
	}

	wg.Wait()

	snap.CommentsStatus = cStatus
	if cErr != nil {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("Drive comments.list warning for %s: %v (fell back to Docs API comments)", cleanID, cErr))
	}
	if cStatus == "truncated" {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("Drive comments truncated at max page limit for %s", cleanID))
	}

	snap.RevisionsStatus = rStatus
	snap.TotalRevisionsListed = totalRevs
	snap.SampledRevisions = sampledRevs
	snap.RevisionDiffs = revDiffs
	snap.Warnings = append(snap.Warnings, rWarnings...)

	// Deduplicate & merge Drive API comments with Docs API active/resolved threads
	snap.Comments = mergeDriveAndDocsComments(driveComments, docsActiveComments, docsResolved, opts.ExcludeAIComments)
	snap.ResolvedReviews = docsResolved
	snap.Reviewers = collectDistinctReviewers(snap)

	return snap, nil
}

// FetchMultipleDocumentHistories fetches DocumentHistorySnapshots across multiple Google Docs
// with bounded concurrency (default 3) and optional FailFast vs warn-and-continue tolerance.
func (c *Client) FetchMultipleDocumentHistories(
	ctx context.Context,
	docIDs []string,
	opts HistoryFetchOptions,
) ([]*DocumentHistorySnapshot, []MultiDocHistoryError, error) {
	if len(docIDs) == 0 {
		return nil, nil, errors.New("at least one Google Document ID or URL is required")
	}

	maxConc := opts.MaxConcurrency
	if maxConc <= 0 {
		maxConc = 3
	}
	if maxConc > len(docIDs) {
		maxConc = len(docIDs)
	}

	type fetchRes struct {
		idx  int
		id   string
		snap *DocumentHistorySnapshot
		err  error
	}

	results := make([]fetchRes, len(docIDs))
	sem := make(chan struct{}, maxConc)
	var wg sync.WaitGroup

	ctxCancel, cancel := context.WithCancel(ctx)
	defer cancel()

	for i, rawID := range docIDs {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctxCancel.Done():
				results[idx] = fetchRes{idx: idx, id: id, err: ctxCancel.Err()}
				return
			}

			snap, err := c.FetchDocumentHistory(ctxCancel, id, opts)
			results[idx] = fetchRes{idx: idx, id: id, snap: snap, err: err}
			if err != nil && opts.FailFast {
				cancel()
			}
		}(i, rawID)
	}
	wg.Wait()

	var (
		snaps  []*DocumentHistorySnapshot
		docErr []MultiDocHistoryError
	)
	for _, r := range results {
		if r.err != nil {
			if opts.FailFast {
				return nil, nil, fmt.Errorf("failed to fetch history for document %q: %w", r.id, r.err)
			}
			docErr = append(docErr, MultiDocHistoryError{
				DocumentID: firstNonEmpty(ExtractDocumentID(r.id), r.id),
				Error:      r.err.Error(),
			})
			continue
		}
		if r.snap != nil {
			snaps = append(snaps, r.snap)
		}
	}

	if len(snaps) == 0 {
		if len(docErr) > 0 {
			return nil, docErr, fmt.Errorf("failed to fetch history from all %d document(s); first error (%s): %s", len(docIDs), docErr[0].DocumentID, docErr[0].Error)
		}
		return nil, docErr, errors.New("no accessible Google Documents were fetched")
	}

	return snaps, docErr, nil
}

func isDriveCommentAIGenerated(dc DriveComment) bool {
	check := func(s string) bool {
		return strings.Contains(s, "DocuMentor AI") || strings.Contains(s, "AI推敲コーチ")
	}
	if check(dc.Content) {
		return true
	}
	for _, r := range dc.Replies {
		if check(r.Content) {
			return true
		}
	}
	return false
}

func mergeDriveAndDocsComments(
	driveComments []DriveComment,
	docsActive []ActiveComment,
	docsResolved []ResolvedReview,
	excludeAI bool,
) []DriveComment {
	byID := make(map[string]int, len(driveComments))
	byFingerprint := make(map[string]int, len(driveComments))
	var merged []DriveComment

	fingerprint := func(author, content, quoted string) string {
		return strings.ToLower(strings.TrimSpace(author)) + "|" +
			strings.ToLower(strings.TrimSpace(content)) + "|" +
			strings.ToLower(strings.TrimSpace(quoted))
	}

	for _, dc := range driveComments {
		if excludeAI && dc.IsAIGenerated {
			continue
		}
		idx := len(merged)
		merged = append(merged, dc)
		if dc.ID != "" {
			byID[dc.ID] = idx
		}
		byFingerprint[fingerprint(dc.Author.DisplayName, dc.Content, dc.QuotedText)] = idx
	}

	for _, ac := range docsActive {
		dc := DriveComment{
			ID:           ac.CommentID,
			Author:       DriveCommentAuthor{DisplayName: ac.Author},
			Content:      strings.TrimSpace(ac.Content),
			QuotedText:   strings.TrimSpace(ac.QuotedText),
			Resolved:     false,
			SuggestionID: ac.SuggestionID,
			ThreadType:   "COMMENT",
			Resolution:   "OPEN",
		}
		if ac.SuggestionID != "" {
			dc.ThreadType = "SUGGESTION"
		}
		for _, r := range ac.Replies {
			dc.Replies = append(dc.Replies, DriveCommentReply{
				Author:  DriveCommentAuthor{DisplayName: r.Author},
				Content: r.Content,
				Action:  r.Action,
			})
		}
		dc.IsAIGenerated = isDriveCommentAIGenerated(dc)
		if excludeAI && dc.IsAIGenerated {
			continue
		}

		if idx, ok := byID[ac.CommentID]; ok && ac.CommentID != "" {
			if merged[idx].SuggestionID == "" && ac.SuggestionID != "" {
				merged[idx].SuggestionID = ac.SuggestionID
				merged[idx].ThreadType = "SUGGESTION"
			}
			if merged[idx].QuotedText == "" && dc.QuotedText != "" {
				merged[idx].QuotedText = dc.QuotedText
			}
			continue
		}
		fp := fingerprint(dc.Author.DisplayName, dc.Content, dc.QuotedText)
		if idx, ok := byFingerprint[fp]; ok {
			if merged[idx].SuggestionID == "" && ac.SuggestionID != "" {
				merged[idx].SuggestionID = ac.SuggestionID
				merged[idx].ThreadType = "SUGGESTION"
			}
			continue
		}
		idx := len(merged)
		merged = append(merged, dc)
		if dc.ID != "" {
			byID[dc.ID] = idx
		}
		byFingerprint[fp] = idx
	}

	for _, rr := range docsResolved {
		dc := DriveComment{
			ID:           firstNonEmpty(rr.CommentID, rr.SuggestionID),
			Author:       DriveCommentAuthor{DisplayName: rr.Author},
			Content:      strings.TrimSpace(firstNonEmpty(rr.Content, rr.Text)),
			QuotedText:   strings.TrimSpace(rr.QuotedText),
			Resolved:     true,
			SuggestionID: rr.SuggestionID,
			ThreadType:   firstNonEmpty(rr.ThreadType, "COMMENT"),
			Resolution:   firstNonEmpty(rr.ResolutionState, "RESOLVED"),
		}
		for _, r := range rr.Replies {
			dc.Replies = append(dc.Replies, DriveCommentReply{
				Author:  DriveCommentAuthor{DisplayName: r.Author},
				Content: r.Content,
				Action:  r.Action,
			})
		}
		dc.IsAIGenerated = isDriveCommentAIGenerated(dc)
		if excludeAI && dc.IsAIGenerated {
			continue
		}

		if idx, ok := byID[dc.ID]; ok && dc.ID != "" {
			merged[idx].Resolved = true
			if rr.ResolutionState != "" {
				merged[idx].Resolution = rr.ResolutionState
			}
			if merged[idx].SuggestionID == "" && rr.SuggestionID != "" {
				merged[idx].SuggestionID = rr.SuggestionID
				merged[idx].ThreadType = "SUGGESTION"
			}
			if merged[idx].QuotedText == "" && dc.QuotedText != "" {
				merged[idx].QuotedText = dc.QuotedText
			}
			continue
		}
		fp := fingerprint(dc.Author.DisplayName, dc.Content, dc.QuotedText)
		if idx, ok := byFingerprint[fp]; ok {
			merged[idx].Resolved = true
			if rr.ResolutionState != "" {
				merged[idx].Resolution = rr.ResolutionState
			}
			continue
		}
		idx := len(merged)
		merged = append(merged, dc)
		if dc.ID != "" {
			byID[dc.ID] = idx
		}
		byFingerprint[fp] = idx
	}

	return merged
}

func collectDistinctReviewers(snap *DocumentHistorySnapshot) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(name string) {
		n := strings.TrimSpace(name)
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, n)
	}
	for _, c := range snap.Comments {
		add(c.Author.DisplayName)
		for _, r := range c.Replies {
			add(r.Author.DisplayName)
		}
	}
	for _, h := range snap.RevisionDiffs {
		add(h.ModifiedBy)
	}
	sort.Strings(out)
	return out
}

// sampleRevisions picks up to maxRevisions evenly distributed snapshots including earliest and latest.
func sampleRevisions(all []DriveRevision, maxRevisions int) []DriveRevision {
	if len(all) <= maxRevisions || maxRevisions <= 0 {
		return all
	}
	if maxRevisions == 1 {
		return []DriveRevision{all[len(all)-1]}
	}
	if maxRevisions == 2 {
		return []DriveRevision{all[0], all[len(all)-1]}
	}
	out := make([]DriveRevision, 0, maxRevisions)
	seen := make(map[int]bool, maxRevisions)
	n := len(all)
	for i := 0; i < maxRevisions; i++ {
		idx := (i * (n - 1)) / (maxRevisions - 1)
		if !seen[idx] {
			seen[idx] = true
			out = append(out, all[idx])
		}
	}
	return out
}

// computeParagraphDiffHunks computes compact paragraph-level before/after diff hunks between two revision texts.
func computeParagraphDiffHunks(fromRev, toRev DriveRevision, prevText, currText string, maxHunks int) []RevisionDiffHunk {
	if maxHunks <= 0 || strings.TrimSpace(prevText) == strings.TrimSpace(currText) {
		return nil
	}
	prevLines := splitNonEmptyLines(prevText)
	currLines := splitNonEmptyLines(currText)

	prevSet := make(map[string]int, len(prevLines))
	for _, l := range prevLines {
		prevSet[l]++
	}
	currSet := make(map[string]int, len(currLines))
	for _, l := range currLines {
		currSet[l]++
	}

	var removed []string
	for _, l := range prevLines {
		if currSet[l] > 0 {
			currSet[l]--
		} else {
			removed = append(removed, l)
		}
	}
	var added []string
	for _, l := range currLines {
		if prevSet[l] > 0 {
			prevSet[l]--
		} else {
			added = append(added, l)
		}
	}
	if len(removed) == 0 && len(added) == 0 {
		return nil
	}

	// Pair removed lines with most similar added lines via bigram similarity so actual rewrites stay paired
	usedAdded := make([]bool, len(added))
	var hunks []RevisionDiffHunk
	modBy := strings.TrimSpace(toRev.LastModifyingUser.DisplayName)

	for _, rem := range removed {
		if len(hunks) >= maxHunks {
			break
		}
		bestIdx := -1
		bestSim := 0.25
		for j, add := range added {
			if usedAdded[j] {
				continue
			}
			sim := ComputeBigramSimilarity(rem, add)
			if sim > bestSim {
				bestSim = sim
				bestIdx = j
			}
		}
		after := ""
		if bestIdx >= 0 {
			usedAdded[bestIdx] = true
			after = truncateRunes(added[bestIdx], MaxDiffHunkRunes)
		}
		hunks = append(hunks, RevisionDiffHunk{
			FromRevisionID: fromRev.ID,
			ToRevisionID:   toRev.ID,
			ModifiedTime:   toRev.ModifiedTime,
			ModifiedBy:     modBy,
			Before:         truncateRunes(rem, MaxDiffHunkRunes),
			After:          after,
		})
	}

	for j, add := range added {
		if len(hunks) >= maxHunks {
			break
		}
		if usedAdded[j] {
			continue
		}
		hunks = append(hunks, RevisionDiffHunk{
			FromRevisionID: fromRev.ID,
			ToRevisionID:   toRev.ID,
			ModifiedTime:   toRev.ModifiedTime,
			ModifiedBy:     modBy,
			Before:         "",
			After:          truncateRunes(add, MaxDiffHunkRunes),
		})
	}

	return hunks
}

func splitNonEmptyLines(text string) []string {
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	raw := strings.Split(norm, "\n")
	var out []string
	for _, l := range raw {
		t := strings.TrimSpace(l)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(strings.TrimSpace(s))
	if maxLen <= 0 || len(r) <= maxLen {
		return string(r)
	}
	return string(r[:maxLen]) + "…"
}
