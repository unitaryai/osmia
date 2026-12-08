package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/plugin/scm"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func TestWithBaseURL_AppendsAPISuffix(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantURL string
	}{
		{"instance URL", "https://gitlab.com", "https://gitlab.com/api/v4"},
		{"instance URL with trailing slash", "https://gitlab.com/", "https://gitlab.com/api/v4"},
		{"full API URL", "https://gitlab.com/api/v4", "https://gitlab.com/api/v4"},
		{"full API URL with trailing slash", "https://gitlab.com/api/v4/", "https://gitlab.com/api/v4"},
		{"self-managed", "https://git.example.com", "https://git.example.com/api/v4"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(tt.input))
			assert.Equal(t, tt.wantURL, b.baseURL)
		})
	}
}

func TestGitLabSCMBackend_Name(t *testing.T) {
	b := NewGitLabSCMBackend("tok", testLogger())
	assert.Equal(t, "gitlab", b.Name())
}

func TestGitLabSCMBackend_InterfaceVersion(t *testing.T) {
	b := NewGitLabSCMBackend("tok", testLogger())
	assert.Equal(t, scm.InterfaceVersion, b.InterfaceVersion())
}

func TestParseProjectPath(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		wantPath string
		wantErr  bool
	}{
		{
			name:     "https URL with group and project",
			url:      "https://gitlab.com/acme/widgets",
			wantPath: "acme/widgets",
		},
		{
			name:     "https URL with .git suffix",
			url:      "https://gitlab.com/acme/widgets.git",
			wantPath: "acme/widgets",
		},
		{
			name:     "https URL with subgroup",
			url:      "https://gitlab.com/acme/platform/widgets",
			wantPath: "acme/platform/widgets",
		},
		{
			name:     "ssh URL",
			url:      "git@gitlab.com:acme/widgets.git",
			wantPath: "acme/widgets",
		},
		{
			name:     "ssh URL without .git",
			url:      "git@gitlab.com:acme/widgets",
			wantPath: "acme/widgets",
		},
		{
			name:     "self-managed instance",
			url:      "https://gitlab.example.com/team/project",
			wantPath: "team/project",
		},
		{
			name:    "empty string",
			url:     "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, err := parseProjectPath(tt.url)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPath, path)
		})
	}
}

func TestParseMRURL(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		wantPath string
		wantIID  int
		wantErr  bool
	}{
		{
			name:     "standard MR URL",
			url:      "https://gitlab.com/acme/widgets/-/merge_requests/42",
			wantPath: "acme/widgets",
			wantIID:  42,
		},
		{
			name:     "subgroup MR URL",
			url:      "https://gitlab.com/acme/platform/widgets/-/merge_requests/7",
			wantPath: "acme/platform/widgets",
			wantIID:  7,
		},
		{
			name:     "self-managed MR URL",
			url:      "https://gitlab.example.com/team/repo/-/merge_requests/1",
			wantPath: "team/repo",
			wantIID:  1,
		},
		{
			name:    "invalid URL - not a merge request",
			url:     "https://gitlab.com/acme/widgets/-/issues/42",
			wantErr: true,
		},
		{
			name:    "empty string",
			url:     "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, iid, err := parseMRURL(tt.url)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPath, path)
			assert.Equal(t, tt.wantIID, iid)
		})
	}
}

func TestGitLabSCMBackend_CreateBranch(t *testing.T) {
	var receivedPayload map[string]string
	var receivedPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.EscapedPath()
		require.Equal(t, http.MethodPost, r.Method)
		_ = json.NewDecoder(r.Body).Decode(&receivedPayload)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(glBranch{
			Name:   "feature/fix-bug",
			Commit: glCommit{ID: "abc123"},
		})
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	err := b.CreateBranch(context.Background(), "https://gitlab.com/acme/widgets", "feature/fix-bug", "main")
	require.NoError(t, err)

	assert.Equal(t, "/api/v4/projects/acme%2Fwidgets/repository/branches", receivedPath)
	assert.Equal(t, "feature/fix-bug", receivedPayload["branch"])
	assert.Equal(t, "main", receivedPayload["ref"])
}

func TestGitLabSCMBackend_CreateBranch_DefaultBase(t *testing.T) {
	var receivedPayload map[string]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&receivedPayload)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(glBranch{Name: "my-branch"})
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	err := b.CreateBranch(context.Background(), "https://gitlab.com/acme/widgets", "my-branch", "")
	require.NoError(t, err)
	assert.Equal(t, "main", receivedPayload["ref"])
}

