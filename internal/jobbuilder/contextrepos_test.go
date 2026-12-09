package jobbuilder

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/unitaryai/osmia/pkg/engine"
)

const contextTokenSecret = "context-clone-token"

// contextReposSpec returns a valid spec that asks for two context
// repositories, fetched with a token.
func contextReposSpec() *engine.ExecutionSpec {
	spec := validSpec()
	spec.ContextRepos = &engine.ContextRepoMounts{
		Repos: []engine.ContextRepo{
			{RepoURL: "https://git.example.com/acme/lib.git", Ref: "main", Paths: []string{"docs", "api/schema.proto"}},
			{RepoURL: "https://git.example.com/acme/consumer", Paths: []string{"internal/client/"}},
		},
		Token:     &engine.SecretKeyRef{SecretName: contextTokenSecret, Key: "token"},
		TokenHost: "git.example.com",
		Username:  "x-access-token",
	}
	return spec
}

func buildPod(t *testing.T, spec *engine.ExecutionSpec) corev1.PodSpec {
	t.Helper()
	job, err := NewJobBuilder("osmia-agents").Build("tr-1", "claude-code", spec)
	require.NoError(t, err)
	return job.Spec.Template.Spec
}

func TestBuildWithoutContextReposAddsNoInitContainersOrVolume(t *testing.T) {
	pod := buildPod(t, validSpec())

	assert.Empty(t, pod.InitContainers)
	for _, v := range pod.Volumes {
		assert.NotEqual(t, contextReposVolumeName, v.Name)
	}
}

func TestBuildMountsContextReposReadOnlyInTheAgentContainer(t *testing.T) {
	pod := buildPod(t, contextReposSpec())

	agent := pod.Containers[0]
	assert.Contains(t, agent.VolumeMounts, corev1.VolumeMount{
		Name:      contextReposVolumeName,
		MountPath: ContextReposMountPath,
		ReadOnly:  true,
	})
	assert.Contains(t, agent.Env, corev1.EnvVar{Name: ContextReposDirEnv, Value: ContextReposMountPath})

	var volume *corev1.Volume
	for i := range pod.Volumes {
		if pod.Volumes[i].Name == contextReposVolumeName {
			volume = &pod.Volumes[i]
		}
	}
	require.NotNil(t, volume, "the context repositories need a volume")
	require.NotNil(t, volume.EmptyDir, "the context volume is scratch space for this pod only")
	require.NotNil(t, volume.EmptyDir.SizeLimit)
}

func TestBuildFetchesEachContextRepoInAnInitContainer(t *testing.T) {
	pod := buildPod(t, contextReposSpec())

	require.Len(t, pod.InitContainers, 2)
	lib, consumer := pod.InitContainers[0], pod.InitContainers[1]

	assert.Equal(t, "context-clone-0", lib.Name)
	assert.Equal(t, "ghcr.io/osmia/agent:latest", lib.Image, "defaults to the agent's image")
	require.Greater(t, len(lib.Command), 4)
	assert.Equal(t, []string{"/bin/sh", "-c", contextCloneScript}, lib.Command[:3])
	assert.Equal(t, []string{
		"https://git.example.com/acme/lib.git", "main", "/context/git.example.com/acme/lib",
		"/docs", "/api/schema.proto",
	}, lib.Command[4:])
	assert.Equal(t, []string{
		"https://git.example.com/acme/consumer", "HEAD", "/context/git.example.com/acme/consumer",
		"/internal/client/",
	}, consumer.Command[4:], "no ref means the default branch")

	for _, c := range pod.InitContainers {
		assert.Contains(t, c.VolumeMounts, corev1.VolumeMount{
			Name:      contextReposVolumeName,
			MountPath: ContextReposMountPath,
		}, "the init container writes the volume")
	}
}

func TestBuildUsesTheConfiguredContextCloneImage(t *testing.T) {
	spec := contextReposSpec()
	spec.ContextRepos.Image = "git.example.com/tools/git:1"

	pod := buildPod(t, spec)

	for _, c := range pod.InitContainers {
		assert.Equal(t, "git.example.com/tools/git:1", c.Image)
	}
}

