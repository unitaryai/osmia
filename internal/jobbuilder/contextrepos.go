package jobbuilder

import (
	"cmp"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/unitaryai/osmia/pkg/engine"
)

// ContextReposMountPath is where the agent finds its context repositories,
// each in a directory named after its URL's host and path, for example
// /context/git.example.com/acme/lib (see engine.ContextRepoDir).
const ContextReposMountPath = engine.ContextReposMountPath

// ContextReposDirEnv names the agent's environment variable holding
// ContextReposMountPath.
const ContextReposDirEnv = "OSMIA_CONTEXT_REPOS_DIR"

const (
	contextReposVolumeName      = "context-repos"
	contextCloneContainerPrefix = "context-clone-"
	contextCloneTokenEnv        = "OSMIA_CONTEXT_CLONE_TOKEN"
	contextCloneUsernameEnv     = "OSMIA_CONTEXT_CLONE_USERNAME"
	contextCloneHostEnv         = "OSMIA_CONTEXT_CLONE_HOST"
	contextCredentialHelperEnv  = "OSMIA_CONTEXT_CREDENTIAL_HELPER"
	// contextDefaultRef fetches the remote's default branch.
	contextDefaultRef = "HEAD"
)

// contextReposSizeLimit is the size limit of the scratch volume the context
// repositories are written to. It is an eviction threshold, not a hard
// limit: the kubelet evicts the pod once it sees the volume above it, so a
// clone may write past it for a while, but a large repository cannot keep
// filling the node's disk.
var contextReposSizeLimit = resource.MustParse("1Gi")

// contextCloneResources are the requests and limits of each clone init
// container, so the pod is admitted in a namespace whose ResourceQuota
// requires them even without a LimitRange to supply defaults.
var contextCloneResources = corev1.ResourceRequirements{
	Requests: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("100m"),
		corev1.ResourceMemory: resource.MustParse("128Mi"),
	},
	Limits: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1"),
		corev1.ResourceMemory: resource.MustParse("512Mi"),
	},
}

// contextCredentialHelper is a git credential helper that answers with the
// user name and token from the environment, so the token is never written
// to disk or put on a command line. It reaches the script through
// contextCredentialHelperEnv, so it needs no quoting there.
const contextCredentialHelper = `!f() { test "$1" = get && printf "username=%s\npassword=%s\n" "$OSMIA_CONTEXT_CLONE_USERNAME" "$OSMIA_CONTEXT_CLONE_TOKEN"; }; f`

// contextCredentialConfig is the git setting, expanded by the shell, that
// installs contextCredentialHelper for the token's host only. Git asks a
// URL-scoped helper only for requests to that scheme and host, so a
// repository on another host, or a redirect to one, never gets the token.
const contextCredentialConfig = `credential.https://${` + contextCloneHostEnv + `}.helper=${` + contextCredentialHelperEnv + `}`

// remoteGitFunction defines remote_git, which runs git so that it refuses
// HTTP redirects and offers the token, when there is one, to its host only.
const remoteGitFunction = `if [ -n "${OSMIA_CONTEXT_CLONE_TOKEN:-}" ]; then
  remote_git() { git -c http.followRedirects=false -c "` + contextCredentialConfig + `" "$@"; }
else
  remote_git() { git -c http.followRedirects=false "$@"; }
fi
`

// contextCloneScript fetches one repository, shallow and sparse, into a
// directory, then deletes its git metadata so that nothing in the directory
// names the remote or can fetch from it. Symbolic links are checked out as
// plain files holding their target, so that no link in the tree can point
// the agent, or the workspace scan, at a file outside it. Every git
// command that can reach the remote, the fetch and the checkout (which fetches the blobs the
// partial fetch left out), runs through remote_git, so it refuses HTTP
// redirects (http.followRedirects=false, not git's default of following
// the first one) and only offers the token to its host; git passes -c
// settings on to the fetches it starts itself. Its arguments are the
// repository URL, the ref, the directory and one sparse-checkout pattern
// per path. They are passed as arguments, never put into the script, so no
// value from a request is ever parsed by the shell. The ref is fetched as
// the refspec "<ref>:", which stores nothing but FETCH_HEAD, so that git
// never reads it as a keyword: a bare "tag" would ask for a tag name.
const contextCloneScript = `set -eu
url=$1 ref=$2 dest=$3
shift 3
` + remoteGitFunction + `git init -q "$dest"
cd "$dest"
git config core.symlinks false
printf '%s\n' "$@" | git sparse-checkout set --no-cone --stdin
remote_git fetch -q --depth=1 --filter=blob:none --no-tags -- "$url" "$ref:"
remote_git checkout -q FETCH_HEAD
rm -rf .git
`

// AddContextRepos adds what spec.ContextRepos asks for to pod: a scratch
// volume, one init container per repository that fetches it into the
// volume, and a read-only mount of the volume in every container. The
// clone token, if any, is set only on the clone init containers of
// repositories on its host, and git is told to send it to that host only; it
// refuses a pod whose containers, init containers or volumes already
// expose the token's Secret, since the agent could then reach it too.
func AddContextRepos(pod *corev1.PodSpec, spec *engine.ExecutionSpec) error {
	mounts := spec.ContextRepos
	if mounts == nil || len(mounts.Repos) == 0 {
		return nil
	}
	if mounts.Token != nil {
		if mounts.TokenHost == "" {
			return fmt.Errorf("context clone token has no host to be limited to")
		}
		if err := checkSecretNotGiven(pod, pod.InitContainers, mounts.Token.SecretName); err != nil {
			return fmt.Errorf("context clone %w", err)
		}
	}

	if err := engine.CheckContextRepoLayout(mounts.Repos); err != nil {
		return err
	}

	initContainers := make([]corev1.Container, 0, len(mounts.Repos))
	for i, repo := range mounts.Repos {
		dir, err := engine.ContextRepoDir(repo.RepoURL)
		if err != nil {
			return fmt.Errorf("context repository %d: %w", i, err)
		}
		initContainers = append(initContainers, contextCloneContainer(i, repo, dir, mounts, spec.Image))
	}

	pod.InitContainers = append(pod.InitContainers, initContainers...)
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name: contextReposVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &contextReposSizeLimit},
		},
	})
	for i := range pod.Containers {
		c := &pod.Containers[i]
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name:      contextReposVolumeName,
			MountPath: ContextReposMountPath,
			ReadOnly:  true,
		})
		c.Env = append(c.Env, corev1.EnvVar{Name: ContextReposDirEnv, Value: ContextReposMountPath})
	}
	return nil
}