func TestGitLabSCMBackend_CreatePullRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v4/projects/acme%2Fwidgets/merge_requests", r.URL.EscapedPath())

		var payload map[string]string
		_ = json.NewDecoder(r.Body).Decode(&payload)
		assert.Equal(t, "Fix login bug", payload["title"])
		assert.Equal(t, "feature/fix", payload["source_branch"])
		assert.Equal(t, "main", payload["target_branch"])

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(glMR{
			IID:          10,
			Title:        "Fix login bug",
			Description:  "Fixes the crash",
			WebURL:       "https://gitlab.com/acme/widgets/-/merge_requests/10",
			State:        "opened",
			SourceBranch: "feature/fix",
			TargetBranch: "main",
		})
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	pr, err := b.CreatePullRequest(context.Background(), scm.CreatePullRequestInput{
		RepoURL:     "https://gitlab.com/acme/widgets",
		Title:       "Fix login bug",
		Description: "Fixes the crash",
		BranchName:  "feature/fix",
		BaseBranch:  "main",
	})
	require.NoError(t, err)

	assert.Equal(t, 10, pr.Number)
	assert.Equal(t, "10", pr.ID)
	assert.Equal(t, "Fix login bug", pr.Title)
	assert.Equal(t, "open", pr.State)
	assert.Equal(t, "feature/fix", pr.BranchName)
	assert.Equal(t, "main", pr.BaseBranch)
	assert.Equal(t, "https://gitlab.com/acme/widgets/-/merge_requests/10", pr.URL)
}

func TestGitLabSCMBackend_GetPullRequestStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/projects/106" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"web_url":"https://gitlab.com/fork/widgets"}`))
			return
		}
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v4/projects/acme%2Fwidgets/merge_requests/42", r.URL.EscapedPath())

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"iid":42,"web_url":"https://gitlab.com/acme/widgets/-/merge_requests/42",
			"state":"merged","merge_commit_sha":"abc123","source_branch":"feature/x","sha":"source-sha","target_branch":"main",
			"target_project_id":105,"source_project_id":106,"author":{"username":"publisher-bot"},
			"created_at":"2026-01-02T03:04:05Z","merged_at":"2026-01-02T04:04:05Z"}`))
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	pr, err := b.GetPullRequestStatus(context.Background(), "https://gitlab.com/acme/widgets/-/merge_requests/42")
	require.NoError(t, err)

	assert.Equal(t, 42, pr.Number)
	assert.Equal(t, "merged", pr.State)
	assert.Equal(t, "source-sha", pr.HeadSHA)
	assert.Equal(t, "abc123", pr.MergeSHA)
	assert.EqualValues(t, 105, pr.ProjectID)
	assert.EqualValues(t, 106, pr.SourceProjectID)
	assert.Equal(t, "publisher-bot", pr.Author)
	assert.Equal(t, "2026-01-02T03:04:05Z", pr.CreatedAt.Format(time.RFC3339))
	assert.Equal(t, "2026-01-02T04:04:05Z", pr.MergedAt.Format(time.RFC3339))
}

func TestGitLabSCMBackend_GetPullRequestStatusFastForward(t *testing.T) {
	const sha = "3da976964f82cbd6d5265620659ac89a8dce38d4"
	for _, tt := range []struct{ state, wantSHA string }{
		{"merged", sha},
		{"opened", ""},
	} {
		t.Run(tt.state, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(glMR{IID: 42, State: tt.state, SHA: sha})
			}))
			defer srv.Close()

			b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
			pr, err := b.GetPullRequestStatus(context.Background(), "https://gitlab.com/acme/widgets/-/merge_requests/42")
			require.NoError(t, err)
			assert.Equal(t, tt.wantSHA, pr.MergeSHA)
		})
	}
}

func TestGitLabSCMBackend_GetPullRequestSourceRepository(t *testing.T) {
	for _, tt := range []struct {
		name, sourceID, wantRepo string
	}{
		{"same project", "123", "https://gitlab.com/acme/widgets"},
		{"fork", "456", "https://gitlab.com/fork/widgets"},
		{"unavailable", "null", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.EscapedPath() {
				case "/api/v4/projects/acme%2Fwidgets/merge_requests/42":
					_, _ = fmt.Fprintf(w, `{"iid":42,"state":"opened","source_branch":"feature/x","web_url":"https://gitlab.com/acme/widgets/-/merge_requests/42","source_project_id":%s,"target_project_id":123}`, tt.sourceID)
				case "/api/v4/projects/456":
					_, _ = w.Write([]byte(`{"web_url":"https://gitlab.com/fork/widgets"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
			pr, err := b.GetPullRequestStatus(context.Background(), "https://gitlab.com/acme/widgets/-/merge_requests/42")
			require.NoError(t, err)
			assert.Equal(t, "feature/x", pr.BranchName)
			assert.Equal(t, tt.wantRepo, pr.SourceRepoURL)
		})
	}
}

