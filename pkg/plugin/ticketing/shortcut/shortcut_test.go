package shortcut

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

// Compile-time interface check.
var _ ticketing.Backend = (*ShortcutBackend)(nil)

func TestShortcutBackend_Name(t *testing.T) {
	b := NewShortcutBackend("tok", 500, testLogger())
	assert.Equal(t, "shortcut", b.Name())
}

func TestShortcutBackend_InterfaceVersion(t *testing.T) {
	b := NewShortcutBackend("tok", 500, testLogger())
	assert.Equal(t, ticketing.InterfaceVersion, b.InterfaceVersion())
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestShortcutBackend_ReadyTicketDeadline(t *testing.T) {
	var deadline time.Time
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		deadline, _ = r.Context().Deadline()
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"id":42,"workflow_state_id":500}`)),
		}, nil
	})}
	backend := NewShortcutBackend("tok", 500, testLogger(), WithHTTPClient(client))

	started := time.Now()
	ticket, err := backend.ReadyTicket(context.Background(), 42)
	finished := time.Now()

	require.NoError(t, err)
	require.NotNil(t, ticket)
	assert.False(t, deadline.Before(started.Add(10*time.Second)))
	assert.False(t, deadline.After(finished.Add(10*time.Second)))
}

func TestShortcutBackend_ReadyTicketRejectsDifferentStory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":43,"workflow_state_id":500}`)
	}))
	defer server.Close()
	backend := NewShortcutBackend("tok", 500, testLogger(), WithBaseURL(server.URL))

	ticket, err := backend.ReadyTicket(t.Context(), 42)

	require.Error(t, err)
	assert.Nil(t, ticket)
}

func TestVisitReadyTicketsKeepsFirstPageAfterContinuationTimeout(t *testing.T) {
	var requests int
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		_, bounded := r.Context().Deadline()
		assert.True(t, bounded, "each search page needs a request deadline")
		if r.URL.Query().Get("cursor") == "second" {
			return nil, context.DeadlineExceeded
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"data":[{"id":42,"workflow_state_id":500}],"next":"?cursor=second"}`,
		))}, nil
	})}
	backend := NewShortcutBackend("tok", 500, testLogger(), WithHTTPClient(client))
	var visited []string
	require.NoError(t, backend.VisitReadyTickets(t.Context(), func(ticket ticketing.Ticket) bool {
		visited = append(visited, ticket.ID)
		return true
	}))
	assert.Equal(t, []string{"42"}, visited)
	assert.Equal(t, 2, requests)
}

func TestWorkspaceIDRetriesAfterTimeoutAndCachesSuccess(t *testing.T) {
	var requests int
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		_, bounded := r.Context().Deadline()
		assert.True(t, bounded, "workspace lookup needs a request deadline")
		if requests == 1 {
			return nil, context.DeadlineExceeded
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"workspace2":{"id":"workspace-42"}}`,
		))}, nil
	})}
	backend := NewShortcutBackend("tok", 500, testLogger(), WithHTTPClient(client))
	_, err := backend.WorkspaceID(t.Context())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	for range 2 {
		id, err := backend.WorkspaceID(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "workspace-42", id)
	}
	assert.Equal(t, 2, requests)
}

// --- Init: workflow state resolution ---

// workflowsHandler returns an httptest handler that serves a fixed set of
// workflows and optionally also serves /members (empty list by default).
func workflowsHandler(t *testing.T, workflows []scWorkflow) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/workflows":
			_ = json.NewEncoder(w).Encode(workflows)
		case "/members":
			_ = json.NewEncoder(w).Encode([]scMember{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

var testWorkflows = []scWorkflow{
	{
		ID:   1,
		Name: "Engineering",
		States: []scWorkflowState{
			{ID: 100, Name: "Backlog", Type: "unstarted"},
			{ID: 200, Name: "Ready for Development", Type: "unstarted"},
			{ID: 300, Name: "In Development", Type: "started"},
			{ID: 400, Name: "Done", Type: "done"},
		},
	},
}

func TestShortcutBackend_Init_ResolvesWorkflowStateName(t *testing.T) {
	srv := httptest.NewServer(workflowsHandler(t, testWorkflows))
	defer srv.Close()

	b := NewShortcutBackend("tok", 0, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithWorkflowStateName("Ready for Development"),
	)

	require.NoError(t, b.Init(context.Background()))
	assert.Equal(t, int64(200), b.workflowStateID)
	assert.Equal(t, int64(200), b.WorkflowStateID())
}

func TestShortcutBackend_Init_WorkflowStateNameCaseInsensitive(t *testing.T) {
	wf := []scWorkflow{{States: []scWorkflowState{{ID: 42, Name: "Ready For Development", Type: "unstarted"}}}}
	srv := httptest.NewServer(workflowsHandler(t, wf))
	defer srv.Close()

	b := NewShortcutBackend("tok", 0, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithWorkflowStateName("ready for development"),
	)

	require.NoError(t, b.Init(context.Background()))
	assert.Equal(t, int64(42), b.workflowStateID)
}

func TestShortcutBackend_Init_WorkflowStateNotFound_ListsAvailable(t *testing.T) {
	wf := []scWorkflow{{
		Name:   "Engineering",
		States: []scWorkflowState{{ID: 1, Name: "Backlog", Type: "unstarted"}, {ID: 2, Name: "Ready", Type: "unstarted"}},
	}}
	srv := httptest.NewServer(workflowsHandler(t, wf))
	defer srv.Close()

	b := NewShortcutBackend("tok", 0, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithWorkflowStateName("Nonexistent State"),
	)

	err := b.Init(context.Background())
	require.Error(t, err)
	// Error should name the missing state AND list available options.
	assert.Contains(t, err.Error(), "Nonexistent State")
	assert.Contains(t, err.Error(), "Backlog")
	assert.Contains(t, err.Error(), "Ready")
}

func TestShortcutBackend_Init_ExplicitIDSkipsNameResolution(t *testing.T) {
	// An explicit workflowStateID prevents name-based resolution, but Init
	// still fetches and caches workflows for per-story runtime lookups.
	workflowsCalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/workflows" {
			workflowsCalled = true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]scWorkflow{})
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 999, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithWorkflowStateName("Ready for Development"), // ignored — explicit ID wins
	)

	require.NoError(t, b.Init(context.Background()))
	assert.True(t, workflowsCalled, "Init always fetches workflows for per-story runtime lookups")
	assert.Equal(t, int64(999), b.workflowStateID)
}