func TestBuildGivesTheCloneTokenToInitContainersOnly(t *testing.T) {
	pod := buildPod(t, contextReposSpec())

	for _, c := range pod.InitContainers {
		assert.Contains(t, c.Env, corev1.EnvVar{
			Name: contextCloneTokenEnv,
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: contextTokenSecret},
				Key:                  "token",
			}},
		})
		assert.Contains(t, c.Env, corev1.EnvVar{Name: contextCloneUsernameEnv, Value: "x-access-token"})
		assert.Contains(t, c.Env, corev1.EnvVar{Name: contextCloneHostEnv, Value: "git.example.com"})
	}

	require.Len(t, pod.Containers, 1)
	agent := pod.Containers[0]
	for _, env := range agent.Env {
		assert.NotEqual(t, contextCloneTokenEnv, env.Name)
		if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
			assert.NotEqual(t, contextTokenSecret, env.ValueFrom.SecretKeyRef.Name, "agent env %q carries the clone token", env.Name)
		}
	}
	for _, src := range agent.EnvFrom {
		if src.SecretRef != nil {
			assert.NotEqual(t, contextTokenSecret, src.SecretRef.Name, "the agent must not get the clone Secret")
		}
	}
	for _, v := range pod.Volumes {
		assert.Nil(t, v.Secret, "volume %q mounts a Secret", v.Name)
		assert.Nil(t, v.Projected, "volume %q projects a Secret", v.Name)
	}
}

// TestBuildGivesTheCloneTokenOnlyForReposOnTheTokenHost keeps the token
// away from a repository on any other host, such as one an over-broad
// allow-list pattern lets a task name.
func TestBuildGivesTheCloneTokenOnlyForReposOnTheTokenHost(t *testing.T) {
	spec := contextReposSpec()
	spec.ContextRepos.Repos = append(spec.ContextRepos.Repos,
		engine.ContextRepo{RepoURL: "https://other.example.org/acme/lib", Paths: []string{"docs"}},
		engine.ContextRepo{RepoURL: "https://git.example.com.other.example.org/acme/lib", Paths: []string{"docs"}},
		engine.ContextRepo{RepoURL: "https://GIT.example.com/acme/upper", Paths: []string{"docs"}},
	)

	pod := buildPod(t, spec)

	require.Len(t, pod.InitContainers, 5)
	for _, c := range pod.InitContainers[2:4] {
		for _, env := range c.Env {
			assert.Nil(t, env.ValueFrom, "%s: env %q", c.Name, env.Name)
			assert.NotContains(t, []string{contextCloneTokenEnv, contextCloneUsernameEnv, contextCloneHostEnv}, env.Name, c.Name)
		}
	}
	assert.Contains(t, envNames(pod.InitContainers[4]), contextCloneTokenEnv, "host names are compared without case")
}

func envNames(c corev1.Container) []string {
	names := make([]string, 0, len(c.Env))
	for _, env := range c.Env {
		names = append(names, env.Name)
	}
	return names
}

func TestBuildRefusesACloneTokenWithoutAHost(t *testing.T) {
	spec := contextReposSpec()
	spec.ContextRepos.TokenHost = ""

	_, err := NewJobBuilder("osmia-agents").Build("tr-1", "claude-code", spec)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no host")
}

func TestBuildFetchesContextReposWithoutATokenWhenNoneIsConfigured(t *testing.T) {
	spec := contextReposSpec()
	spec.ContextRepos.Token = nil

	pod := buildPod(t, spec)

	for _, c := range pod.InitContainers {
		for _, env := range c.Env {
			assert.NotEqual(t, contextCloneTokenEnv, env.Name)
			assert.Nil(t, env.ValueFrom)
		}
	}
}