func TestGitLabSCMBackend_GetPullRequestStatus_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	_, err := b.GetPullRequestStatus(context.Background(), "https://gitlab.com/acme/widgets/-/merge_requests/999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 404")
}

func TestGitLabSCMBackend_GetPullRequestStatus_HTMLResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body>Sign in</body></html>"))
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("bad-token", testLogger(), WithBaseURL(srv.URL))
	_, err := b.GetPullRequestStatus(context.Background(), "https://gitlab.com/acme/widgets/-/merge_requests/42")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected content-type")
	assert.Contains(t, err.Error(), "token may lack access")
}

func TestGitLabSCMBackend_AuthHeader(t *testing.T) {
	var authHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("PRIVATE-TOKEN")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(glMR{IID: 1, State: "opened"})
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("my-secret-token", testLogger(), WithBaseURL(srv.URL))
	_, _ = b.GetPullRequestStatus(context.Background(), "https://gitlab.com/o/r/-/merge_requests/1")
	assert.Equal(t, "my-secret-token", authHeader)
}

func TestGitLabSCMBackend_GetDiff(t *testing.T) {
	tests := []struct {
		name             string
		baseBranch       string
		wantProjectFetch bool // whether the test server should expect a project API call
		wantFrom         string
	}{
		{
			name:             "explicit base branch",
			baseBranch:       "develop",
			wantProjectFetch: false,
			wantFrom:         "develop",
		},
		{
			name:             "empty base fetches default branch",
			baseBranch:       "",
			wantProjectFetch: true,
			wantFrom:         "trunk", // returned by the mock project endpoint
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var projectFetched bool
			var capturedFrom string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.EscapedPath() == "/api/v4/projects/acme%2Fwidgets" && r.Method == http.MethodGet:
					projectFetched = true
					_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "trunk"})
				case r.URL.EscapedPath() == "/api/v4/projects/acme%2Fwidgets/repository/compare":
					capturedFrom = r.URL.Query().Get("from")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"diffs": []map[string]string{
							{"old_path": "a.go", "new_path": "a.go", "diff": "@@ -1 +1 @@\n-old\n+new"},
						},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
			diff, err := b.GetDiff(context.Background(), "https://gitlab.com/acme/widgets", tt.baseBranch, "feature/x")
			require.NoError(t, err)

			assert.Equal(t, tt.wantProjectFetch, projectFetched)
			assert.Equal(t, tt.wantFrom, capturedFrom)
			assert.Contains(t, diff, "--- a/a.go")
			assert.Contains(t, diff, "+++ b/a.go")
		})
	}
}

func TestGitLabSCMBackend_GetDiff_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	_, err := b.GetDiff(context.Background(), "https://gitlab.com/acme/widgets", "main", "nonexistent")
	require.Error(t, err)
}

func TestGitLabSCMBackend_SubgroupProject(t *testing.T) {
	var receivedPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(glBranch{Name: "test-branch"})
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	err := b.CreateBranch(context.Background(), "https://gitlab.com/acme/platform/widgets", "test-branch", "main")
	require.NoError(t, err)

	assert.Equal(t, "/api/v4/projects/acme%2Fplatform%2Fwidgets/repository/branches", receivedPath)
}

func TestGitLabSCMBackend_AuthenticatedUser(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		wantUser string
		wantErr  string
	}{
		{
			name:     "returns the token's username",
			status:   http.StatusOK,
			body:     `{"id": 42, "username": "legacy_bot", "name": "Legacy Bot"}`,
			wantUser: "legacy_bot",
		},
		{
			name:    "non-200 is an error",
			status:  http.StatusUnauthorized,
			body:    `{"message": "401 Unauthorized"}`,
			wantErr: "unexpected status 401",
		},
		{
			name:    "missing username is an error rather than an empty identity",
			status:  http.StatusOK,
			body:    `{"id": 42}`,
			wantErr: "no username",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				assert.Equal(t, http.MethodGet, r.Method)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
			user, err := b.AuthenticatedUser(context.Background())

			assert.Equal(t, "/api/v4/user", gotPath)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantUser, user)
		})
	}
}

