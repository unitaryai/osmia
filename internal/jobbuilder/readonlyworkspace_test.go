package jobbuilder

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/unitaryai/osmia/internal/workspacescan"
	"github.com/unitaryai/osmia/pkg/engine"
)

const (
	checkoutTokenSecret = "scm-token"
	scanImage           = "ghcr.io/gitleaks/gitleaks:v8.30.0"
)

// readOnlyWorkspaceSpec returns a spec with context repositories and a
// read-only workspace checked out with a token.
func readOnlyWorkspaceSpec() *engine.ExecutionSpec {
	spec := contextReposSpec()
	spec.Workspace = &engine.ReadOnlyWorkspace{
		RepoURL:   "https://git.example.com/acme/app.git",
		Ref:       "feature/x",
		Image:     scanImage,
		Token:     &engine.SecretKeyRef{SecretName: checkoutTokenSecret, Key: "token"},
		TokenHost: "git.example.com",
		Username:  "oauth2",
	}
	return spec
}

func initContainer(t *testing.T, pod corev1.PodSpec, name string) corev1.Container {
	t.Helper()
	for _, c := range pod.InitContainers {
		if c.Name == name {
			return c
		}
	}
	require.Failf(t, "missing init container", "no init container %q", name)
	return corev1.Container{}
}

func TestBuildChecksOutAndScansTheWorkspaceAfterTheContextClones(t *testing.T) {
	pod := buildPod(t, readOnlyWorkspaceSpec())

	var names []string
	for _, c := range pod.InitContainers {
		names = append(names, c.Name)
	}
	assert.Equal(t, []string{
		contextCloneContainerPrefix + "0", contextCloneContainerPrefix + "1",
		checkoutContainerName, workspacescan.ContainerName,
	}, names, "the scan runs last, over everything the agent will see")

	checkout := initContainer(t, pod, checkoutContainerName)
	assert.Equal(t, []string{
		"/bin/sh", "-c", contextCloneScript, checkoutContainerName,
		"https://git.example.com/acme/app.git", "feature/x", engine.ReadOnlyRepoPath, checkoutAllPaths,
	}, checkout.Command)

	scan := initContainer(t, pod, workspacescan.ContainerName)
	assert.Equal(t, workspacescan.Command(agentWorkspacePath, ContextReposMountPath), scan.Command)
	assert.Equal(t, corev1.TerminationMessageReadFile, scan.TerminationMessagePolicy)
	assert.Contains(t, scan.VolumeMounts, corev1.VolumeMount{Name: contextReposVolumeName, MountPath: ContextReposMountPath},
		"the scan deletes what it withholds, so it mounts the context repositories writable")
	assert.Equal(t, restrictedSecurityContext(), scan.SecurityContext)
	assert.Equal(t, restrictedSecurityContext(), checkout.SecurityContext)
}

func TestBuildGivesTheCheckoutTokenToTheCheckoutContainerOnly(t *testing.T) {
	pod := buildPod(t, readOnlyWorkspaceSpec())

	for _, c := range append(pod.InitContainers, pod.Containers...) {
		hasToken := false
		for _, e := range c.Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && e.ValueFrom.SecretKeyRef.Name == checkoutTokenSecret {
				hasToken = true
			}
		}
		assert.Equal(t, c.Name == checkoutContainerName, hasToken, "container %s", c.Name)
	}
	checkout := initContainer(t, pod, checkoutContainerName)
	assert.Contains(t, checkout.Env, corev1.EnvVar{Name: contextCloneHostEnv, Value: "git.example.com"})
	assert.Contains(t, checkout.Env, corev1.EnvVar{Name: contextCloneUsernameEnv, Value: "oauth2"})
}

func TestBuildScansOnlyTheWorkspaceWithoutContextRepos(t *testing.T) {
	spec := readOnlyWorkspaceSpec()
	spec.ContextRepos = nil

	pod := buildPod(t, spec)

	scan := initContainer(t, pod, workspacescan.ContainerName)
	assert.Equal(t, workspacescan.Command(agentWorkspacePath), scan.Command)
	for _, m := range scan.VolumeMounts {
		assert.NotEqual(t, ContextReposMountPath, m.MountPath)
	}
}

func TestBuildChecksOutIntoTheAgentsWorkspaceVolume(t *testing.T) {
	pod := buildPod(t, readOnlyWorkspaceSpec())

	assert.Contains(t, initContainer(t, pod, checkoutContainerName).VolumeMounts,
		corev1.VolumeMount{Name: "workspace", MountPath: agentWorkspacePath})
}

