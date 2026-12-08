package engine

import (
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
	} {
		t.Run(repoURL, func(t *testing.T) {
			_, err := ContextRepoDir(repoURL)

			assert.Error(t, err)
		})
	}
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
	assert.Contains(t, got, "4. When you have finished, write /workspace/result.json", "the steps keep their numbers")
}

func TestReadOnlyInstructionsWithoutContextReposMentionNone(t *testing.T) {
	got := ReadOnlyInstructions(Task{RepoURL: "https://git.example.com/acme/app", ExecutionMode: ModeReadOnly})

	assert.NotContains(t, got, "/context")
}