// TestGitLabSCMBackend_ListReviewComments_ReadsEveryPage reproduces a busy
// merge request: twenty bot and system notes fill the first page, and the
// reviewer's comment is on the second. Reading only the first page missed it.
func TestGitLabSCMBackend_ListReviewComments_ReadsEveryPage(t *testing.T) {
	note := func(id int, user string, system bool) map[string]any {
		return map[string]any{
			"id": id, "system": system, "body": "note",
			"author":     map[string]any{"username": user},
			"created_at": "2026-10-28T13:00:00Z",
		}
	}
	var page1 []map[string]any
	for i := 1; i <= 20; i++ {
		page1 = append(page1, note(i, "bot", i%2 == 0))
	}
	review := note(21, "reviewer", false)
	review["body"] = "Please fix the size check."

	var pagesServed []string
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		pagesServed = append(pagesServed, r.URL.Query().Get("page"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_ = json.NewEncoder(w).Encode([]map[string]any{review})
			return
		}
		next := srvURL + r.URL.Path + "?sort=asc&order_by=created_at&per_page=100&page=2"
		w.Header().Set("Link", "<"+next+`>; rel="next"`)
		_ = json.NewEncoder(w).Encode(page1)
	}))
	defer srv.Close()
	srvURL = srv.URL

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	comments, err := b.ListReviewComments(context.Background(), "https://gitlab.com/o/r/-/merge_requests/258")
	require.NoError(t, err)

	assert.Equal(t, []string{"", "2"}, pagesServed)
	require.Len(t, comments, 11, "10 non-system notes on page 1 plus the review on page 2")
	last := comments[len(comments)-1]
	assert.Equal(t, "21", last.ID)
	assert.Equal(t, "reviewer", last.Author)
}

// TestGitLabSCMBackend_ListReviewComments_RefusesCrossHostNextPage checks the
// API token is not sent to a host named in a Link header.
func TestGitLabSCMBackend_ListReviewComments_RefusesCrossHostNextPage(t *testing.T) {
	var foreignHit bool
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		foreignHit = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	defer foreign.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", "<"+foreign.URL+`/notes?page=2>; rel="next"`)
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	_, err := b.ListReviewComments(context.Background(), "https://gitlab.com/o/r/-/merge_requests/1")
	require.NoError(t, err)
	assert.False(t, foreignHit, "next page on another host must not be fetched")
}

// TestGitLabSCMBackend_ReplyToComment_SearchesPagesReadBeforeAnError checks
// that when the discussion lookup fails on a later page, a comment found on
// an earlier page is still replied to in its own thread.
func TestGitLabSCMBackend_ReplyToComment_SearchesPagesReadBeforeAnError(t *testing.T) {
	var postedPath string
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postedPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("{}"))
			return
		}
		if r.URL.Query().Get("page") == "2" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", "<"+srvURL+r.URL.Path+`?per_page=100&page=2>; rel="next"`)
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "disc-1", "notes": []map[string]any{{"id": 42, "body": "please fix"}}},
		})
	}))
	defer srv.Close()
	srvURL = srv.URL

	b := NewGitLabSCMBackend("tok", testLogger(), WithBaseURL(srv.URL))
	err := b.ReplyToComment(context.Background(), "https://gitlab.com/o/r/-/merge_requests/7", "42", "", "on it")
	require.NoError(t, err)
	assert.Contains(t, postedPath, "/discussions/disc-1/notes")
}

// TestAPIRedirectDropsToken checks the backend's client end to end: an API
// call answered with a redirect to another host must not take the token
// there. GitLab sends it in PRIVATE-TOKEN, a custom header Go's client would
// otherwise copy to any host.
func TestAPIRedirectDropsToken(t *testing.T) {
	var leaked string
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("PRIVATE-TOKEN")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"username":"bot"}`))
	}))
	defer elsewhere.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/user", http.StatusFound)
	}))
	defer api.Close()

	b := NewGitLabSCMBackend("secret-token", testLogger(), WithBaseURL(api.URL))
	_, _ = b.AuthenticatedUser(context.Background())
	assert.Empty(t, leaked, "the token must not reach the redirect target")
}