func TestBuildGivesContextCloneContainersARestrictiveSecurityContext(t *testing.T) {
	pod := buildPod(t, contextReposSpec())

	for _, c := range pod.InitContainers {
		sc := c.SecurityContext
		require.NotNil(t, sc, c.Name)
		assert.True(t, *sc.RunAsNonRoot)
		assert.Equal(t, defaultRunAsUser, *sc.RunAsUser, "the same user as the agent, so it can read the files")
		assert.True(t, *sc.ReadOnlyRootFilesystem)
		assert.False(t, *sc.AllowPrivilegeEscalation)
		assert.Equal(t, []corev1.Capability{"ALL"}, sc.Capabilities.Drop)
		assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, sc.SeccompProfile.Type)
	}
}

func TestBuildGivesContextCloneContainersResourceRequestsAndLimits(t *testing.T) {
	pod := buildPod(t, contextReposSpec())

	clones := filterCloneContainers(pod.InitContainers)
	require.NotEmpty(t, clones)
	for _, c := range clones {
		for _, resource := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			assert.Contains(t, c.Resources.Requests, resource, "%s needs a %s request for a ResourceQuota", c.Name, resource)
			assert.Contains(t, c.Resources.Limits, resource, "%s needs a %s limit for a ResourceQuota", c.Name, resource)
		}
	}
}

func TestBuildRefusesContextReposWhenTheAgentAlsoGetsTheCloneSecret(t *testing.T) {
	tests := []struct {
		name   string
		change func(*engine.ExecutionSpec)
	}{
		{name: "through envFrom", change: func(s *engine.ExecutionSpec) {
			s.SecretEnv = map[string]string{"ANY": contextTokenSecret}
		}},
		{name: "through a secret key reference", change: func(s *engine.ExecutionSpec) {
			s.SecretKeyRefs = map[string]engine.SecretKeyRef{"GIT_TOKEN": {SecretName: contextTokenSecret, Key: "token"}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := contextReposSpec()
			tt.change(spec)

			_, err := NewJobBuilder("osmia-agents").Build("tr-1", "claude-code", spec)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "the agent would also get it")
		})
	}
}

// agentPod returns a pod spec as the builders make it, before context
// repositories are added.
func agentPod() *corev1.PodSpec {
	return &corev1.PodSpec{
		Containers: []corev1.Container{{Name: containerName, Image: "ghcr.io/osmia/agent:latest"}},
	}
}

func cloneSecretKeyRef() *corev1.EnvVarSource {
	return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: contextTokenSecret},
		Key:                  "token",
	}}
}

func cloneSecretEnvFrom() corev1.EnvFromSource {
	return corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: contextTokenSecret},
	}}
}

// TestAddContextReposRefusesAPodThatAlreadyExposesTheCloneSecret covers every
// way another container in the pod, such as a sidecar run as an init
// container, could get the clone Secret.
func TestAddContextReposRefusesAPodThatAlreadyExposesTheCloneSecret(t *testing.T) {
	tests := []struct {
		name   string
		change func(*corev1.PodSpec)
	}{
		{name: "agent env", change: func(p *corev1.PodSpec) {
			p.Containers[0].Env = []corev1.EnvVar{{Name: "GIT_TOKEN", ValueFrom: cloneSecretKeyRef()}}
		}},
		{name: "agent envFrom", change: func(p *corev1.PodSpec) {
			p.Containers[0].EnvFrom = []corev1.EnvFromSource{cloneSecretEnvFrom()}
		}},
		{name: "second container env", change: func(p *corev1.PodSpec) {
			p.Containers = append(p.Containers, corev1.Container{Name: "helper", Env: []corev1.EnvVar{{Name: "T", ValueFrom: cloneSecretKeyRef()}}})
		}},
		{name: "sidecar init container env", change: func(p *corev1.PodSpec) {
			p.InitContainers = []corev1.Container{{Name: "proxy", Env: []corev1.EnvVar{{Name: "T", ValueFrom: cloneSecretKeyRef()}}}}
		}},
		{name: "sidecar init container envFrom", change: func(p *corev1.PodSpec) {
			p.InitContainers = []corev1.Container{{Name: "proxy", EnvFrom: []corev1.EnvFromSource{cloneSecretEnvFrom()}}}
		}},
		{name: "secret volume", change: func(p *corev1.PodSpec) {
			p.Volumes = []corev1.Volume{{Name: "creds", VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: contextTokenSecret},
			}}}
		}},
		{name: "projected volume", change: func(p *corev1.PodSpec) {
			p.Volumes = []corev1.Volume{{Name: "creds", VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
					{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "other"}}},
					{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: contextTokenSecret}}},
				}},
			}}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := agentPod()
			tt.change(pod)

			err := AddContextRepos(pod, contextReposSpec())

			require.Error(t, err)
			assert.Contains(t, err.Error(), "the agent would also get it")
			assert.Empty(t, filterCloneContainers(pod.InitContainers), "nothing may be added to a refused pod")
		})
	}
}

