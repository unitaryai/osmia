package engine_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/aider"
	"github.com/unitaryai/osmia/pkg/engine/claudecode"
	"github.com/unitaryai/osmia/pkg/engine/cline"
	"github.com/unitaryai/osmia/pkg/engine/codex"
	"github.com/unitaryai/osmia/pkg/engine/opencode"
)

// gitWriteSteps are the instructions that would make an agent branch,
// commit, push, or open a merge request. A read_only prompt must contain
// none of them.
var gitWriteSteps = []string{
	"Create a branch",
	"MUST open a merge request",
	"Open a merge request",
	"gh pr create",
	"git add -A",
	"git checkout -b",
	"git commit",
	"git push",
	"glab mr create",
	"stage and commit changes locally",
}

// builtInEngines returns every engine shipped in pkg/engine, so the
// read-only contract is checked for each of them rather than only for
// Claude Code.
func builtInEngines() []engine.ExecutionEngine {
	return []engine.ExecutionEngine{
		aider.New(),
		claudecode.New(),
		cline.New(),
		codex.New(),
		opencode.New(),
	}
}

func reviewTask() engine.Task {
	return engine.Task{
		ID:            "task-review-1",
		TicketID:      "MR-12",
		Title:         "Review merge request !12",
		Description:   "Review the change for correctness bugs.",
		RepoURL:       "https://gitlab.com/org/repo",
		BranchPrefix:  "sc-",
		ExecutionMode: engine.ModeReadOnly,
		CheckoutRef:   "refs/merge-requests/12/head",
	}
}

func TestReadOnlyPromptHasNoGitWriteSteps(t *testing.T) {
	for _, eng := range builtInEngines() {
		t.Run(eng.Name(), func(t *testing.T) {
			prompt, err := eng.BuildPrompt(reviewTask())
			require.NoError(t, err)

			assertNoGitWriteSteps(t, prompt)
			assert.Contains(t, prompt, "This task is read-only")
			assert.Contains(t, prompt, "already checked out at /workspace/repo, at `"+reviewTask().CheckoutRef+"`")
			assertNoCloneOrFetch(t, prompt)
		})
	}
}

func TestShadowReadOnlyPromptKeepsBothRestrictions(t *testing.T) {
	task := reviewTask()
	task.Shadow = true
	for _, eng := range builtInEngines() {
		t.Run(eng.Name(), func(t *testing.T) {
			prompt, err := eng.BuildPrompt(task)
			require.NoError(t, err)

			assertNoGitWriteSteps(t, prompt)
			assert.Contains(t, prompt, "/dev/termination-log")
			assert.Contains(t, prompt, "This task is read-only")
			assertNoCloneOrFetch(t, prompt)
		})
	}
}

func TestReadOnlyExecutionSpecHasNoGitWriteSteps(t *testing.T) {
	for _, eng := range builtInEngines() {
		t.Run(eng.Name(), func(t *testing.T) {
			spec, err := eng.BuildExecutionSpec(reviewTask(), engine.EngineConfig{})
			require.NoError(t, err)

			for _, arg := range commandWithoutDenyList(spec.Command) {
				assertNoGitWriteSteps(t, arg)
			}
			assert.Equal(t, "read_only", spec.Env[engine.ExecutionModeEnvVar])
		})
	}
}

func TestReadOnlyEnvCannotBeOverriddenByConfig(t *testing.T) {
	cfg := engine.EngineConfig{Env: map[string]string{engine.ExecutionModeEnvVar: "clone_push_mr"}}

	for _, eng := range builtInEngines() {
		t.Run(eng.Name(), func(t *testing.T) {
			spec, err := eng.BuildExecutionSpec(reviewTask(), cfg)
			require.NoError(t, err)

			assert.Equal(t, "read_only", spec.Env[engine.ExecutionModeEnvVar])
		})
	}
}

func TestInvalidExecutionModeIsRejected(t *testing.T) {
	task := reviewTask()
	task.ExecutionMode = "review"

	for _, eng := range builtInEngines() {
		t.Run(eng.Name(), func(t *testing.T) {
			_, err := eng.BuildExecutionSpec(task, engine.EngineConfig{})

			require.ErrorContains(t, err, `unknown execution mode "review"`)
		})
	}
}

// TestUnsetModeMatchesExplicitInferredMode pins that naming the inferred
// mode explicitly produces the same prompt as leaving it unset, so existing
// callers, which never set ExecutionMode, see no change.
func TestUnsetModeMatchesExplicitInferredMode(t *testing.T) {
	tests := []struct {
		name string
		task engine.Task
		mode engine.ExecutionMode
	}{
		{
			name: "repository task is clone_push_mr",
			task: engine.Task{ID: "t-1", TicketID: "T-1", Title: "Fix bug", RepoURL: "https://github.com/org/repo"},
			mode: engine.ModeClonePushMR,
		},
		{
			name: "workspace-only task is api_read",
			task: engine.Task{ID: "t-2", TicketID: "T-2", Title: "Triage incident"},
			mode: engine.ModeAPIRead,
		},
	}

	for _, eng := range builtInEngines() {
		for _, tt := range tests {
			t.Run(eng.Name()+"/"+tt.name, func(t *testing.T) {
				explicit := tt.task
				explicit.ExecutionMode = tt.mode

				inferred, err := eng.BuildPrompt(tt.task)
				require.NoError(t, err)
				named, err := eng.BuildPrompt(explicit)
				require.NoError(t, err)

				assert.Equal(t, inferred, named)
			})
		}
	}
}

// commandWithoutDenyList drops the value of --disallowedTools, which names
// the git write commands precisely in order to deny them.
func commandWithoutDenyList(command []string) []string {
	var kept []string
	for i := 0; i < len(command); i++ {
		if command[i] == "--disallowedTools" {
			i++
			continue
		}
		kept = append(kept, command[i])
	}
	return kept
}

func assertNoGitWriteSteps(t *testing.T, text string) {
	t.Helper()
	for _, step := range gitWriteSteps {
		assert.False(t, strings.Contains(text, step), "read_only output contains git write step %q", step)
	}
}

// assertNoCloneOrFetch checks that a read_only prompt never asks the agent
// to reach the remote: the repository is checked out for it, and its tools
// cannot fetch.
func assertNoCloneOrFetch(t *testing.T, prompt string) {
	t.Helper()
	for _, step := range []string{"git clone", "git fetch", "git-credentials", "GITLAB_TOKEN", "GITHUB_TOKEN"} {
		assert.NotContains(t, prompt, step)
	}
}
