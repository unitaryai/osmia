package webhook

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// validReviewTaskFields returns the fields of a review task that passes
// every check, as a map so a test can change or drop one.
func validReviewTaskFields() map[string]any {
	return map[string]any{
		"request_id":   "req-1",
		"repo_url":     "https://git.example.com/acme/app.git",
		"checkout_ref": "0123456789abcdef0123456789abcdef01234567",
		"title":        "Review of the login change",
		"prompt":       "Review this change for security problems.",
		"engine":       "claude-code",
		"model":        "example-model",
		"callback_url": "https://hooks.example.com/reviews?token=abc",
		"labels":       []string{"team:platform", "priority=high"},
	}
}

func reviewTaskJSON(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(fields)
	require.NoError(t, err)
	return body
}

func TestParseReviewTaskRequestAcceptsValidTask(t *testing.T) {
	got, err := parseReviewTaskRequest(reviewTaskJSON(t, validReviewTaskFields()))

	require.NoError(t, err)
	assert.Equal(t, ReviewTaskRequest{
		RequestID:   "req-1",
		RepoURL:     "https://git.example.com/acme/app.git",
		CheckoutRef: "0123456789abcdef0123456789abcdef01234567",
		Title:       "Review of the login change",
		Prompt:      "Review this change for security problems.",
		Engine:      "claude-code",
		Model:       "example-model",
		CallbackURL: "https://hooks.example.com/reviews?token=abc",
		Labels:      []string{"team:platform", "priority=high"},
	}, got)
}

func TestParseReviewTaskRequestAcceptsEmptyContextRepos(t *testing.T) {
	fields := validReviewTaskFields()
	fields["context_repos"] = []any{}

	_, err := parseReviewTaskRequest(reviewTaskJSON(t, fields))

	assert.NoError(t, err)
}

func TestParseReviewTaskRequestRejectsInvalidTask(t *testing.T) {
	tests := []struct {
		name    string
		change  func(map[string]any)
		wantErr string
	}{
		{name: "missing request_id", change: func(f map[string]any) { delete(f, "request_id") }, wantErr: "request_id is required"},
		{name: "request_id with a space", change: func(f map[string]any) { f["request_id"] = "req 1" }, wantErr: "request_id must be"},
		{name: "request_id starting with a dash", change: func(f map[string]any) { f["request_id"] = "-req" }, wantErr: "request_id must be"},
		{name: "request_id too long", change: func(f map[string]any) { f["request_id"] = strings.Repeat("a", 129) }, wantErr: "request_id must be"},
		{name: "missing repo_url", change: func(f map[string]any) { delete(f, "repo_url") }, wantErr: "repo_url is required"},
		{name: "http repo_url", change: func(f map[string]any) { f["repo_url"] = "http://git.example.com/acme/app.git" }, wantErr: "repo_url must be an https URL"},
		{name: "ssh repo_url", change: func(f map[string]any) { f["repo_url"] = "git@git.example.com:acme/app.git" }, wantErr: "repo_url must be an https URL"},
		{name: "repo_url with credentials", change: func(f map[string]any) { f["repo_url"] = "https://user:token@git.example.com/acme/app.git" }, wantErr: "must not contain credentials"},
		{name: "repo_url with a query", change: func(f map[string]any) { f["repo_url"] = "https://git.example.com/acme/app.git?x=1" }, wantErr: "must not contain credentials, a query"},
		{name: "missing checkout_ref", change: func(f map[string]any) { delete(f, "checkout_ref") }, wantErr: "checkout_ref is required"},
		{name: "branch base_ref", change: func(f map[string]any) { f["base_ref"] = "main" }, wantErr: "base_ref must be a full 40-character"},
		{name: "abbreviated base_ref", change: func(f map[string]any) { f["base_ref"] = "0123456" }, wantErr: "base_ref must be a full 40-character"},
		{name: "upper-case base_ref", change: func(f map[string]any) { f["base_ref"] = strings.Repeat("A", 40) }, wantErr: "base_ref must be a full 40-character"},
		{name: "option base_ref", change: func(f map[string]any) { f["base_ref"] = "--upload-pack=touch /tmp/x" }, wantErr: "base_ref must be a full 40-character"},
		{name: "missing prompt", change: func(f map[string]any) { delete(f, "prompt") }, wantErr: "prompt is required"},
		{name: "blank prompt", change: func(f map[string]any) { f["prompt"] = "  \n" }, wantErr: "prompt is required"},
		{name: "prompt too long", change: func(f map[string]any) { f["prompt"] = strings.Repeat("p", 64<<10+1) }, wantErr: "prompt must be at most 65536 bytes"},
		{name: "title too long", change: func(f map[string]any) { f["title"] = strings.Repeat("t", 257) }, wantErr: "title must be at most"},
		{name: "title with a newline", change: func(f map[string]any) { f["title"] = "a\nb" }, wantErr: "title must not contain control characters"},
		{name: "engine with whitespace", change: func(f map[string]any) { f["engine"] = "claude code" }, wantErr: "engine must be"},
		{name: "model too long", change: func(f map[string]any) { f["model"] = strings.Repeat("m", 129) }, wantErr: "model must be"},
		{name: "missing callback_url", change: func(f map[string]any) { delete(f, "callback_url") }, wantErr: "callback_url is required"},
		{name: "too many labels", change: func(f map[string]any) { f["labels"] = make([]string, 21) }, wantErr: "labels must hold at most 20 entries"},
		{name: "empty label", change: func(f map[string]any) { f["labels"] = []string{""} }, wantErr: "labels[0] must be"},
		{name: "label with a space", change: func(f map[string]any) { f["labels"] = []string{"ok", "not ok"} }, wantErr: "labels[1] must be"},
		{name: "unknown field", change: func(f map[string]any) { f["priority"] = "high" }, wantErr: `unknown field "priority"`},
		{name: "wrong type", change: func(f map[string]any) { f["labels"] = "one" }, wantErr: "not a valid review task"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fields := validReviewTaskFields()
			tt.change(fields)

			_, err := parseReviewTaskRequest(reviewTaskJSON(t, fields))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestParseReviewTaskRequestRejectsMalformedBody(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{name: "not JSON", body: "request_id=req-1", wantErr: "not a valid review task"},
		{name: "array", body: "[]", wantErr: "not a valid review task"},
		{name: "two objects", body: string(reviewTaskJSON(t, validReviewTaskFields())) + "{}", wantErr: "a single JSON object"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseReviewTaskRequest([]byte(tt.body))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// TestParseReviewTaskRequestErrorsNeverQuoteTheCallbackURL keeps a callback
// URL's query, which can carry a token, out of answers.
func TestParseReviewTaskRequestErrorsNeverQuoteTheCallbackURL(t *testing.T) {
	fields := validReviewTaskFields()
	fields["callback_url"] = "https://hooks.example.com/" + strings.Repeat("x", 2048) + "?token=secret-token"

	_, err := parseReviewTaskRequest(reviewTaskJSON(t, fields))

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-token")
}

func TestParseReviewTaskRequestAcceptsABaseRef(t *testing.T) {
	const base = "89abcdef0123456789abcdef0123456789abcdef"
	fields := validReviewTaskFields()
	fields["base_ref"] = base

	got, err := parseReviewTaskRequest(reviewTaskJSON(t, fields))

	require.NoError(t, err)
	assert.Equal(t, base, got.BaseRef)
}
