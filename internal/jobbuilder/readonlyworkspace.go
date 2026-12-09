package jobbuilder

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/unitaryai/osmia/internal/workspacescan"
	"github.com/unitaryai/osmia/pkg/engine"
)

const (
	// checkoutContainerName is the init container that checks a read_only
	// task's repository out.
	checkoutContainerName = "repo-checkout"
	// agentWorkspacePath is where the agent's container mounts the volume
	// the repository is checked out to.
	agentWorkspacePath = "/workspace"
	// workspaceVolumeName is the volume added for the agent's workspace
	// when its engine mounts none.
	workspaceVolumeName = "osmia-workspace"
	// scanScratchVolumeName is the scan container's scratch volume.
	scanScratchVolumeName = "workspace-scan-scratch"
	// checkoutAllPaths is the sparse-checkout pattern of the whole tree.
	checkoutAllPaths = "/*"
)

// AddReadOnlyWorkspace adds what spec.Workspace asks for to pod: an init
// container that checks the repository out at engine.ReadOnlyRepoPath, in
// the volume the agent mounts at /workspace, and, after it and after any
// context repository clones, an init container that scans the workspace and
// the context repositories (see package workspacescan). The checkout token,
// if any, is set on the checkout container only, and git is told to send it
// to its host only; it refuses a pod whose other containers or volumes
// already expose the token's Secret, since the agent could then reach it
// too. Call it after AddContextRepos.
func AddReadOnlyWorkspace(pod *corev1.PodSpec, spec *engine.ExecutionSpec) error {
	ws := spec.Workspace
	if ws == nil {
		return nil
	}
	if ws.RepoURL == "" || ws.Image == "" {
		return fmt.Errorf("a read-only workspace needs a repository URL and an image")
	}
	if ws.BaseRef != "" && !engine.IsFullSHA1(ws.BaseRef) {
		return fmt.Errorf("a read-only workspace's base ref must be a full commit ID")
	}
	if err := checkCheckoutToken(pod, ws); err != nil {
		return err
	}
	workspaceVolume, err := agentWorkspaceVolume(pod)
	if err != nil {
		return err
	}
	scanDirs := []string{agentWorkspacePath}
	if hasContextRepos(spec) {
		scanDirs = append(scanDirs, ContextReposMountPath)
	}

	pod.InitContainers = append(pod.InitContainers,
		checkoutContainer(ws, workspaceVolume),
		scanContainer(ws.Image, workspaceVolume, scanDirs),
	)
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name:         scanScratchVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})
	return nil
}

// checkCheckoutToken refuses a token without a host, and a pod in which
// anything but the context clone containers, which hold a token of their
// own, already gets the token's Secret.
func checkCheckoutToken(pod *corev1.PodSpec, ws *engine.ReadOnlyWorkspace) error {
	if ws.Token == nil {
		return nil
	}
	if ws.TokenHost == "" {
		return fmt.Errorf("checkout token has no host to be limited to")
	}
	others := slices.DeleteFunc(slices.Clone(pod.InitContainers), func(c corev1.Container) bool {
		return strings.HasPrefix(c.Name, contextCloneContainerPrefix)
	})
	if err := checkSecretNotGiven(pod, others, ws.Token.SecretName); err != nil {
		return fmt.Errorf("checkout %w", err)
	}
	return nil
}

// agentWorkspaceVolume returns the name of the volume the agent's container
// mounts at /workspace. When the agent mounts none there, it adds a scratch
// volume and mounts it.
func agentWorkspaceVolume(pod *corev1.PodSpec) (string, error) {
	i := slices.IndexFunc(pod.Containers, func(c corev1.Container) bool { return c.Name == containerName })
	if i < 0 {
		return "", fmt.Errorf("a read-only workspace needs the agent container")
	}
	agent := &pod.Containers[i]
	for _, m := range agent.VolumeMounts {
		if path.Clean(m.MountPath) != agentWorkspacePath {
			continue
		}
		if m.SubPath != "" || m.ReadOnly {
			return "", fmt.Errorf("a read-only workspace needs %s to be a whole, writable volume", agentWorkspacePath)
		}
		return m.Name, nil
	}
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name:         workspaceVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})
	agent.VolumeMounts = append(agent.VolumeMounts, corev1.VolumeMount{Name: workspaceVolumeName, MountPath: agentWorkspacePath})
	return workspaceVolumeName, nil
}

// hasContextRepos reports whether spec asks for context repositories.
func hasContextRepos(spec *engine.ExecutionSpec) bool {
	return spec.ContextRepos != nil && len(spec.ContextRepos.Repos) > 0
}