func TestShortcutBackend_Init_ResolvesInProgressStateName(t *testing.T) {
	srv := httptest.NewServer(workflowsHandler(t, testWorkflows))
	defer srv.Close()

	b := NewShortcutBackend("tok", 200, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithInProgressStateName("In Development"),
	)

	require.NoError(t, b.Init(context.Background()))
	// Workflows are cached; in-progress state is resolved per-story at runtime.
	assert.NotEmpty(t, b.workflows)
	assert.Equal(t, "In Development", b.inProgressStateName)
	// InProgressStateID always returns 0 — resolution is per-story at runtime.
	assert.Equal(t, int64(0), b.InProgressStateID())
}

func TestShortcutBackend_Init_BothStateNamesFetchWorkflowsOnce(t *testing.T) {
	// When both workflow_state_name and in_progress_state_name are set,
	// Init should call /workflows only once.
	workflowCallCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/workflows" {
			workflowCallCount++
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(testWorkflows)
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 0, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithWorkflowStateName("Ready for Development"),
		WithInProgressStateName("In Development"),
	)

	require.NoError(t, b.Init(context.Background()))
	assert.Equal(t, 1, workflowCallCount, "should call /workflows exactly once")
	assert.Equal(t, int64(200), b.workflowStateID)
}

// --- Init: member resolution ---

func TestShortcutBackend_Init_ResolvesMemberByMentionName(t *testing.T) {
	members := []scMember{
		{ID: "uuid-human", Profile: scMemberProfile{MentionName: "alice"}},
		{ID: "uuid-bot", Profile: scMemberProfile{MentionName: "osmia"}},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/members":
			_ = json.NewEncoder(w).Encode(members)
		default:
			_ = json.NewEncoder(w).Encode([]scWorkflow{})
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithOwnerMentionName("osmia"),
	)

	require.NoError(t, b.Init(context.Background()))
	assert.Equal(t, "uuid-bot", b.ownerMemberID)
}

func TestShortcutBackend_Init_OwnerAtPrefixStripped(t *testing.T) {
	b := NewShortcutBackend("tok", 500, testLogger(),
		WithOwnerMentionName("@osmia"),
	)
	assert.Equal(t, "osmia", b.ownerMentionName)
}

func TestShortcutBackend_Init_MemberNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/members":
			_ = json.NewEncoder(w).Encode([]scMember{{ID: "other", Profile: scMemberProfile{MentionName: "alice"}}})
		default:
			_ = json.NewEncoder(w).Encode([]scWorkflow{})
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithOwnerMentionName("osmia"),
	)

	err := b.Init(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "osmia")
}

// --- ListWorkflowStates ---

func TestShortcutBackend_ListWorkflowStates(t *testing.T) {
	srv := httptest.NewServer(workflowsHandler(t, testWorkflows))
	defer srv.Close()

	b := NewShortcutBackend("tok", 0, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
	)

	states, err := b.ListWorkflowStates(context.Background())
	require.NoError(t, err)
	require.Len(t, states, 4)

	assert.Equal(t, int64(100), states[0].ID)
	assert.Equal(t, "Backlog", states[0].Name)
	assert.Equal(t, "Engineering", states[0].WorkflowName)

	assert.Equal(t, "Ready for Development", states[1].Name)
	assert.Equal(t, "In Development", states[2].Name)
	assert.Equal(t, "Done", states[3].Name)
}

// --- PollReadyTickets ---

func TestShortcutBackend_PollReadyTickets_NoOwnerFilter(t *testing.T) {
	stories := []scStory{
		{
			ID:              42,
			Name:            "Fix login bug",
			Description:     "The login page crashes",
			AppURL:          "https://app.shortcut.com/org/story/42",
			Labels:          []scLabel{{Name: "bug"}},
			WorkflowStateID: 500,
		},
		{
			ID:              99,
			Name:            "Refactor auth",
			Description:     "Clean up the auth module",
			AppURL:          "https://app.shortcut.com/org/story/99",
			WorkflowStateID: 500,
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/search/stories", r.URL.Path)
		// Query should filter by state ID (numeric, since no state name set).
		q := r.URL.Query().Get("query")
		assert.Contains(t, q, `state:"500"`)
		assert.NotContains(t, q, "owner:")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(searchResponse{Data: stories})
	}))
	defer srv.Close()

	b := NewShortcutBackend("test-token", 500, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
	)

	tickets, err := b.PollReadyTickets(context.Background())
	require.NoError(t, err)
	require.Len(t, tickets, 2)
	assert.Equal(t, "42", tickets[0].ID)
	assert.Equal(t, "Fix login bug", tickets[0].Title)
	assert.Equal(t, "99", tickets[1].ID)
}

func TestShortcutBackend_PollReadyTickets_WithOwnerFilter(t *testing.T) {
	stories := []scStory{
		{ID: 1, WorkflowStateID: 500, OwnerIDs: []string{"osmia-member"}},
		{ID: 2, WorkflowStateID: 500, OwnerIDs: []string{"other-member"}},
		{ID: 3, WorkflowStateID: 100, OwnerIDs: []string{"osmia-member"}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/members":
			_, _ = w.Write([]byte(`[{"id":"osmia-member","profile":{"mention_name":"osmia"}}]`))
		case "/search/stories":
			assert.Contains(t, r.URL.Query().Get("query"), "owner:osmia")
			_ = json.NewEncoder(w).Encode(searchResponse{Data: stories})
		default:
			workflowsHandler(t, testWorkflows)(w, r)
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithOwnerMentionName("osmia"),
	)

	ctx := context.Background()
	require.NoError(t, b.Init(ctx))
	tickets, err := b.PollReadyTickets(ctx)
	require.NoError(t, err)
	require.Len(t, tickets, 1)
	assert.Equal(t, "1", tickets[0].ID)
}

func TestShortcutBackend_PollReadyTickets_NoStateIDReturnsError(t *testing.T) {
	b := NewShortcutBackend("tok", 0, testLogger())
	_, err := b.PollReadyTickets(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "workflow state is not set")
}

func TestShortcutBackend_PollReadyTickets_EmptyResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(searchResponse{Data: []scStory{}})
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(),
		WithBaseURL(srv.URL),
	)
	tickets, err := b.PollReadyTickets(context.Background())
	require.NoError(t, err)
	assert.Empty(t, tickets)
}