func TestAddReadOnlyWorkspaceMountsAWorkspaceVolumeWhenTheAgentHasNone(t *testing.T) {
	pod := agentPod()
	spec := readOnlyWorkspaceSpec()
	spec.ContextRepos = nil

	require.NoError(t, AddReadOnlyWorkspace(pod, spec))

	want := corev1.VolumeMount{Name: workspaceVolumeName, MountPath: agentWorkspacePath}
	assert.Contains(t, pod.Containers[0].VolumeMounts, want)
	assert.Contains(t, initContainer(t, *pod, checkoutContainerName).VolumeMounts, want)
}

func TestAddReadOnlyWorkspace(t *testing.T) {
	tests := []struct {
		name    string
		change  func(pod *corev1.PodSpec, ws *engine.ReadOnlyWorkspace)
		wantErr string
	}{
		{name: "accepts a pod with its own workspace volume", change: func(pod *corev1.PodSpec, _ *engine.ReadOnlyWorkspace) {
			pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "ws", MountPath: "/workspace/"})
		}},
		{
			name:    "refuses no repository",
			change:  func(_ *corev1.PodSpec, ws *engine.ReadOnlyWorkspace) { ws.RepoURL = "" },
			wantErr: "needs a repository URL and an image",
		},
		{
			name:    "refuses no image",
			change:  func(_ *corev1.PodSpec, ws *engine.ReadOnlyWorkspace) { ws.Image = "" },
			wantErr: "needs a repository URL and an image",
		},
		{
			name:    "refuses a token without a host",
			change:  func(_ *corev1.PodSpec, ws *engine.ReadOnlyWorkspace) { ws.TokenHost = "" },
			wantErr: "no host",
		},
		{
			name: "refuses a pod whose agent gets the token's Secret",
			change: func(pod *corev1.PodSpec, _ *engine.ReadOnlyWorkspace) {
				pod.Containers[0].EnvFrom = append(pod.Containers[0].EnvFrom, corev1.EnvFromSource{
					SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: checkoutTokenSecret}},
				})
			},
			wantErr: "the agent would also get it",
		},
		{
			name: "refuses a read-only workspace mount",
			change: func(pod *corev1.PodSpec, _ *engine.ReadOnlyWorkspace) {
				pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "ws", MountPath: "/workspace", ReadOnly: true})
			},
			wantErr: "whole, writable volume",
		},
		{
			name: "refuses a sub-path workspace mount",
			change: func(pod *corev1.PodSpec, _ *engine.ReadOnlyWorkspace) {
				pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "ws", MountPath: "/workspace", SubPath: "a"})
			},
			wantErr: "whole, writable volume",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := agentPod()
			spec := readOnlyWorkspaceSpec()
			spec.ContextRepos = nil
			tt.change(pod, spec.Workspace)

			err := AddReadOnlyWorkspace(pod, spec)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Contains(t, initContainer(t, *pod, checkoutContainerName).VolumeMounts,
				corev1.VolumeMount{Name: "ws", MountPath: agentWorkspacePath})
		})
	}
}

func TestAddReadOnlyWorkspaceDoesNothingWithoutAWorkspace(t *testing.T) {
	pod := agentPod()

	require.NoError(t, AddReadOnlyWorkspace(pod, validSpec()))

	assert.Empty(t, pod.InitContainers)
}

func TestDockerBuildRefusesAReadOnlyWorkspace(t *testing.T) {
	spec := readOnlyWorkspaceSpec()
	spec.ContextRepos = nil

	_, err := NewDockerBuilder("osmia-agents").Build("tr-1", "claude-code", spec)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only workspaces are not supported")
}