// checkoutDiffScript checks a repository out, whole and shallow, as
// contextCloneScript does, and also writes the diff from a base commit to
// the checked-out commit to a file, before it deletes the git metadata. Its
// arguments are the repository URL, the ref, the base commit, the
// directory, the diff file and the pathspecs that leave files out of the
// diff. The base commit is a full commit ID, checked before it gets here,
// and is fetched like the ref, as "<base>:". The diff uses no external diff
// or text conversion driver, which a repository's .gitattributes could name.
const checkoutDiffScript = `set -eu
url=$1 ref=$2 base=$3 dest=$4 diff=$5
shift 5
` + remoteGitFunction + `git init -q "$dest"
cd "$dest"
git config core.symlinks false
remote_git fetch -q --depth=1 --filter=blob:none --no-tags -- "$url" "$ref:"
head=$(git rev-parse FETCH_HEAD)
remote_git fetch -q --depth=1 --filter=blob:none --no-tags -- "$url" "$base:"
remote_git checkout -q "$head"
remote_git diff --no-ext-diff --no-textconv --no-color "$base" "$head" -- . "$@" > "$diff"
rm -rf .git
`

// reviewDiffExclusions returns the pathspecs that leave every file named
// like a secret file (see engine.SecretFileNames) out of the review diff,
// as the scan withholds such files from the checkout whatever they hold.
func reviewDiffExclusions() []string {
	pathspecs := make([]string, 0, len(engine.SecretFileNames))
	for _, name := range engine.SecretFileNames {
		pathspecs = append(pathspecs, ":(exclude,glob)**/"+name)
	}
	return pathspecs
}

// checkoutCommand returns the checkout container's command: a plain
// checkout, or, with a base commit, a checkout that also writes the review
// diff.
func checkoutCommand(ws *engine.ReadOnlyWorkspace) []string {
	ref := cmp.Or(ws.Ref, contextDefaultRef)
	if ws.BaseRef == "" {
		return []string{
			"/bin/sh", "-c", contextCloneScript, checkoutContainerName,
			ws.RepoURL, ref, engine.ReadOnlyRepoPath, checkoutAllPaths,
		}
	}
	return append([]string{
		"/bin/sh", "-c", checkoutDiffScript, checkoutContainerName,
		ws.RepoURL, ref, ws.BaseRef, engine.ReadOnlyRepoPath, engine.ReviewDiffPath,
	}, reviewDiffExclusions()...)
}

// checkoutContainer returns the init container that checks ws's repository
// out, whole but shallow and without git metadata, into the workspace
// volume.
func checkoutContainer(ws *engine.ReadOnlyWorkspace, workspaceVolume string) corev1.Container {
	creds := cloneCredentials{token: ws.Token, host: ws.TokenHost, username: ws.Username}
	return corev1.Container{
		Name:            checkoutContainerName,
		Image:           ws.Image,
		ImagePullPolicy: PullPolicyFor(ws.Image),
		Command:         checkoutCommand(ws),
		Env:             cloneEnv(ws.RepoURL, creds),
		VolumeMounts: []corev1.VolumeMount{{
			Name:      workspaceVolume,
			MountPath: agentWorkspacePath,
		}},
		Resources:       *contextCloneResources.DeepCopy(),
		SecurityContext: restrictedSecurityContext(),
	}
}

// scanContainer returns the init container that scans dirs. It mounts the
// workspace and context volumes writable, so it can delete what it
// withholds, and reports in its termination message.
func scanContainer(image, workspaceVolume string, dirs []string) corev1.Container {
	mounts := []corev1.VolumeMount{
		{Name: workspaceVolume, MountPath: agentWorkspacePath},
		{Name: scanScratchVolumeName, MountPath: workspacescan.ScratchPath},
	}
	if slices.Contains(dirs, ContextReposMountPath) {
		mounts = append(mounts, corev1.VolumeMount{Name: contextReposVolumeName, MountPath: ContextReposMountPath})
	}
	return corev1.Container{
		Name:                     workspacescan.ContainerName,
		Image:                    image,
		ImagePullPolicy:          PullPolicyFor(image),
		Command:                  workspacescan.Command(dirs...),
		Env:                      sortedEnvVars(workspacescan.Env()),
		WorkingDir:               workspacescan.ScratchPath,
		VolumeMounts:             mounts,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		Resources:                *contextCloneResources.DeepCopy(),
		SecurityContext:          restrictedSecurityContext(),
	}
}

// sortedEnvVars converts env to environment variables in name order, so the
// pod spec is the same on every build.
func sortedEnvVars(env map[string]string) []corev1.EnvVar {
	vars := buildEnvVars(env)
	slices.SortFunc(vars, func(a, b corev1.EnvVar) int { return strings.Compare(a.Name, b.Name) })
	return vars
}