func TestShortcutBackend_PollReadyTickets_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(),
		WithBaseURL(srv.URL),
	)
	_, err := b.PollReadyTickets(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 500")
}

func TestShortcutBackend_PollReadyTickets_ExcludeLabels(t *testing.T) {
	stories := []scStory{
		{
			ID:     1,
			Name:   "Normal story",
			AppURL: "https://app.shortcut.com/org/story/1",
		},
		{
			ID:     2,
			Name:   "In-progress story",
			AppURL: "https://app.shortcut.com/org/story/2",
			Labels: []scLabel{{Name: "in-progress"}},
		},
		{
			ID:     3,
			Name:   "Failed story",
			AppURL: "https://app.shortcut.com/org/story/3",
			Labels: []scLabel{{Name: "osmia-failed"}},
		},
		{
			ID:     4,
			Name:   "Clean story",
			AppURL: "https://app.shortcut.com/org/story/4",
		},
	}
	for i := range stories {
		stories[i].WorkflowStateID = 500
	}

	tests := []struct {
		name          string
		opts          []Option
		wantTicketIDs []string
	}{
		{
			name:          "default exclusion filters out in-progress and failed",
			wantTicketIDs: []string{"1", "4"},
		},
		{
			name:          "custom excludeLabels override",
			opts:          []Option{WithExcludeLabels([]string{"osmia-failed"})},
			wantTicketIDs: []string{"1", "2", "4"},
		},
		{
			name:          "empty excludeLabels disables exclusion",
			opts:          []Option{WithExcludeLabels([]string{})},
			wantTicketIDs: []string{"1", "2", "3", "4"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(searchResponse{Data: stories})
			}))
			defer srv.Close()

			allOpts := append([]Option{
				WithBaseURL(srv.URL),
				WithHTTPClient(srv.Client()),
			}, tc.opts...)
			b := NewShortcutBackend("tok", 500, testLogger(), allOpts...)

			tickets, err := b.PollReadyTickets(context.Background())
			require.NoError(t, err)

			gotIDs := make([]string, 0, len(tickets))
			for _, tk := range tickets {
				gotIDs = append(gotIDs, tk.ID)
			}
			assert.Equal(t, tc.wantTicketIDs, gotIDs)
		})
	}
}

func TestShortcutBackend_PollReadyTickets_RequiredLabels(t *testing.T) {
	stories := []scStory{
		{ID: 1, WorkflowStateID: 500, Name: "Unlabelled story"},
		{ID: 2, WorkflowStateID: 500, Name: "Team A story", Labels: []scLabel{{Name: "team-a"}}},
		{ID: 3, WorkflowStateID: 500, Name: "Both teams story", Labels: []scLabel{{Name: "team-a"}, {Name: "team b"}}},
		{ID: 4, WorkflowStateID: 500, Name: "Failed team A story", Labels: []scLabel{{Name: "team-a"}, {Name: "osmia-failed"}}},
	}

	tests := []struct {
		name          string
		opts          []Option
		wantTerms     []string
		wantNoLabel   bool
		wantTicketIDs []string
	}{
		{
			name:          "no labels configured",
			wantNoLabel:   true,
			wantTicketIDs: []string{"1", "2", "3"},
		},
		{
			name:          "one required label",
			opts:          []Option{WithLabels([]string{"team-a"})},
			wantTerms:     []string{`label:"team-a"`},
			wantTicketIDs: []string{"2", "3"},
		},
		{
			name:          "two labels, one with a space",
			opts:          []Option{WithLabels([]string{"team-a", "team b"})},
			wantTerms:     []string{`label:"team-a"`, `label:"team b"`},
			wantTicketIDs: []string{"3"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotQuery = r.URL.Query().Get("query")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(searchResponse{Data: stories})
			}))
			defer srv.Close()

			allOpts := append([]Option{
				WithBaseURL(srv.URL),
				WithHTTPClient(srv.Client()),
			}, tc.opts...)
			b := NewShortcutBackend("tok", 500, testLogger(), allOpts...)

			tickets, err := b.PollReadyTickets(context.Background())
			require.NoError(t, err)

			for _, term := range tc.wantTerms {
				assert.Contains(t, gotQuery, term)
			}
			if tc.wantNoLabel {
				assert.NotContains(t, gotQuery, "label:")
			}
			gotIDs := make([]string, 0, len(tickets))
			for _, tk := range tickets {
				gotIDs = append(gotIDs, tk.ID)
			}
			assert.Equal(t, tc.wantTicketIDs, gotIDs)
		})
	}
}

func TestShortcutBackend_PollReadyTickets_RepoURLFromExternalLinks(t *testing.T) {
	stories := []scStory{
		{
			ID:              10,
			Name:            "With repo",
			AppURL:          "https://app.shortcut.com/org/story/10",
			ExternalLinks:   []string{"https://www.notion.so/org/Spec-1", "https://gitlab.com/groups/org/-/epics/3", "https://gitlab.com/org/repo"},
			WorkflowStateID: 500,
		},
		{
			ID:              11,
			Name:            "Without repo",
			AppURL:          "https://app.shortcut.com/org/story/11",
			WorkflowStateID: 500,
		},
	}

	for i, link := range []string{
		"https://gitlab.com/org/repo.git%2Egit/-/merge_requests/12",
		"http://github.com/owner/repo/pull/7",
		"https://example-user@github.com/owner/repo",
		"https://github.com/owner/repo/%2e%2E/other",
		"https://github.com/owner/repo/pull%2f7",
		"https://github.com/owner/repo/pull%5C7",
		"https://github.com/owner/repo//pull/7",
	} {
		stories = append(stories, scStory{ID: 12 + i, WorkflowStateID: 500, ExternalLinks: []string{link}})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(searchResponse{Data: stories})
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithExcludeLabels([]string{}),
	)

	tickets, err := b.PollReadyTickets(context.Background())
	require.NoError(t, err)
	require.Len(t, tickets, len(stories))
	assert.Equal(t, "https://gitlab.com/org/repo", tickets[0].RepoURL)
	for i, ticket := range tickets[1:] {
		assert.Empty(t, ticket.RepoURL, "story %d", stories[i+1].ID)
	}
}

