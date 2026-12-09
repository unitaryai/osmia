package engine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContextRepoDir(t *testing.T) {
	tests := []struct {
		repoURL string
		want    string
	}{
		{repoURL: "https://git.example.com/acme/lib.git", want: "git.example.com/acme/lib"},
		{repoURL: "https://Git.Example.com/acme/lib/", want: "git.example.com/acme/lib"},
		{repoURL: "https://git.example.com:8443/acme/lib", want: "git.example.com:8443/acme/lib"},
	}
	for _, tt := range tests {
		t.Run(tt.repoURL, func(t *testing.T) {
			got, err := ContextRepoDir(tt.repoURL)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestContextRepoDirRefusesURLsItCannotPlace(t *testing.T) {
	for _, repoURL := range []string{
		"ssh://git.example.com/acme/lib.git",
		"https://git.example.com",
		"https://git.example.com/acme/../../etc",
		"https://user:pass@git.example.com/acme/lib.git",
		"https://git.example.com/acme/lib?x=1",
		"https://git.example.com/acme/lib/.git/sub",
		"https://git.example.com/acme/lib/.GIT/sub",
	} {
		t.Run(repoURL, func(t *testing.T) {
			_, err := ContextRepoDir(repoURL)

			assert.Error(t, err)
		})
	}
}

func TestCheckContextRepoLayout(t *testing.T) {
	repo := func(repoURL string, paths ...string) ContextRepo {
		return ContextRepo{RepoURL: repoURL, Paths: paths}
	}
	tests := []struct {
		name  string
		repos []ContextRepo
		want  *ContextRepoConflict
	}{
		{name: "separate repositories", repos: []ContextRepo{
			repo("https://git.example.com/acme/lib", "docs"),
			repo("https://git.example.com/acme/libx", "docs"),
		}},
		{name: "nested repositories with separate paths", repos: []ContextRepo{
			repo("https://git.example.com/acme/lib", "sub/api", "docs"),
			repo("https://git.example.com/acme/lib/sub", "docs/"),
		}},
		{name: "same directory", repos: []ContextRepo{
			repo("https://git.example.com/acme/lib.git", "docs"),
			repo("https://git.example.com/acme/lib/", "api"),
		}, want: &ContextRepoConflict{Index: 1, Other: 0, SameDir: true}},
		{name: "same directory through empty and dot segments", repos: []ContextRepo{
			repo("https://git.example.com/acme/lib", "docs"),
			repo("https://git.example.com/acme//./lib/.git", "api"),
		}, want: &ContextRepoConflict{Index: 1, Other: 0, SameDir: true}},
		{name: "outer path contains the inner repository's path", repos: []ContextRepo{
			repo("https://git.example.com/acme/lib", "docs", "sub"),
			repo("https://git.example.com/acme/lib/sub", "docs"),
		}, want: &ContextRepoConflict{Index: 1, Other: 0}},
		{name: "inner repository's path contains the outer path", repos: []ContextRepo{
			repo("https://git.example.com/acme/lib/sub", "docs/"),
			repo("https://git.example.com/acme/lib", "sub/docs/guide.md"),
		}, want: &ContextRepoConflict{Index: 1, Other: 0}},
		{name: "same path", repos: []ContextRepo{
			repo("https://git.example.com/acme/lib", "sub/docs"),
			repo("https://git.example.com/acme/lib/sub", "docs"),
		}, want: &ContextRepoConflict{Index: 1, Other: 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckContextRepoLayout(tt.repos)

			if tt.want == nil {
				assert.NoError(t, err)
				return
			}
			var conflict *ContextRepoConflict
			require.ErrorAs(t, err, &conflict)
			assert.Equal(t, tt.want, conflict)
		})
	}
}

func TestCheckContextRepoLayoutRefusesAURLItCannotPlace(t *testing.T) {
	err := CheckContextRepoLayout([]ContextRepo{{RepoURL: "ssh://git.example.com/acme/lib", Paths: []string{"docs"}}})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "context repository 0")
}

func TestReadOnlyInstructionsListContextRepos(t *testing.T) {
	task := Task{
		RepoURL:       "https://git.example.com/acme/app",
		ExecutionMode: ModeReadOnly,
		ContextRepos: []ContextRepo{
			{RepoURL: "https://git.example.com/acme/lib.git", Ref: "main", Paths: []string{"docs", "api/schema.proto"}},
			{RepoURL: "https://git.example.com/acme/consumer", Paths: []string{"internal/client"}},
		},
	}

	got := ReadOnlyInstructions(task)

	assert.Contains(t, got, "read-only, for reference")
	assert.Contains(t, got, "- `/context/git.example.com/acme/lib`: https://git.example.com/acme/lib.git at `main`, only `docs`, `api/schema.proto`\n")
	assert.Contains(t, got, "- `/context/git.example.com/acme/consumer`: https://git.example.com/acme/consumer at the default branch, only `internal/client`\n")
	assert.Less(t, strings.Index(got, "/context/git.example.com/acme/consumer"), strings.Index(got, "give your result"),
		"the context repositories come before the closing instruction")
}

func TestReadOnlyInstructionsWithoutContextReposMentionNone(t *testing.T) {
	got := ReadOnlyInstructions(Task{RepoURL: "https://git.example.com/acme/app", ExecutionMode: ModeReadOnly})

	assert.NotContains(t, got, "/context")
}