// contextCloneContainer returns the init container that fetches repo into
// dir, below the context volume.
func contextCloneContainer(index int, repo engine.ContextRepo, dir string, mounts *engine.ContextRepoMounts, agentImage string) corev1.Container {
	image := cmp.Or(mounts.Image, agentImage)
	command := []string{
		"/bin/sh", "-c", contextCloneScript, "context-clone",
		repo.RepoURL, cmp.Or(repo.Ref, contextDefaultRef), path.Join(ContextReposMountPath, dir),
	}
	for _, p := range repo.Paths {
		// Anchored at the root, so a path never matches deeper in the tree.
		command = append(command, "/"+p)
	}

	creds := cloneCredentials{token: mounts.Token, host: mounts.TokenHost, username: mounts.Username}
	env := cloneEnv(repo.RepoURL, creds)

	return corev1.Container{
		Name:            fmt.Sprintf("%s%d", contextCloneContainerPrefix, index),
		Image:           image,
		ImagePullPolicy: PullPolicyFor(image),
		Command:         command,
		Env:             env,
		VolumeMounts: []corev1.VolumeMount{{
			Name:      contextReposVolumeName,
			MountPath: ContextReposMountPath,
		}},
		Resources:       *contextCloneResources.DeepCopy(),
		SecurityContext: restrictedSecurityContext(),
	}
}

// cloneCredentials is the token a clone container may fetch with, and the
// only host it may send it to.
type cloneCredentials struct {
	token    *engine.SecretKeyRef
	host     string
	username string
}

// cloneEnv returns the environment of a container that runs
// contextCloneScript for repoURL. It carries the token only when repoURL is
// on the token's host.
func cloneEnv(repoURL string, creds cloneCredentials) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "GIT_TERMINAL_PROMPT", Value: "0"},
		{Name: "GIT_CONFIG_NOSYSTEM", Value: "1"},
	}
	if creds.token == nil || !strings.EqualFold(repoHost(repoURL), creds.host) {
		return env
	}
	return append(env,
		corev1.EnvVar{Name: contextCloneHostEnv, Value: strings.ToLower(creds.host)},
		corev1.EnvVar{Name: contextCredentialHelperEnv, Value: contextCredentialHelper},
		corev1.EnvVar{Name: contextCloneUsernameEnv, Value: creds.username},
		corev1.EnvVar{
			Name: contextCloneTokenEnv,
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: creds.token.SecretName},
				Key:                  creds.token.Key,
			}},
		},
	)
}

// repoHost returns the host, with its port if any, of an https repository
// URL that engine.ContextRepoDir has accepted.
func repoHost(repoURL string) string {
	u, err := url.Parse(repoURL)
	if err != nil {
		return ""
	}
	return u.Host
}

// checkSecretNotGiven refuses a pod that already exposes secretName: one of
// its containers, or of initContainers (a native sidecar is one), that gets
// it through its environment, or a volume that holds it, whether or not a
// container mounts it. It runs before the containers that need the Secret
// are added, so they are the only containers that ever get it. Ephemeral
// containers are not checked: no builder sets them.
func checkSecretNotGiven(pod *corev1.PodSpec, initContainers []corev1.Container, secretName string) error {
	given := fmt.Errorf("secret %q cannot be used: the agent would also get it", secretName)
	for _, c := range slices.Concat(initContainers, pod.Containers) {
		if containerGetsSecret(c, secretName) {
			return given
		}
	}
	for _, v := range pod.Volumes {
		if volumeHoldsSecret(v, secretName) {
			return given
		}
	}
	return nil
}

// containerGetsSecret reports whether c gets secretName through env or
// envFrom.
func containerGetsSecret(c corev1.Container, secretName string) bool {
	for _, env := range c.Env {
		if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil && env.ValueFrom.SecretKeyRef.Name == secretName {
			return true
		}
	}
	for _, src := range c.EnvFrom {
		if src.SecretRef != nil && src.SecretRef.Name == secretName {
			return true
		}
	}
	return false
}

// volumeHoldsSecret reports whether v is a secret volume of secretName, or a
// projected volume with it as a source.
func volumeHoldsSecret(v corev1.Volume, secretName string) bool {
	if v.Secret != nil && v.Secret.SecretName == secretName {
		return true
	}
	if v.Projected == nil {
		return false
	}
	for _, src := range v.Projected.Sources {
		if src.Secret != nil && src.Secret.Name == secretName {
			return true
		}
	}
	return false
}

// restrictedSecurityContext is the security context of every container
// osmia adds to an agent pod: a non-root user, no privileges and a
// read-only root filesystem.
func restrictedSecurityContext() *corev1.SecurityContext {
	user := defaultRunAsUser
	return &corev1.SecurityContext{
		RunAsNonRoot:             ptrBool(true),
		RunAsUser:                &user,
		ReadOnlyRootFilesystem:   ptrBool(true),
		AllowPrivilegeEscalation: ptrBool(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}