func TestRepoURLFromLinks(t *testing.T) {
	tests := []struct {
		name  string
		links []string
		want  string
	}{
		{name: "no links", links: nil, want: ""},
		{name: "repository only", links: []string{"https://gitlab.com/org/repo"}, want: "https://gitlab.com/org/repo"},
		{
			name:  "document before repository",
			links: []string{"https://www.notion.so/org/Design-123", "https://gitlab.com/org/sub/repo"},
			want:  "https://gitlab.com/org/sub/repo",
		},
		{name: "only non-repository links", links: []string{"https://docs.google.com/document/d/abc", "https://app.shortcut.com/org/story/1"}, want: ""},
		{
			name:  "gitlab merge request reduced to project",
			links: []string{"https://gitlab.com/org/sub/repo/-/merge_requests/12"},
			want:  "https://gitlab.com/org/sub/repo",
		},
		{
			name:  "github pull request reduced to repository",
			links: []string{"https://github.com/owner/repo/pull/7"},
			want:  "https://github.com/owner/repo",
		},
		{name: "trailing slash and .git removed", links: []string{"https://github.com/owner/repo.git/"}, want: "https://github.com/owner/repo"},
		{name: "query and fragment dropped", links: []string{"https://gitlab.com/org/repo?tab=readme#top"}, want: "https://gitlab.com/org/repo"},
		{name: "host alone is not a repository", links: []string{"https://github.com/owner"}, want: ""},
		{name: "gitlab group without project is not a repository", links: []string{"https://gitlab.com/org"}, want: ""},
		{name: "non-HTTPS scheme ignored", links: []string{"ssh://gitlab.com/org/repo"}},
		{
			name:  "github settings page before repository",
			links: []string{"https://github.com/settings/apps/new", "https://github.com/owner/repo"},
			want:  "https://github.com/owner/repo",
		},
		{
			name:  "repository before github settings page",
			links: []string{"https://github.com/owner/repo", "https://github.com/settings/apps/new"},
			want:  "https://github.com/owner/repo",
		},
		{
			name:  "gitlab group page before project",
			links: []string{"https://gitlab.com/groups/team/-/achievements", "https://gitlab.com/org/repo"},
			want:  "https://gitlab.com/org/repo",
		},
		{name: "gitlab user page alone", links: []string{"https://gitlab.com/-/user_settings/profile"}, want: ""},
		{name: "github marketplace alone", links: []string{"https://github.com/marketplace/actions/checkout"}, want: ""},
		{name: "surrounding whitespace tolerated", links: []string{"  https://gitlab.com/org/repo  "}, want: "https://gitlab.com/org/repo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, repoURLFromLinks(tt.links))
		})
	}
}

// --- lifecycle methods ---

func TestShortcutBackend_MarkInProgress_LabelFallback(t *testing.T) {
	// When no in-progress state is configured, falls back to adding a label.
	var calls []string
	var commentText string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			var p map[string]string
			_ = json.NewDecoder(r.Body).Decode(&p)
			commentText = p["text"]
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/labels"):
			var p map[string]string
			_ = json.NewDecoder(r.Body).Decode(&p)
			assert.Equal(t, "in-progress", p["name"])
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(), WithBaseURL(srv.URL))
	require.NoError(t, b.MarkInProgress(context.Background(), "42"))

	assert.Contains(t, calls, "POST /stories/42/comments")
	assert.Contains(t, calls, "POST /stories/42/labels")
	assert.Contains(t, commentText, "Osmia")
}

func TestShortcutBackend_MarkInProgress_StateTransition(t *testing.T) {
	// When inProgressStateName is set, transitions the story to the matching
	// state in the story's own workflow rather than adding a label.
	var calls []string
	var statePayload map[string]int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/stories/42":
			// Story is currently in "Ready for Development" (state 200).
			_ = json.NewEncoder(w).Encode(scStory{ID: 42, WorkflowStateID: 200})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/stories/42":
			_ = json.NewDecoder(r.Body).Decode(&statePayload)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 200, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithInProgressStateName("In Development"),
	)
	b.workflows = testWorkflows // pre-populate cache (skips Init)

	require.NoError(t, b.MarkInProgress(context.Background(), "42"))

	// Must post a comment AND transition the state, but NOT add a label.
	assert.Contains(t, calls, "POST /stories/42/comments")
	assert.Contains(t, calls, "GET /stories/42")
	assert.Contains(t, calls, "PUT /stories/42")
	assert.NotContains(t, calls, "POST /stories/42/labels")
	assert.Equal(t, int64(300), statePayload["workflow_state_id"])
}

func TestShortcutBackend_MarkInProgress_CommentFailureNonFatal(t *testing.T) {
	// A failed start comment should not block the state transition.
	var putCalled bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/stories/42":
			_ = json.NewEncoder(w).Encode(scStory{ID: 42, WorkflowStateID: 200})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			w.WriteHeader(http.StatusInternalServerError) // comment fails
		case r.Method == http.MethodPut:
			putCalled = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 200, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithInProgressStateName("In Development"),
	)
	b.workflows = testWorkflows

	err := b.MarkInProgress(context.Background(), "42")
	require.NoError(t, err, "comment failure should not propagate as an error")
	assert.True(t, putCalled, "state transition should still happen after comment failure")
}