// TestAddContextReposAllowsOtherSecretsAndItsOwnCloneContainers checks that
// only the clone Secret is refused, and that the clone containers it adds
// carry the token.
func TestAddContextReposAllowsOtherSecretsAndItsOwnCloneContainers(t *testing.T) {
	pod := agentPod()
	pod.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: "agent-secrets"},
	}}}
	pod.InitContainers = []corev1.Container{{Name: "proxy"}}
	pod.Volumes = []corev1.Volume{{Name: "other", VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: "agent-secrets"},
	}}}

	require.NoError(t, AddContextRepos(pod, contextReposSpec()))

	clones := filterCloneContainers(pod.InitContainers)
	require.Len(t, clones, 2)
	for _, c := range clones {
		assert.Contains(t, c.Env, corev1.EnvVar{Name: contextCloneTokenEnv, ValueFrom: cloneSecretKeyRef()})
	}
}

func filterCloneContainers(containers []corev1.Container) []corev1.Container {
	var clones []corev1.Container
	for _, c := range containers {
		if strings.HasPrefix(c.Name, contextCloneContainerPrefix) {
			clones = append(clones, c)
		}
	}
	return clones
}

func TestBuildRefusesAContextRepoItCannotPlace(t *testing.T) {
	tests := []struct {
		name    string
		repoURL string
	}{
		{name: "not https", repoURL: "ssh://git.example.com/acme/lib.git"},
		{name: "dot-dot segment", repoURL: "https://git.example.com/acme/../../etc"},
		{name: "no path", repoURL: "https://git.example.com"},
		{name: "credentials", repoURL: "https://user:pass@git.example.com/acme/lib.git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := contextReposSpec()
			spec.ContextRepos.Repos[0].RepoURL = tt.repoURL

			_, err := NewJobBuilder("osmia-agents").Build("tr-1", "claude-code", spec)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "context repository 0")
		})
	}
}

func TestBuildRefusesTwoContextReposInTheSameDirectory(t *testing.T) {
	spec := contextReposSpec()
	spec.ContextRepos.Repos[1].RepoURL = "https://git.example.com/acme/lib"

	_, err := NewJobBuilder("osmia-agents").Build("tr-1", "claude-code", spec)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "context repository 1")
}

func TestBuildRefusesNestedContextReposWhosePathsOverlap(t *testing.T) {
	spec := contextReposSpec()
	spec.ContextRepos.Repos[0].Paths = []string{"sub"}
	spec.ContextRepos.Repos[1] = engine.ContextRepo{RepoURL: "https://git.example.com/acme/lib/sub", Paths: []string{"docs"}}

	_, err := NewJobBuilder("osmia-agents").Build("tr-1", "claude-code", spec)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "context repository 1: its paths overlap those of context repository 0")
}

