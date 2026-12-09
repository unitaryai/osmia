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
			name: "read_only with a full SHA-1 commit ID",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "3f2a9c1e0b7d4a6f8e2c5b9d1a3f7e6c4b8d2a0f"},
			want: ModeReadOnly,
		},
		{
			name: "read_only with a full SHA-256 commit ID",
			task: Task{
				RepoURL:       repoURL,
				ExecutionMode: ModeReadOnly,
				CheckoutRef:   "3f2a9c1e0b7d4a6f8e2c5b9d1a3f7e6c4b8d2a0f3f2a9c1e0b7d4a6f8e2c5b9d",
			},
			want: ModeReadOnly,
		},
		{
			name: "read_only with a branch starting with an underscore",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "_feature"},
			want: ModeReadOnly,
		},
		{
			name: "read_only with a branch containing a plus",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "release/v1.0+build"},
			want: ModeReadOnly,
		},
		{
			name: "read_only with a short hex branch name",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "beef"},
			want: ModeReadOnly,
		},
		{
			name: "read_only rejects an abbreviated commit ID",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "3f2a9c1e"},
			wantErr: `checkout ref "3f2a9c1e" looks like an abbreviated commit ID; use the full ` +
				`40- or 64-character object ID, or refs/heads/3f2a9c1e for a branch of that name`,
		},
		{
			name: "read_only rejects a bare branch name that looks like an abbreviated commit ID",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "deadbeef"},
			wantErr: `checkout ref "deadbeef" looks like an abbreviated commit ID; use the full ` +
				`40- or 64-character object ID, or refs/heads/deadbeef for a branch of that name`,
		},
		{
			name: "read_only with a hex-looking branch given as a full ref",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "refs/heads/deadbeef"},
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
			name:    "read_only rejects a ref starting with the refspec force marker",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "+feature"},
			wantErr: `checkout ref "+feature" is not a plain git ref`,
		},
		{
			name:    "read_only rejects a full ref starting with the refspec force marker",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "+refs/heads/x"},
			wantErr: `checkout ref "+refs/heads/x" is not a plain git ref`,
		},
		{
			name: "read_only with a branch starting with a plus given as a full ref",
			task: Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "refs/heads/+feature"},
			want: ModeReadOnly,
		},
		{
			name:    "read_only rejects a ref containing a range",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "main..feature"},
			wantErr: `checkout ref "main..feature" is not a plain git ref`,
		},
		{
			name:    "read_only rejects a component starting with a dot",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "feature/.hidden"},
			wantErr: `checkout ref "feature/.hidden" is not a plain git ref`,
		},
		{
			name:    "read_only rejects a component ending in .lock",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "feature.lock"},
			wantErr: `checkout ref "feature.lock" is not a plain git ref`,
		},
		{
			name:    "read_only rejects an empty component",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "feature//x"},
			wantErr: `checkout ref "feature//x" is not a plain git ref`,
		},
		{
			name:    "read_only rejects a trailing slash",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "feature/"},
			wantErr: `checkout ref "feature/" is not a plain git ref`,
		},
		{
			name:    "read_only rejects a trailing dot",
			task:    Task{RepoURL: repoURL, ExecutionMode: ModeReadOnly, CheckoutRef: "feature."},
			wantErr: `checkout ref "feature." is not a plain git ref`,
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
	assert.Contains(t, got, "https://gitlab.com/org/repo is already checked out at /workspace/repo, at `refs/merge-requests/12/head`")
	assert.Contains(t, got, "their absence is not a finding")
	assert.Contains(t, got, "give your result as your final response")
	assert.NotContains(t, got, "git clone", "the checkout is done before the agent starts")
	assert.NotContains(t, got, "git fetch")
}

func TestReadOnlyInstructionsWithBaseRefPointAtTheReviewDiff(t *testing.T) {
	task := Task{
		RepoURL:       "https://gitlab.com/org/repo",
		ExecutionMode: ModeReadOnly,
		CheckoutRef:   "refs/merge-requests/12/head",
		BaseRef:       "0123456789abcdef0123456789abcdef01234567",
	}

	got := ReadOnlyInstructions(task)

	assert.Contains(t, got, "from commit `0123456789abcdef0123456789abcdef01234567`")
	assert.Contains(t, got, "/workspace/review.diff")
	assert.NotContains(t, ReadOnlyInstructions(Task{RepoURL: task.RepoURL, ExecutionMode: ModeReadOnly}), "review.diff",
		"without a base commit there is no diff to point at")
}

func TestResolveExecutionModeChecksTheBaseRef(t *testing.T) {
	tests := []struct {
		baseRef string
		wantErr bool
	}{
		{baseRef: ""},
		{baseRef: "0123456789abcdef0123456789abcdef01234567"},
		{baseRef: "main", wantErr: true},
		{baseRef: "0123456", wantErr: true},
		{baseRef: "-0123456789abcdef0123456789abcdef0123456", wantErr: true},
		{baseRef: "0123456789ABCDEF0123456789ABCDEF01234567", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.baseRef, func(t *testing.T) {
			task := Task{RepoURL: "https://gitlab.com/org/repo", ExecutionMode: ModeReadOnly, BaseRef: tt.baseRef}

			_, err := task.ResolveExecutionMode()

			assert.Equal(t, tt.wantErr, err != nil)
		})
	}
}

func TestReadOnlyInstructionsWithoutCheckoutRef(t *testing.T) {
	task := Task{RepoURL: "https://gitlab.com/org/repo", ExecutionMode: ModeReadOnly}

	got := ReadOnlyInstructions(task)

	assert.Contains(t, got, "already checked out at /workspace/repo, at its default branch")
	assert.NotContains(t, got, "git fetch")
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