func TestShortcutBackend_MarkRunInProgress_CommentListFailureIsRetryable(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /stories/42/comments":
					w.WriteHeader(status)
				case "GET /stories/42":
					_, _ = w.Write([]byte(`{"id":42}`))
				case "GET /member":
					_, _ = w.Write([]byte(`{"id":"osmia"}`))
				case "POST /stories/42/labels":
					w.WriteHeader(http.StatusCreated)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			b := NewShortcutBackend("tok", 200, testLogger(), WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))

			err := b.MarkRunInProgress(t.Context(), "42", "run-1")

			require.ErrorContains(t, err, "listing story comments")
			assert.NotErrorIs(t, err, ticketing.HTTPStatusError(http.StatusNotFound))
		})
	}
}

func TestShortcutBackend_MarkRunInProgress_DeduplicatesOnlyOwnComment(t *testing.T) {
	const runID = "run-1"
	marker := fmt.Sprintf("<!-- osmia-start:%x -->", sha256.Sum256([]byte(runID)))
	var memberLookups, posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /member":
			memberLookups.Add(1)
			_, _ = w.Write([]byte(`{"id":"osmia"}`))
		case "GET /stories/42/comments":
			comments := []map[string]string{{"author_id": "other-member", "text": marker}}
			if posts.Load() > 0 {
				comments = append(comments, map[string]string{"author_id": "osmia", "text": marker})
			}
			_ = json.NewEncoder(w).Encode(comments)
		case "POST /stories/42/comments":
			var comment map[string]string
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&comment))
			assert.Contains(t, strings.Split(comment["text"], "\n"), marker)
			posts.Add(1)
			w.WriteHeader(http.StatusCreated)
		case "POST /stories/42/labels":
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	b := NewShortcutBackend("tok", 200, testLogger(), WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))

	require.NoError(t, b.MarkRunInProgress(t.Context(), "42", runID))
	require.EqualValues(t, 1, posts.Load(), "another member's marker must not suppress the post")
	require.NoError(t, b.MarkRunInProgress(t.Context(), "42", runID))
	assert.EqualValues(t, 1, posts.Load(), "Osmia's marker must suppress a repeat post")
	assert.EqualValues(t, 1, memberLookups.Load())
}

func TestShortcutBackend_MarkComplete(t *testing.T) {
	var commentText string
	var statePayload map[string]int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/stories/42":
			// Story is in "In Development" (state 300).
			_ = json.NewEncoder(w).Encode(scStory{ID: 42, WorkflowStateID: 300})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			var payload map[string]string
			_ = json.NewDecoder(r.Body).Decode(&payload)
			commentText = payload["text"]
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/stories/42":
			_ = json.NewDecoder(r.Body).Decode(&statePayload)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
	)
	b.workflows = testWorkflows

	result := engine.TaskResult{
		Success:         true,
		Summary:         "Fixed the bug",
		MergeRequestURL: "https://github.com/owner/repo/pull/10",
	}
	err := b.MarkComplete(context.Background(), "42", result)
	require.NoError(t, err)

	assert.Contains(t, commentText, "Fixed the bug")
	assert.Contains(t, commentText, "https://github.com/owner/repo/pull/10")
	// Story should be transitioned to the "Done" state (ID 400, type "done").
	assert.Equal(t, int64(400), statePayload["workflow_state_id"])
}

func TestShortcutBackend_Init_HandbackRequiresBotMention(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/workflows" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	for name, option := range map[string]Option{
		"failure owner": WithFailureOwner("pat"),
		"failure state": WithFailureStateName("Needs a person"),
	} {
		t.Run(name, func(t *testing.T) {
			b := NewShortcutBackend("tok", 500, testLogger(), WithBaseURL(srv.URL), option)
			require.Error(t, b.Init(t.Context()))
		})
	}
}

