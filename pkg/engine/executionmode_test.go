package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutionModeConstants(t *testing.T) {
	tests := []struct {
		mode ExecutionMode
		want string
	}{
		{mode: ModeClonePushMR, want: "clone_push_mr"},
		{mode: ModeReadOnly, want: "read_only"},
		{mode: ModeAPIRead, want: "api_read"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, string(tt.mode))
		})
	}
}

func TestResolveExecutionMode(t *testing.T) {
	const repoURL = "https://gitlab.com/org/repo"

	tests := []struct {
		name    string
		task    Task
		want    ExecutionMode
		wantErr string
	}{
		{
			name: "unset mode with a repository infers clone_push_mr",
			task: Task{RepoURL: repoURL},
			want: ModeClonePushMR,
		},
		{
			name: "unset mode without a repository infers api_read",
			task: Task{},
			want: ModeAPIRead,
		},
		{
			name: "explicit clone_push_mr",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeClonePushMR},
			want: ModeClonePushMR,
		},
		{
			name: "explicit api_read ignores the repository",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeAPIRead},
			want: ModeAPIRead,
		},
		{
			name: "read_only without a ref",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly},
			want: ModeReadOnly,
		},
		{
			name: "read_only with a merge request ref",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "refs/merge-requests/12/head"},
			want: ModeReadOnly,
		},
		{
			name: "read_only with a commit SHA",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "3f2a9c1e"},
			want: ModeReadOnly,
		},
		{
			name:    "read_only requires a repository",
			task:    Task{ExecutionMode: ModeReadOnly},
			wantErr: `execution mode "read_only" requires a repository URL`,
		},
		{
			name:    "clone_push_mr requires a repository",
			task:    Task{ExecutionMode: ModeClonePushMR},
			wantErr: `execution mode "clone_push_mr" requires a repository URL`,
		},
		{
			name:    "read_only rejects a ref carrying shell syntax",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "main; git push"},
			wantErr: `checkout ref "main; git push" is not a plain git ref`,
		},
		{
			name:    "read_only rejects a ref that looks like an option",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "--upload-pack=evil"},
			wantErr: `checkout ref "--upload-pack=evil" is not a plain git ref`,
		},
		{
			name:    "read_only rejects a ref containing a range",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "main..feature"},
			wantErr: `checkout ref "main..feature" is not a plain git ref`,
		},
		{
			name:    "unknown mode fails loudly",
			task:    Task{RepoURL: repoURL, ExecutionMode: "review"},
			wantErr: `unknown execution mode "review"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.task.ResolveExecutionMode()
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReadOnlyInstructionsWithCheckoutRef(t *testing.T) {
	task := Task{
		RepoURL:       "https://gitlab.com/org/repo",
		ExecutionMode: ModeReadOnly,
		CheckoutRef:   "refs/merge-requests/12/head",
	}

	got := ReadOnlyInstructions(task)

	assert.Contains(t, got, "This task is read-only")
	assert.Contains(t, got, "git clone --depth=50 https://gitlab.com/org/repo /workspace/repo")
	assert.Contains(t, got, "3. Check out `refs/merge-requests/12/head` without creating a branch")
	assert.Contains(t, got, "git fetch --depth=50 origin refs/merge-requests/12/head")
	assert.Contains(t, got, "git checkout --detach FETCH_HEAD")
	assert.Contains(t, got, "4. When you have finished, write /workspace/result.json")
}

func TestReadOnlyInstructionsWithoutCheckoutRef(t *testing.T) {
	task := Task{RepoURL: "https://gitlab.com/org/repo", ExecutionMode: ModeReadOnly}

	got := ReadOnlyInstructions(task)

	assert.NotContains(t, got, "git fetch")
	assert.Contains(t, got, "3. When you have finished, write /workspace/result.json")
}

func TestGitGuardRail(t *testing.T) {
	tests := []struct {
		mode ExecutionMode
		want string
	}{
		{mode: ModeClonePushMR, want: "- Do NOT push commits directly; stage and commit changes locally only\n"},
		{mode: ModeAPIRead, want: "- Do NOT push commits directly; stage and commit changes locally only\n"},
		{mode: ModeReadOnly, want: "- Do NOT create branches, commit, push, or open merge requests; the repository is read-only\n"},
	}

	for _, tt := range tests {
		t.Run(string(tt.mode), func(t *testing.T) {
			assert.Equal(t, tt.want, GitGuardRail(tt.mode))
		})
	}
}
