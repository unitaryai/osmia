package engine

import (
	"fmt"
	"regexp"
	"strings"
)

// ExecutionMode names the shape of a task's execution: whether the agent
// clones a repository and opens a merge request, inspects a repository
// without writing to it, or only calls SCM/ticketing APIs. See section 5 of
// docs/designs/use-case-abstraction.md for the taxonomy.
type ExecutionMode string

const (
	// ModeClonePushMR clones a repository, branches, commits, pushes, and
	// opens a merge request. This is the ticketing default.
	ModeClonePushMR ExecutionMode = "clone_push_mr"
	// ModeReadOnly checks out a repository read-only: the agent inspects
	// it but never branches, commits, pushes, or opens a merge request.
	ModeReadOnly ExecutionMode = "read_only"
	// ModeAPIRead has no repository checkout: the agent works in
	// /workspace and only calls SCM/ticketing APIs. This is incident
	// triage's mode.
	ModeAPIRead ExecutionMode = "api_read"
)

// ExecutionModeEnvVar is the agent container environment variable that
// carries a task's explicitly chosen execution mode, so that in-pod tooling
// can enforce it.
const ExecutionModeEnvVar = "OSMIA_EXECUTION_MODE"

// GitCredentialCommands is the shell, indented for a numbered prompt step,
// that stores SCM tokens from the agent's environment as git credentials so
// the agent can clone private repositories.
const GitCredentialCommands = "   # Configure git credentials from SCM token env vars\n" +
	"   if [ -n \"${GITLAB_TOKEN:-}\" ]; then\n" +
	"     git config --global credential.helper store\n" +
	"     echo \"https://oauth2:${GITLAB_TOKEN}@gitlab.com\" >> ~/.git-credentials\n" +
	"   fi\n" +
	"   if [ -n \"${GITHUB_TOKEN:-}\" ]; then\n" +
	"     git config --global credential.helper store\n" +
	"     echo \"https://x-access-token:${GITHUB_TOKEN}@github.com\" >> ~/.git-credentials\n" +
	"   fi\n"

// checkoutRefPattern matches the git refs a read-only task may check out:
// branch names, full refs such as refs/merge-requests/12/head, and commit
// SHAs. The ref is interpolated into shell commands in the prompt, so
// anything outside this set is rejected rather than quoted.
var checkoutRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// ResolveExecutionMode returns the mode an engine should run the task in,
// or an error when the task does not fit that mode. An explicit
// Task.ExecutionMode wins; when it is unset the mode is inferred from
// RepoURL exactly as engines did before execution modes existed: no
// repository means api_read, a repository means clone_push_mr.
func (t Task) ResolveExecutionMode() (ExecutionMode, error) {
	switch t.ExecutionMode {
	case "":
		return t.inferredExecutionMode(), nil
	case ModeAPIRead:
		return ModeAPIRead, nil
	case ModeClonePushMR:
		if err := t.requireRepoURL(); err != nil {
			return "", err
		}
		return ModeClonePushMR, nil
	case ModeReadOnly:
		if err := t.requireRepoURL(); err != nil {
			return "", err
		}
		if err := t.validateCheckoutRef(); err != nil {
			return "", err
		}
		return ModeReadOnly, nil
	default:
		return "", fmt.Errorf("unknown execution mode %q", t.ExecutionMode)
	}
}

// ReadOnlyInstructions returns the body of the prompt's Instructions section
// for a read_only task: the agent clones the repository, checks out
// Task.CheckoutRef without creating a branch, and reports through
// result.json without branching, committing, pushing, or opening a merge
// request. Every engine uses it so the read-only contract reads the same
// whichever agent runs the task.
func ReadOnlyInstructions(task Task) string {
	var b strings.Builder
	b.WriteString("**IMPORTANT: This task is read-only. Do NOT create branches, commit, push,\n")
	b.WriteString("or open merge requests, and do not edit files in the repository. Report what\n")
	b.WriteString("you find in /workspace/result.json instead.**\n\n")

	b.WriteString("1. Configure git credentials so you can read the repository:\n")
	b.WriteString("   ```\n")
	b.WriteString(GitCredentialCommands)
	b.WriteString("   ```\n\n")

	b.WriteString("2. Clone the repository to /workspace/repo, unless a previous session already did:\n")
	b.WriteString("   ```\n")
	b.WriteString("   [ -d /workspace/repo/.git ] || git clone --depth=50 ")
	b.WriteString(task.RepoURL)
	b.WriteString(" /workspace/repo\n")
	b.WriteString("   ```\n\n")

	step := 3
	if task.CheckoutRef != "" {
		writeDetachedCheckoutStep(&b, task.CheckoutRef, step)
		step++
	}

	fmt.Fprintf(&b, "%d. When you have finished, write /workspace/result.json containing:\n", step)
	b.WriteString("   `{\"success\": true, \"summary\": \"<one-line summary>\"}`\n")
	return b.String()
}

// GitGuardRail returns the guard-rail line, for engines that embed guard
// rails in the prompt, that limits what the agent may do with git in the
// given mode.
func GitGuardRail(mode ExecutionMode) string {
	if mode == ModeReadOnly {
		return "- Do NOT create branches, commit, push, or open merge requests; the repository is read-only\n"
	}
	return "- Do NOT push commits directly; stage and commit changes locally only\n"
}

func (t Task) inferredExecutionMode() ExecutionMode {
	if t.RepoURL == "" {
		return ModeAPIRead
	}
	return ModeClonePushMR
}

func (t Task) requireRepoURL() error {
	if t.RepoURL == "" {
		return fmt.Errorf("execution mode %q requires a repository URL", t.ExecutionMode)
	}
	return nil
}

func (t Task) validateCheckoutRef() error {
	if t.CheckoutRef == "" {
		return nil
	}
	if !checkoutRefPattern.MatchString(t.CheckoutRef) || strings.Contains(t.CheckoutRef, "..") {
		return fmt.Errorf("checkout ref %q is not a plain git ref", t.CheckoutRef)
	}
	return nil
}

func writeDetachedCheckoutStep(b *strings.Builder, ref string, step int) {
	fmt.Fprintf(b, "%d. Check out `%s` without creating a branch:\n", step, ref)
	b.WriteString("   ```\n")
	b.WriteString("   cd /workspace/repo\n")
	b.WriteString("   git fetch --depth=50 origin ")
	b.WriteString(ref)
	b.WriteString("\n")
	b.WriteString("   git checkout --detach FETCH_HEAD\n")
	b.WriteString("   ```\n\n")
}