func TestShortcutBackend_Init_RejectsMissingFailureState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/workflows":
			_, _ = w.Write([]byte(`[
				{"name":"Engineering","states":[{"id":100,"name":"Ready"},{"id":101,"name":"Needs a person"}]},
				{"name":"Operations","states":[{"id":200,"name":"Ready"}]}
			]`))
		case "/members":
			_, _ = w.Write([]byte(`[{"id":"11111111-1111-4111-8111-111111111111","profile":{"mention_name":"robodev"}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	for _, state := range []string{"Typo", "Needs a person"} {
		t.Run(state, func(t *testing.T) {
			b := NewShortcutBackend("tok", 0, testLogger(), WithBaseURL(srv.URL),
				WithOwnerMentionName("robodev"), WithWorkflowStateName("Ready"), WithFailureStateName(state))
			require.ErrorContains(t, b.Init(t.Context()), state)
		})
	}
}

func TestShortcutBackend_MarkFailed_DoesNotCommentWhenUpdateFails(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := r.Method + " " + r.URL.Path
		calls = append(calls, call)
		if call == "PUT /stories/bulk" {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(), WithBaseURL(srv.URL))
	for range 2 {
		require.Error(t, b.MarkFailed(t.Context(), "7", "timeout exceeded"))
	}
	assert.Equal(t, []string{"PUT /stories/bulk", "PUT /stories/bulk"}, calls)
}

func TestShortcutBackend_MarkFailed(t *testing.T) {
	const botID = "11111111-1111-4111-8111-111111111111"
	const personID = "22222222-2222-4222-8222-222222222222"
	const failureState = "Needs a person"
	tests := []struct {
		name, owner, state, update string
		storyStateID               int
	}{
		{
			name:   "without handback options",
			update: `{"story_ids":[7],"labels_add":[{"name":"osmia-failed"}]}`,
		},
		{
			name:   "mention name and state",
			owner:  "@Pat",
			state:  failureState,
			update: `{"story_ids":[7],"labels_add":[{"name":"osmia-failed"}],"owner_ids_remove":["` + botID + `"],"owner_ids_add":["` + personID + `"],"workflow_state_id":600}`,
		},
		{
			name:   "member UUID only",
			owner:  personID,
			update: `{"story_ids":[7],"labels_add":[{"name":"osmia-failed"}],"owner_ids_remove":["` + botID + `"],"owner_ids_add":["` + personID + `"]}`,
		},
		{
			name:   "state only",
			state:  failureState,
			update: `{"story_ids":[7],"labels_add":[{"name":"osmia-failed"}],"owner_ids_remove":["` + botID + `"],"workflow_state_id":600}`,
		},
		{
			name:         "story moved to unknown workflow",
			owner:        "pat",
			state:        failureState,
			storyStateID: 700,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storyStateID := tt.storyStateID
			if storyStateID == 0 {
				storyStateID = 500
			}
			var update json.RawMessage
			var comment map[string]string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /workflows":
					_, _ = w.Write([]byte(`[
						{"id":1,"states":[{"id":400,"name":"` + failureState + `"}]},
						{"id":2,"states":[{"id":500,"name":"In Development"},{"id":600,"name":"` + failureState + `"}]}
					]`))
				case "GET /members":
					_, _ = w.Write([]byte(`[
						{"id":"` + botID + `","profile":{"mention_name":"robodev"}},
						{"id":"` + personID + `","profile":{"mention_name":"pat"}}
					]`))
				case "GET /stories/7":
					_, _ = fmt.Fprintf(w, `{"id":7,"workflow_state_id":%d}`, storyStateID)
				case "PUT /stories/bulk":
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&update))
				case "POST /stories/7/comments":
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&comment))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			b := NewShortcutBackend("tok", 500, testLogger(), WithBaseURL(srv.URL),
				WithOwnerMentionName("robodev"), WithFailureOwner(tt.owner), WithFailureStateName(tt.state))
			ctx := t.Context()
			require.NoError(t, b.Init(ctx))
			err := b.MarkFailed(ctx, "7", "timeout exceeded")
			if tt.storyStateID != 0 {
				require.Error(t, err)
				assert.Empty(t, update)
				assert.Empty(t, comment)
				return
			}
			require.NoError(t, err)

			assert.JSONEq(t, tt.update, string(update))
			assert.Contains(t, comment["text"], "timeout exceeded")
		})
	}
}

func TestShortcutBackend_MarkRunFailed_HandsBackAfterLookupTimeout(t *testing.T) {
	for _, tt := range []struct {
		name   string
		budget time.Duration
	}{
		{name: "half the remaining budget", budget: 2 * time.Second},
		{name: "two-second cap", budget: 10 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parentDeadline := time.Now().Add(tt.budget)
			ctx, cancel := context.WithDeadline(t.Context(), parentDeadline)
			defer cancel()

			var writes []string
			client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				deadline, ok := r.Context().Deadline()
				require.True(t, ok, "request must have a deadline")
				switch request := r.Method + " " + r.URL.Path; request {
				case "GET /stories/7/comments":
					now := time.Now()
					lookupBudget := min(2*time.Second, parentDeadline.Sub(now)/2)
					assert.WithinDuration(t, now.Add(lookupBudget), deadline, 100*time.Millisecond)
					return nil, context.DeadlineExceeded
				case "PUT /stories/bulk", "POST /stories/7/comments":
					assert.Equal(t, parentDeadline, deadline)
					require.NoError(t, r.Context().Err())
					writes = append(writes, request)
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				default:
					t.Fatalf("unexpected request %s", request)
					return nil, nil
				}
			})}
			backend := NewShortcutBackend("tok", 500, testLogger(), WithBaseURL("http://shortcut.invalid"), WithHTTPClient(client))

			require.NoError(t, backend.MarkRunFailed(ctx, "7", "run", "job gone"))
			assert.Equal(t, []string{"PUT /stories/bulk", "POST /stories/7/comments"}, writes)
		})
	}
}

func TestShortcutBackend_AddComment(t *testing.T) {
	var receivedBody map[string]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/stories/5/comments", r.URL.Path)
		_ = json.NewDecoder(r.Body).Decode(&receivedBody)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 500, testLogger(), WithBaseURL(srv.URL))
	err := b.AddComment(context.Background(), "5", "progress update")
	require.NoError(t, err)
	assert.Equal(t, "progress update", receivedBody["text"])
}

func TestShortcutBackend_WithBaseURL(t *testing.T) {
	b := NewShortcutBackend("tok", 500, testLogger(), WithBaseURL("https://custom.shortcut.com/api/v3/"))
	assert.Equal(t, "https://custom.shortcut.com/api/v3", b.baseURL)
}

// --- multi-workflow mapping tests ---

// twoWorkflowFixture returns a pair of Shortcut workflows suitable for use in
// multi-mapping tests. Workflow A contains "Ready for Dev A" (ID 201) and
// "In Dev A" (ID 301). Workflow B contains "Ready for Dev B" (ID 202) and
// "In Dev B" (ID 302).
var twoWorkflowFixture = []scWorkflow{
	{
		ID:   10,
		Name: "Workflow A",
		States: []scWorkflowState{
			{ID: 101, Name: "Backlog A", Type: "unstarted"},
			{ID: 201, Name: "Ready for Dev A", Type: "unstarted"},
			{ID: 301, Name: "In Dev A", Type: "started"},
			{ID: 401, Name: "Done A", Type: "done"},
		},
	},
	{
		ID:   20,
		Name: "Workflow B",
		States: []scWorkflowState{
			{ID: 102, Name: "Backlog B", Type: "unstarted"},
			{ID: 202, Name: "Ready for Dev B", Type: "unstarted"},
			{ID: 302, Name: "In Dev B", Type: "started"},
			{ID: 402, Name: "Done B", Type: "done"},
		},
	},
}

func TestShortcutBackend_Init_MultipleWorkflowMappings(t *testing.T) {
	// Init should resolve the trigger state IDs for each mapping independently.
	srv := httptest.NewServer(workflowsHandler(t, twoWorkflowFixture))
	defer srv.Close()

	mappings := []WorkflowMapping{
		{TriggerState: "Ready for Dev A", InProgressState: "In Dev A"},
		{TriggerState: "Ready for Dev B", InProgressState: "In Dev B"},
	}

	b := NewShortcutBackend("tok", 0, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithWorkflowMappings(mappings),
	)

	require.NoError(t, b.Init(context.Background()))

	got := b.WorkflowMappings()
	require.Len(t, got, 2)
	assert.Equal(t, int64(201), got[0].triggerStateID, "first mapping trigger state ID")
	assert.Equal(t, int64(202), got[1].triggerStateID, "second mapping trigger state ID")

	// WorkflowStateID should return the first mapping's resolved ID.
	assert.Equal(t, int64(201), b.WorkflowStateID())
}

func TestShortcutBackend_PollReadyTickets_MultipleWorkflows(t *testing.T) {
	// Two mappings with different trigger states. The mock server returns
	// distinct stories for each query. Verify that all stories are returned in
	// the merged result.
	storiesA := []scStory{
		{ID: 1, WorkflowStateID: 201, Name: "Story in WF A", AppURL: "https://app.shortcut.com/org/story/1"},
	}
	storiesB := []scStory{
		{ID: 2, WorkflowStateID: 202, Name: "Story in WF B", AppURL: "https://app.shortcut.com/org/story/2"},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query().Get("query")
		switch {
		case strings.Contains(q, "Ready for Dev A"):
			_ = json.NewEncoder(w).Encode(searchResponse{Data: storiesA})
		case strings.Contains(q, "Ready for Dev B"):
			_ = json.NewEncoder(w).Encode(searchResponse{Data: storiesB})
		default:
			workflowsHandler(t, twoWorkflowFixture)(w, r)
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 0, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithWorkflowMappings([]WorkflowMapping{
			{TriggerState: "Ready for Dev A", InProgressState: "In Dev A"},
			{TriggerState: "Ready for Dev B", InProgressState: "In Dev B"},
		}),
		WithExcludeLabels([]string{}),
	)

	ctx := context.Background()
	require.NoError(t, b.Init(ctx))
	tickets, err := b.PollReadyTickets(ctx)
	require.NoError(t, err)
	require.Len(t, tickets, 2)

	ids := make(map[string]bool, 2)
	for _, tk := range tickets {
		ids[tk.ID] = true
	}
	assert.True(t, ids["1"], "story 1 from workflow A should be present")
	assert.True(t, ids["2"], "story 2 from workflow B should be present")
}

func TestShortcutBackend_PollReadyTickets_DeduplicatesOverlap(t *testing.T) {
	// When the same story appears in the results for two different trigger state
	// queries (e.g. because the search DSL is fuzzy), it should only appear
	// once in the final result.
	sharedStory := scStory{ID: 99, WorkflowStateID: 201, Name: "Shared story", AppURL: "https://app.shortcut.com/org/story/99"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search/stories" {
			workflowsHandler(t, twoWorkflowFixture)(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Both queries return the same story.
		_ = json.NewEncoder(w).Encode(searchResponse{Data: []scStory{sharedStory}})
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 0, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithWorkflowMappings([]WorkflowMapping{
			{TriggerState: "Ready for Dev A", InProgressState: "In Dev A"},
			{TriggerState: "Ready for Dev B", InProgressState: "In Dev B"},
		}),
		WithExcludeLabels([]string{}),
	)

	ctx := context.Background()
	require.NoError(t, b.Init(ctx))
	tickets, err := b.PollReadyTickets(ctx)
	require.NoError(t, err)
	require.Len(t, tickets, 1, "duplicate story should appear only once")
	assert.Equal(t, "99", tickets[0].ID)
}

func TestShortcutBackend_MarkInProgress_PicksCorrectMapping(t *testing.T) {
	// When two mappings are configured, MarkInProgress should select the
	// mapping whose trigger state IDs include the story's current state and
	// transition to that mapping's InProgressState — not the other one.
	//
	// The story is currently in state 202 ("Ready for Dev B"), so mapping 2
	// should be selected and the story transitioned to state 302 ("In Dev B").
	var statePayload map[string]int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/stories/55":
			// Story is currently in "Ready for Dev B" (state 202).
			_ = json.NewEncoder(w).Encode(scStory{ID: 55, WorkflowStateID: 202})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/stories/55":
			_ = json.NewDecoder(r.Body).Decode(&statePayload)
			w.WriteHeader(http.StatusOK)
		default:
			workflowsHandler(t, twoWorkflowFixture)(w, r)
		}
	}))
	defer srv.Close()

	b := NewShortcutBackend("tok", 0, testLogger(),
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithWorkflowMappings([]WorkflowMapping{
			{TriggerState: "Ready for Dev A", InProgressState: "In Dev A"},
			{TriggerState: "Ready for Dev B", InProgressState: "In Dev B"},
		}),
	)
	ctx := context.Background()
	require.NoError(t, b.Init(ctx))
	require.NoError(t, b.MarkInProgress(ctx, "55"))

	// The state transition must use "In Dev B" (ID 302), not "In Dev A" (ID 301).
	assert.Equal(t, int64(302), statePayload["workflow_state_id"],
		"expected transition to 'In Dev B' (state 302) based on mapping 2")
}

func TestShortcutBackendExposesConfiguredCustomField(t *testing.T) {
	const story = `{
		"id":42, "workflow_state_id":500, "moved_at":"2026-01-01T10:00:00Z",
		"created_at":"2025-12-31T10:00:00Z",
		"custom_fields":[{"field_id":"other","value":"ignore"},{"field_id":"use-case","value":"Renewals"}]
	}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch r.URL.Path {
		case "/workflows":
			body = "[]"
		case "/custom-fields":
			body = `[{"id":"use-case","name":"Use Case"}]`
		case "/search/stories":
			body = `{"data":[` + story + `,{"id":22,"workflow_state_id":500,"created_at":"2026-01-02T00:00:00Z"}]}`
		case "/stories/42":
			body = story
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	backend := NewShortcutBackend("test-token", 500, testLogger(),
		WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithCustomField("Use Case"))
	require.NoError(t, backend.Init(t.Context()))
	tickets, err := backend.PollReadyTickets(t.Context())
	require.NoError(t, err)
	require.Len(t, tickets, 2)
	assert.Equal(t, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), tickets[1].ReadyAt)
	assert.Equal(t, map[string]string{"Use Case": "Renewals"}, tickets[0].CustomFields)
	assert.Equal(t, time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC), tickets[0].ReadyAt)

	fetched, err := backend.FetchTicket(t.Context(), "42")
	require.NoError(t, err)
	assert.Equal(t, tickets[0], fetched)
}