// TestContextCloneScriptFetchesOnlyTheAskedForPaths runs the init
// container's script against a local repository, to check that it leaves
// only the asked-for paths, at the asked-for ref, and no git metadata.
func TestContextCloneScriptFetchesOnlyTheAskedForPaths(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGitConfig(t)
	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "docs", "guide.md"), "guide")
	writeFile(t, filepath.Join(src, "api", "schema.proto"), "schema")
	writeFile(t, filepath.Join(src, "api", "other.proto"), "other")
	writeFile(t, filepath.Join(src, "internal", "secret.go"), "not asked for")
	runGit(t, src, "init", "-q", "-b", "main")
	runGit(t, src, "add", ".")
	runGit(t, src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "first")
	writeFile(t, filepath.Join(src, "docs", "guide.md"), "guide on a branch")
	runGit(t, src, "checkout", "-q", "-b", "next")
	runGit(t, src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-am", "second")
	runGit(t, src, "checkout", "-q", "main")

	// The token variant checks that the credential setting parses; git
	// does not ask a helper for a file:// remote.
	for name, token := range map[string]string{"without a token": "", "with a token": "example-token"} {
		t.Run(name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "context", "lib")
			cmd := gitTestCommand(t, "/bin/sh", "-c", contextCloneScript, "context-clone",
				"file://"+src, "next", dest, "/docs", "/api/schema.proto")
			cmd.Env = append(os.Environ(), contextCloneTokenEnv+"="+token, contextCloneUsernameEnv+"=x-access-token",
				contextCloneHostEnv+"=git.example.com", contextCredentialHelperEnv+"="+contextCredentialHelper)

			out, err := cmd.CombinedOutput()

			require.NoError(t, err, string(out))
			assertFileContent(t, filepath.Join(dest, "docs", "guide.md"), "guide on a branch")
			assertFileContent(t, filepath.Join(dest, "api", "schema.proto"), "schema")
			assert.NoFileExists(t, filepath.Join(dest, "api", "other.proto"))
			assert.NoDirExists(t, filepath.Join(dest, "internal"))
			assert.NoDirExists(t, filepath.Join(dest, ".git"), "git metadata, including the remote, must not reach the agent")
		})
	}
}

// TestContextCloneScriptFetchesAnyRefNameAndLeavesAbsentPathsOut checks a
// branch whose name is a git fetch keyword is fetched as a branch, and that
// a path missing at the ref leaves nothing behind rather than failing.
func TestContextCloneScriptFetchesAnyRefNameAndLeavesAbsentPathsOut(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGitConfig(t)
	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "docs", "guide.md"), "guide")
	runGit(t, src, "init", "-q", "-b", "main")
	runGit(t, src, "add", ".")
	runGit(t, src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "first")
	runGit(t, src, "branch", "tag")

	tests := []struct {
		name    string
		ref     string
		path    string
		present bool
	}{
		{name: "branch named tag", ref: "tag", path: "/docs", present: true},
		{name: "absent path", ref: "main", path: "/missing", present: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "context", "lib")
			cmd := gitTestCommand(t, "/bin/sh", "-c", contextCloneScript, "context-clone", "file://"+src, tt.ref, dest, tt.path)

			out, err := cmd.CombinedOutput()

			require.NoError(t, err, string(out))
			if tt.present {
				assertFileContent(t, filepath.Join(dest, "docs", "guide.md"), "guide")
			} else {
				assert.NoDirExists(t, filepath.Join(dest, "docs"))
			}
			assert.NoDirExists(t, filepath.Join(dest, ".git"))
		})
	}
}

