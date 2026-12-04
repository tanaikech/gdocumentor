package gdocs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tanaikech/gdocumentor/internal/auth"
)

func TestFetchDriveCommentsPaginationAndFields(t *testing.T) {
	var pageCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/drive/v3/files/doc123/comments") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("fields") == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"fields parameter is required"}}`))
			return
		}
		call := atomic.AddInt32(&pageCalls, 1)
		w.Header().Set("Content-Type", "application/json")
		if call == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"nextPageToken": "tok2",
				"comments": []map[string]any{
					{
						"id":       "c1",
						"author":   map[string]any{"displayName": "Alice", "me": false},
						"content":  "Avoid vague filler words here.",
						"resolved": true,
						"quotedFileContent": map[string]any{
							"value":    "basically very unique",
							"mimeType": "text/html",
						},
						"replies": []map[string]any{
							{"id": "r1", "author": map[string]any{"displayName": "Bob", "me": true}, "content": "Fixed!", "action": "resolve"},
						},
					},
					{
						"id":      "c_del",
						"deleted": true,
						"content": "deleted comment",
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"comments": []map[string]any{
				{
					"id":       "c2",
					"author":   map[string]any{"displayName": "DocuMentor"},
					"content":  "[DocuMentor AI | Style] Consider tightening.",
					"resolved": false,
				},
			},
		})
	}))
	defer srv.Close()

	mgr := auth.NewManager(auth.Options{AccessToken: "test-token"})
	mgr.SetRetryBackoffBase(1 * time.Millisecond)
	client := NewClient(mgr)
	client.SetBaseURLs(srv.URL+"/v1", srv.URL+"/drive/v3")

	comments, status, err := client.FetchDriveComments(context.Background(), "doc123", 5)
	if err != nil {
		t.Fatalf("FetchDriveComments failed: %v", err)
	}
	if status != "ok" {
		t.Fatalf("expected status ok, got %q", status)
	}
	if len(comments) != 2 {
		t.Fatalf("expected 2 non-deleted comments across 2 pages, got %d", len(comments))
	}
	if !comments[0].Resolved || comments[0].QuotedText != "basically very unique" || len(comments[0].Replies) != 1 {
		t.Errorf("unexpected first comment: %+v", comments[0])
	}
	if !comments[1].IsAIGenerated {
		t.Errorf("expected second comment to be flagged IsAIGenerated=true")
	}
}

func TestFetchDriveRevisionsAndDiffsAndGracefulDegradation(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/drive/v3/files/doc_ok/revisions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"revisions": []map[string]any{
					{
						"id":                "1",
						"modifiedTime":      "2026-11-01T10:00:00Z",
						"lastModifyingUser": map[string]any{"displayName": "Author"},
						"exportLinks":       map[string]string{"text/plain": srvURL + "/export/1"},
					},
					{
						"id":                "2",
						"modifiedTime":      "2026-11-02T10:00:00Z",
						"lastModifyingUser": map[string]any{"displayName": "Reviewer"},
						"exportLinks":       map[string]string{"text/plain": srvURL + "/export/2"},
					},
				},
			})
		case r.URL.Path == "/export/1":
			_, _ = w.Write([]byte("Introduction paragraph.\nThis system is basically very fast and reliable.\n"))
		case r.URL.Path == "/export/2":
			_, _ = w.Write([]byte("Introduction paragraph.\nThis system is fast and reliable under load.\n"))
		case r.URL.Path == "/drive/v3/files/doc_403/revisions":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"cannotListRevisions"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	mgr := auth.NewManager(auth.Options{AccessToken: "test-token"})
	mgr.SetRetryBackoffBase(1 * time.Millisecond)
	client := NewClient(mgr)
	client.SetBaseURLs(srv.URL+"/v1", srv.URL+"/drive/v3")

	hunks, total, sampled, status, warnings := client.FetchDriveRevisionsAndDiffs(context.Background(), "doc_ok", 5)
	if status != "ok" || total != 2 || sampled != 2 || len(warnings) != 0 {
		t.Fatalf("unexpected revision diff status=%q total=%d sampled=%d warnings=%v", status, total, sampled, warnings)
	}
	if len(hunks) != 1 {
		t.Fatalf("expected 1 paired diff hunk, got %d: %+v", len(hunks), hunks)
	}
	if !strings.Contains(hunks[0].Before, "basically very fast") || !strings.Contains(hunks[0].After, "fast and reliable under load") {
		t.Errorf("unexpected diff hunk before/after: %+v", hunks[0])
	}

	// Verify graceful 403 degradation
	hunks403, _, _, status403, warn403 := client.FetchDriveRevisionsAndDiffs(context.Background(), "doc_403", 5)
	if status403 != "permission_denied" || len(hunks403) != 0 || len(warn403) == 0 {
		t.Fatalf("expected graceful permission_denied degradation, got status=%q hunks=%d warnings=%v", status403, len(hunks403), warn403)
	}
}

func TestDoGoogleGetWithRetryAndMultiDocPartialFailure(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/documents/doc_retry":
			n := atomic.AddInt32(&attempts, 1)
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"rateLimitExceeded"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"documentId": "doc_retry",
				"title":      "Retried Doc",
				"tabs": []map[string]any{
					{
						"tabProperties": map[string]any{"tabId": "t.0", "title": "Main"},
						"documentTab": map[string]any{
							"body": map[string]any{
								"content": []map[string]any{
									{
										"paragraph": map[string]any{
											"elements": []map[string]any{
												{"startIndex": 1, "endIndex": 55, "textRun": map[string]any{"content": "This is a clean sample paragraph written by the author.\n"}},
											},
										},
									},
								},
							},
						},
					},
				},
			})
		case r.URL.Path == "/v1/documents/doc_missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
		case strings.HasSuffix(r.URL.Path, "/comments"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"comments":[]}`))
		case strings.HasSuffix(r.URL.Path, "/revisions"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"revisions":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := auth.NewManager(auth.Options{AccessToken: "test-token"})
	mgr.SetRetryBackoffBase(1 * time.Millisecond)
	client := NewClient(mgr)
	client.SetBaseURLs(srv.URL+"/v1", srv.URL+"/drive/v3")

	// Partial failure (warn + continue)
	snaps, docErrs, err := client.FetchMultipleDocumentHistories(context.Background(), []string{"doc_retry", "doc_missing"}, HistoryFetchOptions{
		MaxRevisions: 0,
		FailFast:     false,
	})
	if err != nil {
		t.Fatalf("expected partial success without fatal error, got: %v", err)
	}
	if len(snaps) != 1 || snaps[0].DocumentID != "doc_retry" {
		t.Fatalf("expected 1 successful snapshot (doc_retry), got %+v", snaps)
	}
	if len(docErrs) != 1 || docErrs[0].DocumentID != "doc_missing" {
		t.Fatalf("expected 1 doc error (doc_missing), got %+v", docErrs)
	}
	if atomic.LoadInt32(&attempts) < 2 {
		t.Errorf("expected HTTP 429 retry to fire at least once, got %d attempts", attempts)
	}

	// FailFast should abort and return error
	_, _, ffErr := client.FetchMultipleDocumentHistories(context.Background(), []string{"doc_retry", "doc_missing"}, HistoryFetchOptions{
		MaxRevisions: 0,
		FailFast:     true,
	})
	if ffErr == nil {
		t.Fatalf("expected error with FailFast=true when a document fails")
	}
}