func TestShortcutBackendBoundsCustomFieldLookupAtStartup(t *testing.T) {
	var deadline time.Time
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		body := "[]"
		if r.URL.Path == "/custom-fields" {
			deadline, _ = r.Context().Deadline()
			body = `[{"id":"key","name":"Use Case"}]`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	backend := NewShortcutBackend("", 1, testLogger(), WithBaseURL("https://shortcut.invalid"),
		WithHTTPClient(client), WithCustomField("Use Case"))

	started := time.Now()
	require.NoError(t, backend.Init(t.Context()))
	assert.False(t, deadline.Before(started), "the custom-field request needs a deadline")
	assert.False(t, deadline.After(time.Now().Add(requestTimeout)))
}

func TestShortcutKeyedPollRequiresAllTriggerQueries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/workflows":
			_ = json.NewEncoder(w).Encode(twoWorkflowFixture)
		case "/custom-fields":
			_, _ = w.Write([]byte(`[{"id":"key","name":"Use Case"}]`))
		case "/search/stories":
			if strings.Contains(r.URL.Query().Get("query"), "Ready for Dev A") {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":22,"workflow_state_id":202,"custom_fields":[{"field_id":"key","value":"A"}]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for _, keyed := range []bool{false, true} {
		opts := []Option{
			WithBaseURL(server.URL), WithHTTPClient(server.Client()),
			WithWorkflowMappings([]WorkflowMapping{{TriggerState: "Ready for Dev A"}, {TriggerState: "Ready for Dev B"}}),
		}
		if keyed {
			opts = append(opts, WithCustomField("Use Case"))
		}
		backend := NewShortcutBackend("test-token", 0, testLogger(), opts...)
		require.NoError(t, backend.Init(t.Context()))
		tickets, err := backend.PollReadyTickets(t.Context())
		if keyed {
			require.Error(t, err)
			assert.Empty(t, tickets)
		} else {
			require.NoError(t, err)
			require.Len(t, tickets, 1)
		}
	}
}