// TestContextCredentialConfigAnswersOnlyForTheTokenHost asks git for
// credentials, configured exactly as the clone script configures it, for
// the token's host and for others: the helper must answer only for the
// token's host, so a redirect or a repository elsewhere gets nothing.
func TestContextCredentialConfigAnswersOnlyForTheTokenHost(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGitConfig(t)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv(contextCloneHostEnv, "git.example.com")
	t.Setenv(contextCloneUsernameEnv, "x-access-token")
	t.Setenv(contextCloneTokenEnv, "example-token")
	t.Setenv(contextCredentialHelperEnv, contextCredentialHelper)
	fill := func(host string) (string, error) {
		cmd := gitTestCommand(t, "/bin/sh", "-c", `git -c "`+contextCredentialConfig+`" credential fill`)
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := fill("git.example.com")
	require.NoError(t, err, out)
	assert.Contains(t, out, "password=example-token\n")

	for _, host := range []string{"attacker.example", "git.example.com.attacker.example", "git.example.com:8443"} {
		out, err := fill(host)
		assert.Error(t, err, "git must not find credentials for %s", host)
		assert.NotContains(t, out, "example-token", host)
	}
}

// TestContextCloneScriptTurnsOffRedirectsOnEveryRemoteCommand checks both
// definitions of remote_git, with and without a token, set
// http.followRedirects=false, and that only commands that never reach the
// remote call git directly.
func TestContextCloneScriptTurnsOffRedirectsOnEveryRemoteCommand(t *testing.T) {
	assert.Equal(t, 2, strings.Count(contextCloneScript, "remote_git() { git -c http.followRedirects=false "),
		"remote_git must refuse redirects with and without a token")

	for _, line := range strings.Split(contextCloneScript, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "remote_git() {") {
			continue
		}
		_, after, found := strings.Cut(line, "git ")
		if !found || strings.HasPrefix(line, "remote_git ") {
			continue
		}
		assert.True(t, strings.HasPrefix(after, "init ") || strings.HasPrefix(after, "sparse-checkout ") ||
			strings.HasPrefix(after, "config core.symlinks "),
			"%q calls git directly; a command that can reach the remote must use remote_git", line)
	}
}

// TestContextCloneScriptKeepsItsGitSettingsForTheCheckoutFetch runs the
// clone script against a repository that serves partial fetches, so the
// checkout fetches the blobs the first fetch left out. That fetch must run
// with the same redirect and credential settings as the first.
func TestContextCloneScriptKeepsItsGitSettingsForTheCheckoutFetch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGitConfig(t)
	src := filepath.Join(t.TempDir(), "src")
	writeFile(t, filepath.Join(src, "docs", "guide.md"), "guide")
	runGit(t, src, "init", "-q", "-b", "main")
	runGit(t, src, "config", "uploadpack.allowFilter", "true")
	runGit(t, src, "add", ".")
	runGit(t, src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "first")
	trace := filepath.Join(t.TempDir(), "trace.json")
	dest := filepath.Join(t.TempDir(), "context", "lib")
	cmd := gitTestCommand(t, "/bin/sh", "-c", contextCloneScript, "context-clone", "file://"+src, "main", dest, "/docs")
	cmd.Env = append(os.Environ(), contextCloneTokenEnv+"=example-token", contextCloneUsernameEnv+"=x-access-token",
		contextCloneHostEnv+"=git.example.com", contextCredentialHelperEnv+"="+contextCredentialHelper,
		"GIT_TRACE2_EVENT="+trace, "GIT_TRACE2_CONFIG_PARAMS=http.followRedirects,credential.*")

	out, err := cmd.CombinedOutput()

	require.NoError(t, err, string(out))
	assertFileContent(t, filepath.Join(dest, "docs", "guide.md"), "guide")
	params := checkoutFetchParams(t, trace)
	require.NotNil(t, params, "the checkout did not fetch; the test no longer covers the lazy fetch")
	assert.Equal(t, "false", params["http.followredirects"])
	assert.Equal(t, contextCredentialHelper, params["credential.https://git.example.com.helper"])
}

