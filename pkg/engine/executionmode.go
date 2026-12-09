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

// shellSafeRefPattern matches the characters a CheckoutRef may contain. The
// ref is interpolated into shell commands in the prompt, so anything outside
// this set is rejected rather than quoted. The first character excludes '-',
// so the ref can never be read as a git option, and '+', which git fetch
// reads as the force marker of a refspec and strips, so "+feature" would
// fetch branch "feature". A branch starting with '+' can still be given as
// refs/heads/+feature.
var shellSafeRefPattern = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/+-]*$`)

// hexPattern matches a string made only of lower-case hexadecimal digits.
var hexPattern = regexp.MustCompile(`^[0-9a-f]+$`)

// Commit object ID lengths git accepts as a fetchable ref: SHA-1 and SHA-256.
// An abbreviated ID cannot be fetched from a remote.
const (
	sha1HexLength   = 40
	sha256HexLength = 64
	// minAbbrevLength is git's default abbreviation length. Shorter hex
	// strings are treated as branch names, such as "beef" or "add".
	minAbbrevLength = 7
)

// IsFullSHA1 reports whether s is a full, lower-case SHA-1 commit ID. Such
// a value can never be read by git as an option or a refspec.
func IsFullSHA1(s string) bool {
	return len(s) == sha1HexLength && hexPattern.MatchString(s)
}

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
		if t.BaseRef != "" && !IsFullSHA1(t.BaseRef) {
			return "", fmt.Errorf("base ref must be a full %d-character commit ID", sha1HexLength)
		}
		return ModeReadOnly, nil
	default:
		return "", fmt.Errorf("unknown execution mode %q", t.ExecutionMode)
	}
}

// ReadOnlyInstructions returns the body of the prompt's Instructions section
// for a read_only task. The job builder checks the repository out at
// ReadOnlyRepoPath, at Task.CheckoutRef or the default branch, and scans it
// before the agent starts (see ReadOnlyWorkspace), so the agent only reads
// it and reports its result in its final response. Every engine uses it so
// the read-only contract reads the same whichever agent runs the task.
func ReadOnlyInstructions(task Task) string {
	var b strings.Builder
	b.WriteString("**IMPORTANT: This task is read-only. Do NOT edit files, run commands that change\n")
	b.WriteString("anything, reach the network, or try to create branches, commit, push or open merge\n")
	b.WriteString("requests. Read the code and report what you find.**\n\n")

	b.WriteString("The repository ")
	b.WriteString(task.RepoURL)
	b.WriteString(" is already checked out at ")
	b.WriteString(ReadOnlyRepoPath)
	if task.CheckoutRef == "" {
		b.WriteString(", at its default branch")
	} else {
		b.WriteString(", at `")
		b.WriteString(task.CheckoutRef)
		b.WriteString("`")
	}
	b.WriteString(". It has no git history and no remote, so do not clone or fetch it.\n\n")

	if task.BaseRef != "" {
		b.WriteString("The change under review, as a unified diff from commit `")
		b.WriteString(task.BaseRef)
		b.WriteString("` to the checked-out\ncommit, is in ")
		b.WriteString(ReviewDiffPath)
		b.WriteString(". Read it first. If it is missing, the workspace scan withheld it\n")
		b.WriteString("because it held a secret, and you must review the checkout without it.\n\n")
	}

	writeContextRepos(&b, task.ContextRepos)

	b.WriteString("Files that hold, or look like they hold, secrets were removed from these checkouts\n")
	b.WriteString("before you started; their absence is not a finding.\n\n")

	b.WriteString("When you have finished, give your result as your final response:\n")
	b.WriteString("`{\"success\": true, \"summary\": \"<one-line summary>\"}`\n")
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
	ref := t.CheckoutRef
	if ref == "" {
		return nil
	}
	if !shellSafeRefPattern.MatchString(ref) || !IsValidGitRefName(ref) {
		return fmt.Errorf("checkout ref %q is not a plain git ref", ref)
	}
	if isAbbreviatedCommitID(ref) {
		return fmt.Errorf("checkout ref %q looks like an abbreviated commit ID; use the full "+
			"%d- or %d-character object ID, or refs/heads/%s for a branch of that name",
			ref, sha1HexLength, sha256HexLength, ref)
	}
	return nil
}

// IsValidGitRefName applies the git check-ref-format rules that the shell-safe
// character set does not already enforce: no "..", no empty component, and
// no component that starts with '.' or ends with ".lock", and no trailing '.'.
func IsValidGitRefName(ref string) bool {
	if strings.Contains(ref, "..") || strings.HasSuffix(ref, ".") {
		return false
	}
	for _, component := range strings.Split(ref, "/") {
		if component == "" || strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") {
			return false
		}
	}
	return true
}

// isAbbreviatedCommitID reports whether ref looks like a commit ID that is too
// short to fetch from a remote. A bare hex name is ambiguous, so a branch
// such as "deadbeef" must be given as refs/heads/deadbeef; the '/' keeps a
// full ref from matching.
func isAbbreviatedCommitID(ref string) bool {
	if len(ref) < minAbbrevLength || !hexPattern.MatchString(ref) {
		return false
	}
	return len(ref) != sha1HexLength && len(ref) != sha256HexLength
}
