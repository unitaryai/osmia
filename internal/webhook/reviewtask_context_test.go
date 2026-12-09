package webhook

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseReviewTaskRequestAcceptsContextRepos(t *testing.T) {
	fields := validReviewTaskFields()
	fields["context_repos"] = []any{
		map[string]any{
			"repo_url": "https://git.example.com/acme/lib.git",
			"ref":      "main",
			"paths":    []string{"api/schema.proto", "docs", ".github/workflows"},
		},
		map[string]any{
			"repo_url": "https://git.example.com/acme/consumer",
			"paths":    []string{"internal/client"},
		},
		map[string]any{
			"repo_url": "https://git.example.com/acme/lib/sub",
			"ref":      "0123456789abcdef0123456789abcdef01234567",
			"paths":    []string{"docs"},
		},
	}

	got, err := parseReviewTaskRequest(reviewTaskJSON(t, fields))

	require.NoError(t, err)
	assert.Equal(t, []ReviewContextRepo{
		{RepoURL: "https://git.example.com/acme/lib.git", Ref: "main", Paths: []string{"api/schema.proto", "docs", ".github/workflows"}},
		{RepoURL: "https://git.example.com/acme/consumer", Paths: []string{"internal/client"}},
		{RepoURL: "https://git.example.com/acme/lib/sub", Ref: "0123456789abcdef0123456789abcdef01234567", Paths: []string{"docs"}},
	}, got.ContextRepos)
}