// TestCheckoutScriptLeavesNoGitMetadataOrSymlinks runs the checkout
// container's command against a local repository: the agent gets the whole
// tree at the ref, without git metadata, and a symlink, which could point at
// a secret outside the checkout, as a plain file holding its target.
func TestCheckoutScriptLeavesNoGitMetadataOrSymlinks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGitConfig(t)
	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "main.go"), "package main")
	writeFile(t, filepath.Join(src, "internal", "lib.go"), "package internal")
	require.NoError(t, os.Symlink("/var/run/secrets/kubernetes.io/serviceaccount/token", filepath.Join(src, "token")))
	runGit(t, src, "init", "-q", "-b", "main")
	runGit(t, src, "add", ".")
	runGit(t, src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "first")

	dest := filepath.Join(t.TempDir(), "repo")
	ws := &engine.ReadOnlyWorkspace{RepoURL: "file://" + src, Ref: "main", Image: scanImage}
	command := checkoutContainer(ws, workspaceVolumeName).Command
	command[len(command)-2] = dest
	cmd := gitTestCommand(t, command[0], command[1:]...)

	out, err := cmd.CombinedOutput()

	require.NoError(t, err, string(out))
	assertFileContent(t, filepath.Join(dest, "main.go"), "package main")
	assertFileContent(t, filepath.Join(dest, "internal", "lib.go"), "package internal")
	assert.NoDirExists(t, filepath.Join(dest, ".git"))
	info, err := os.Lstat(filepath.Join(dest, "token"))
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "a symlink is checked out as a plain file")
	assertFileContent(t, filepath.Join(dest, "token"), "/var/run/secrets/kubernetes.io/serviceaccount/token")
}

// TestCheckoutDiffScriptWritesTheReviewDiffWithoutSecretFiles runs the
// checkout container's command with a base commit against a local
// repository: the agent gets the checkout at the ref and the diff from the
// base, which leaves out files named like secret files.
func TestCheckoutDiffScriptWritesTheReviewDiffWithoutSecretFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGitConfig(t)
	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "main.go"), "package main\n")
	runGit(t, src, "init", "-q", "-b", "main")
	runGit(t, src, "add", ".")
	runGit(t, src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "base")
	base := gitOutput(t, src, "rev-parse", "HEAD")
	runGit(t, src, "checkout", "-q", "-b", "feature")
	writeFile(t, filepath.Join(src, "main.go"), "package main\n\nfunc main() {}\n")
	writeFile(t, filepath.Join(src, "web", ".env"), "DB_PASSWORD=hunter2\n")
	writeFile(t, filepath.Join(src, "certs", "server.pem"), "not a real key\n")
	writeFile(t, filepath.Join(src, ".gitattributes"), "*.go diff=evil\n")
	runGit(t, src, "add", ".")
	runGit(t, src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "change")

	root := t.TempDir()
	dest := filepath.Join(root, "repo")
	diffPath := filepath.Join(root, "review.diff")
	ws := &engine.ReadOnlyWorkspace{RepoURL: "file://" + src, Ref: "feature", BaseRef: base, Image: scanImage}
	command := checkoutCommand(ws)
	require.Equal(t, engine.ReadOnlyRepoPath, command[7])
	require.Equal(t, engine.ReviewDiffPath, command[8])
	command[7], command[8] = dest, diffPath
	cmd := gitTestCommand(t, command[0], command[1:]...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_PARAMETERS='diff.evil.command=false'")

	out, err := cmd.CombinedOutput()

	require.NoError(t, err, string(out))
	assertFileContent(t, filepath.Join(dest, "main.go"), "package main\n\nfunc main() {}\n")
	assert.NoDirExists(t, filepath.Join(dest, ".git"))
	diff, err := os.ReadFile(diffPath)
	require.NoError(t, err)
	assert.Contains(t, string(diff), "+func main() {}")
	assert.NotContains(t, string(diff), "hunter2", "a secret-named file is left out of the diff")
	assert.NotContains(t, string(diff), "not a real key")
}

func TestCheckoutCommand(t *testing.T) {
	const base = "0123456789abcdef0123456789abcdef01234567"
	plain := checkoutCommand(&engine.ReadOnlyWorkspace{RepoURL: "https://git.example.com/a", Ref: "main"})
	withBase := checkoutCommand(&engine.ReadOnlyWorkspace{RepoURL: "https://git.example.com/a", Ref: "main", BaseRef: base})

	assert.Equal(t, contextCloneScript, plain[2], "without a base commit, no diff is written")
	assert.NotContains(t, plain, engine.ReviewDiffPath)
	assert.Equal(t, checkoutDiffScript, withBase[2])
	assert.Equal(t, []string{"https://git.example.com/a", "main", base, engine.ReadOnlyRepoPath, engine.ReviewDiffPath},
		withBase[4:9])
	assert.Contains(t, withBase, ":(exclude,glob)**/.env")
}

func TestAddReadOnlyWorkspaceRefusesABaseRefThatIsNotACommitID(t *testing.T) {
	pod := agentPod()
	spec := readOnlyWorkspaceSpec()
	spec.ContextRepos = nil
	spec.Workspace.BaseRef = "--upload-pack=touch /tmp/x"

	err := AddReadOnlyWorkspace(pod, spec)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "full commit ID")
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := gitTestCommand(t, "git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}