// checkoutFetchParams returns the configuration parameters, by lower-cased
// name, of the fetch a checkout started, from a trace2 event log, or nil if
// the checkout started none.
func checkoutFetchParams(t *testing.T, tracePath string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	type event struct {
		Event     string `json:"event"`
		SID       string `json:"sid"`
		Hierarchy string `json:"hierarchy"`
		Param     string `json:"param"`
		// Value is a string for def_param, but an object for other events.
		Value json.RawMessage `json:"value"`
	}
	var events []event
	fetchSIDs := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e event
		require.NoError(t, json.Unmarshal([]byte(line), &e))
		events = append(events, e)
		if e.Event == "cmd_name" && e.Hierarchy == "checkout/fetch" {
			fetchSIDs[e.SID] = true
		}
	}
	if len(fetchSIDs) == 0 {
		return nil
	}
	params := make(map[string]string)
	for _, e := range events {
		if e.Event == "def_param" && fetchSIDs[e.SID] {
			var value string
			require.NoError(t, json.Unmarshal(e.Value, &value))
			params[strings.ToLower(e.Param)] = value
		}
	}
	return params
}

// TestContextCloneScriptRefusesARedirect runs the clone script against a
// local HTTP server that redirects every request, and checks git fails
// without ever requesting the redirect's target.
func TestContextCloneScriptRefusesARedirect(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGitConfig(t)
	var targetHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/moved/") {
			targetHits.Add(1)
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/moved"+r.URL.Path+"?"+r.URL.RawQuery, http.StatusMovedPermanently)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	for name, token := range map[string]string{"without a token": "", "with a token": "example-token"} {
		t.Run(name, func(t *testing.T) {
			targetHits.Store(0)
			dest := filepath.Join(t.TempDir(), "context", "lib")
			cmd := gitTestCommand(t, "/bin/sh", "-c", contextCloneScript, "context-clone",
				srv.URL+"/acme/lib.git", "main", dest, "/docs")
			cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0",
				contextCloneTokenEnv+"="+token, contextCloneUsernameEnv+"=x-access-token",
				contextCloneHostEnv+"="+host, contextCredentialHelperEnv+"="+contextCredentialHelper)

			out, err := cmd.CombinedOutput()

			require.Error(t, err, "a redirect must fail the clone")
			assert.Zero(t, targetHits.Load(), "git followed the redirect: %s", out)
		})
	}
}

// TestContextCredentialHelperAnswersWithTheTokenFromTheEnvironment asks the
// init container's credential helper for credentials, as git would before
// fetching over https.
func TestContextCredentialHelperAnswersWithTheTokenFromTheEnvironment(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGitConfig(t)
	t.Setenv(contextCloneUsernameEnv, "x-access-token")
	t.Setenv(contextCloneTokenEnv, "example-token")
	cmd := gitTestCommand(t, "git", "-c", "credential.helper="+contextCredentialHelper, "credential", "fill")
	cmd.Stdin = strings.NewReader("protocol=https\nhost=git.example.com\n\n")

	out, err := cmd.CombinedOutput()

	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "username=x-access-token\n")
	assert.Contains(t, string(out), "password=example-token\n")
}

func TestDockerBuildRefusesContextRepos(t *testing.T) {
	_, err := NewDockerBuilder("osmia-agents").Build("tr-1", "claude-code", contextReposSpec())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "context repositories are not supported")
}

// isolateGitConfig keeps the user's and the system's git configuration,
// such as credential helpers, out of a test.
func isolateGitConfig(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// Git prefers these to the working directory, so one set in the
	// invoking shell would point the fixtures and clones at another
	// repository. t.Setenv restores them after the test.
	for _, name := range []string{
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_CONFIG_PARAMETERS", "GIT_DIR",
		"GIT_INDEX_FILE", "GIT_NAMESPACE", "GIT_OBJECT_DIRECTORY", "GIT_WORK_TREE",
	} {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
}

// gitTestTimeout bounds each command a test runs, so a stalled git or
// shell fails that test with its output instead of hanging the package.
const gitTestTimeout = 30 * time.Second

// gitTestWaitDelay bounds how long a killed command's output pipes are
// waited on, since a git process the shell started can outlive the shell
// and keep them open.
const gitTestWaitDelay = 5 * time.Second

// gitTestCommand returns a command that is killed after gitTestTimeout.
func gitTestCommand(t *testing.T, name string, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), gitTestTimeout)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = gitTestWaitDelay
	return cmd
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := gitTestCommand(t, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}