func TestParseReviewTaskRequestRejectsInvalidContextRepos(t *testing.T) {
	repo := func(change func(map[string]any)) []any {
		r := map[string]any{"repo_url": "https://git.example.com/acme/lib.git", "paths": []string{"docs"}}
		change(r)
		return []any{r}
	}
	tooManyRepos := make([]any, 11)
	for i := range tooManyRepos {
		tooManyRepos[i] = map[string]any{"repo_url": fmt.Sprintf("https://git.example.com/acme/lib%d.git", i), "paths": []string{"docs"}}
	}

	tests := []struct {
		name    string
		repos   []any
		wantErr string
	}{
		{name: "too many repositories", repos: tooManyRepos, wantErr: "context_repos must hold at most 10 entries"},
		{name: "missing repo_url", repos: repo(func(r map[string]any) { delete(r, "repo_url") }), wantErr: "context_repos[0].repo_url is required"},
		{name: "http repo_url", repos: repo(func(r map[string]any) { r["repo_url"] = "http://git.example.com/acme/lib.git" }), wantErr: "context_repos[0].repo_url must be an https URL"},
		{name: "repo_url with credentials", repos: repo(func(r map[string]any) { r["repo_url"] = "https://user:token@git.example.com/acme/lib.git" }), wantErr: "context_repos[0].repo_url must not contain credentials"},
		{name: "repo_url without a path", repos: repo(func(r map[string]any) { r["repo_url"] = "https://git.example.com/" }), wantErr: "context_repos[0].repo_url must name a repository"},
		{name: "repo_url with a dot-dot segment", repos: repo(func(r map[string]any) { r["repo_url"] = "https://git.example.com/acme/../lib.git" }), wantErr: "context_repos[0].repo_url must name a repository"},
		{name: "ref starting with a dash", repos: repo(func(r map[string]any) { r["ref"] = "--upload-pack=x" }), wantErr: "context_repos[0].ref must be"},
		{name: "ref with a space", repos: repo(func(r map[string]any) { r["ref"] = "a b" }), wantErr: "context_repos[0].ref must be"},
		{name: "ref with a dot-dot", repos: repo(func(r map[string]any) { r["ref"] = "main..other" }), wantErr: "context_repos[0].ref must be"},
		{name: "ref ending in .lock", repos: repo(func(r map[string]any) { r["ref"] = "main.lock" }), wantErr: "context_repos[0].ref must be"},
		{name: "ref ending in a slash", repos: repo(func(r map[string]any) { r["ref"] = "main/" }), wantErr: "context_repos[0].ref must be"},
		{name: "ref ending in a dot", repos: repo(func(r map[string]any) { r["ref"] = "main." }), wantErr: "context_repos[0].ref must be"},
		{name: "ref with an empty component", repos: repo(func(r map[string]any) { r["ref"] = "release//1" }), wantErr: "context_repos[0].ref must be"},
		{name: "ref with a component starting with a dot", repos: repo(func(r map[string]any) { r["ref"] = "release/.1" }), wantErr: "context_repos[0].ref must be"},
		{name: "no paths", repos: repo(func(r map[string]any) { delete(r, "paths") }), wantErr: "context_repos[0].paths must hold between 1 and 50 entries"},
		{name: "too many paths", repos: repo(func(r map[string]any) { r["paths"] = make([]string, 51) }), wantErr: "context_repos[0].paths must hold between 1 and 50 entries"},
		{name: "absolute path", repos: repo(func(r map[string]any) { r["paths"] = []string{"/etc"} }), wantErr: "context_repos[0].paths[0] must be"},
		{name: "path escaping the repository", repos: repo(func(r map[string]any) { r["paths"] = []string{"docs/../../x"} }), wantErr: "context_repos[0].paths[0] must be"},
		{name: "path that is the whole repository", repos: repo(func(r map[string]any) { r["paths"] = []string{"."} }), wantErr: "context_repos[0].paths[0] must be"},
		{name: "path with a glob", repos: repo(func(r map[string]any) { r["paths"] = []string{"docs", "*.md"} }), wantErr: "context_repos[0].paths[1] must be"},
		{name: "path with a negation", repos: repo(func(r map[string]any) { r["paths"] = []string{"!docs"} }), wantErr: "context_repos[0].paths[0] must be"},
		{name: "path with an empty segment", repos: repo(func(r map[string]any) { r["paths"] = []string{"docs//api"} }), wantErr: "context_repos[0].paths[0] must be"},
		{name: "path too long", repos: repo(func(r map[string]any) { r["paths"] = []string{strings.Repeat("a", 257)} }), wantErr: "context_repos[0].paths[0] must be"},
		{name: "unknown field", repos: repo(func(r map[string]any) { r["token"] = "x" }), wantErr: `unknown field "token"`},
		{name: "repeated repository", repos: []any{
			map[string]any{"repo_url": "https://git.example.com/acme/lib.git", "paths": []string{"docs"}},
			map[string]any{"repo_url": "https://git.example.com/acme/lib.git", "paths": []string{"api"}},
		}, wantErr: "context_repos[1].repo_url repeats context_repos[0]"},
		{name: "repeated repository through an empty segment", repos: []any{
			map[string]any{"repo_url": "https://git.example.com/acme/lib", "paths": []string{"docs"}},
			map[string]any{"repo_url": "https://git.example.com/acme//lib", "paths": []string{"api"}},
		}, wantErr: "context_repos[1].repo_url repeats context_repos[0]"},
		{name: "repeated repository through a dot segment", repos: []any{
			map[string]any{"repo_url": "https://git.example.com/acme/lib", "paths": []string{"docs"}},
			map[string]any{"repo_url": "https://git.example.com/acme/./lib", "paths": []string{"api"}},
		}, wantErr: "context_repos[1].repo_url repeats context_repos[0]"},
		{name: "repeated repository through a .git segment", repos: []any{
			map[string]any{"repo_url": "https://git.example.com/acme/lib", "paths": []string{"docs"}},
			map[string]any{"repo_url": "https://git.example.com/acme/lib/.git", "paths": []string{"api"}},
		}, wantErr: "context_repos[1].repo_url repeats context_repos[0]"},
		{name: "repository inside another's .git", repos: []any{
			map[string]any{"repo_url": "https://git.example.com/acme/lib/.git/sub", "paths": []string{"api"}},
			map[string]any{"repo_url": "https://git.example.com/acme/lib", "paths": []string{"docs"}},
		}, wantErr: "context repository 0: repository URL must not have a .git segment"},
		{name: "nested repository with overlapping paths", repos: []any{
			map[string]any{"repo_url": "https://git.example.com/acme/lib", "paths": []string{"sub"}},
			map[string]any{"repo_url": "https://git.example.com/acme/lib/sub", "paths": []string{"docs"}},
		}, wantErr: "context_repos[1].paths overlap those of context_repos[0]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fields := validReviewTaskFields()
			fields["context_repos"] = tt.repos

			_, err := parseReviewTaskRequest(reviewTaskJSON(t, fields))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