func TestShortcutBackend_MarkRunInProgress_KeepsMappedDestinationOnRetry(t *testing.T) {
	var state atomic.Int64
	state.Store(202)
	var commentLookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /stories/55":
			_ = json.NewEncoder(w).Encode(scStory{ID: 55, WorkflowStateID: state.Load()})
		case "PUT /stories/55":
			var payload map[string]int64
			if assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload)) {
				state.Store(payload["workflow_state_id"])
			}
		case "GET /stories/55/comments":
			if commentLookups.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`[]`))
		case "POST /stories/55/comments":
			w.WriteHeader(http.StatusCreated)
		case "GET /member":
			_, _ = w.Write([]byte(`{"id":"osmia"}`))
		default:
			workflowsHandler(t, twoWorkflowFixture)(w, r)
		}
	}))
	defer srv.Close()
	b := NewShortcutBackend("tok", 0, testLogger(), WithBaseURL(srv.URL), WithHTTPClient(srv.Client()),
		WithWorkflowMappings([]WorkflowMapping{
			{TriggerState: "Ready for Dev A", InProgressState: "In Dev A"},
			{TriggerState: "Ready for Dev B", InProgressState: "In Dev B"},
		}))
	require.NoError(t, b.Init(t.Context()))

	require.Error(t, b.MarkRunInProgress(t.Context(), "55", "run"))
	require.EqualValues(t, 302, state.Load())
	require.NoError(t, b.MarkRunInProgress(t.Context(), "55", "run"))
	assert.EqualValues(t, 302, state.Load())
}

func TestShortcutBackendProgressRetryKeepsAdvancedStory(t *testing.T) {
	state := int64(202)
	var puts int
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, "{}"
		switch r.Method + " " + r.URL.Path {
		case "GET /workflows":
			data, err := json.Marshal(twoWorkflowFixture)
			require.NoError(t, err)
			body = string(data)
		case "GET /stories/55":
			body = fmt.Sprintf(`{"id":55,"workflow_state_id":%d}`, state)
		case "PUT /stories/55":
			var payload map[string]int64
			require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
			state = payload["workflow_state_id"]
			puts++
			if puts == 1 {
				status = http.StatusServiceUnavailable
			}
		case "GET /stories/55/comments":
			body = "[]"
		case "GET /member":
			body = `{"id":"osmia"}`
		case "POST /stories/55/comments":
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	b := NewShortcutBackend("", 0, testLogger(), WithBaseURL("https://shortcut.invalid"), WithHTTPClient(client),
		WithWorkflowMappings([]WorkflowMapping{{TriggerState: "Ready for Dev B", InProgressState: "In Dev B"}}))
	require.NoError(t, b.Init(t.Context()))
	require.Error(t, b.MarkRunInProgress(t.Context(), "55", "run"))
	require.EqualValues(t, 302, state)

	state = 402
	require.NoError(t, b.MarkRunInProgress(t.Context(), "55", "run"))
	assert.EqualValues(t, 402, state)
	assert.Equal(t, 1, puts)
}

func TestShortcutBackend_MemberLookupDoesNotBlockAnotherRequest(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	first := make(chan error, 1)
	second := make(chan error, 1)
	var lookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/member" && lookups.Add(1) == 1 {
			close(entered)
			<-release
		}
		_, _ = w.Write([]byte(`{"id":"osmia"}`))
	}))
	defer srv.Close()
	b := NewShortcutBackend("tok", 200, testLogger(), WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	go func() { _, err := b.authenticatedMemberID(t.Context()); first <- err }()
	<-entered
	go func() { _, err := b.authenticatedMemberID(t.Context()); second <- err }()
	select {
	case err := <-second:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		t.Error("a stalled member lookup blocked the next request")
	}
	close(release)
	assert.NoError(t, <-first)
}
