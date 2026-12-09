package controller

// A read_only run's workspace is checked out and scanned by init containers
// before its agent starts (see jobbuilder.AddReadOnlyWorkspace). The
// controller gives the checkout the SCM token the agent would otherwise
// get, so the agent never holds it, and once the run's Job ends it reads the
// scan's report from the scan container's termination message and records
// it on the run, so the run's callback can say what the agent could not see
// and whether the review may be approved by an AI.

import (
	"context"
	"fmt"
	"maps"
	"net/url"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/workspacescan"
	"github.com/unitaryai/osmia/pkg/engine"
)

// scmTokenUsernames maps the environment variable that carries the SCM
// token to the user name git sends with it: the ones the agent's own git
// credentials used (see engine.GitCredentialCommands).
var scmTokenUsernames = map[string]string{
	"GITHUB_TOKEN": "x-access-token",
	"GITLAB_TOKEN": "oauth2",
}

// withReadOnlyWorkspace returns cfg and the workspace a read_only task's
// spec asks for: cfg without the SCM token, which is moved to the checkout,
// so that the agent never gets it. Other tasks get cfg unchanged and no
// workspace.
func (r *Reconciler) withReadOnlyWorkspace(task engine.Task, cfg engine.EngineConfig) (engine.EngineConfig, *engine.ReadOnlyWorkspace, error) {
	if task.ExecutionMode != engine.ModeReadOnly {
		return cfg, nil, nil
	}
	ws := &engine.ReadOnlyWorkspace{
		RepoURL: task.RepoURL,
		Ref:     task.CheckoutRef,
		BaseRef: task.BaseRef,
		Image:   r.config.ReviewTasks.WorkspaceScan.EffectiveImage(),
	}
	cfg.SecretKeyRefs = maps.Clone(cfg.SecretKeyRefs)
	for envName, username := range scmTokenUsernames {
		ref, ok := cfg.SecretKeyRefs[envName]
		if !ok {
			continue
		}
		delete(cfg.SecretKeyRefs, envName)
		u, err := url.Parse(task.RepoURL)
		if err != nil || u.Host == "" {
			return cfg, nil, fmt.Errorf("repository URL of a read-only task has no host")
		}
		ws.Token = &ref
		ws.TokenHost = u.Host
		ws.Username = username
	}
	return cfg, ws, nil
}

// recordWorkspaceScan records on tr the report of the workspace scan of
// job, the read_only run's Job that has just ended. A report that cannot be
// read is recorded as unavailable, which makes the review incomplete.
func (r *Reconciler) recordWorkspaceScan(ctx context.Context, tr *taskrun.TaskRun, job *batchv1.Job) {
	report := r.readWorkspaceScan(ctx, job)
	if report.Error != "" {
		r.logger.WarnContext(ctx, "workspace scan report unavailable",
			"task_run_id", tr.ID, "job", job.Name, "reason", report.Error)
	}
	r.setWorkspaceScan(tr, report)
}

// setWorkspaceScan records report on tr.
func (r *Reconciler) setWorkspaceScan(tr *taskrun.TaskRun, report *workspacescan.Report) {
	r.mu.Lock()
	tr.WorkspaceScan = report
	r.mu.Unlock()
}

// readWorkspaceScan returns the report the scan container of job's pod left
// in its termination message.
func (r *Reconciler) readWorkspaceScan(ctx context.Context, job *batchv1.Job) *workspacescan.Report {
	pods, err := r.k8sClient.CoreV1().Pods(r.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{batchv1.JobNameLabel: job.Name}.String(),
	})
	if err != nil {
		return workspacescan.Unavailable("the job's pods could not be listed")
	}
	terminated := scanTermination(pods.Items, job)
	if terminated == nil {
		return workspacescan.Unavailable("the scan did not finish")
	}
	if terminated.ExitCode != 0 {
		return workspacescan.Unavailable(fmt.Sprintf("the scan failed with exit code %d", terminated.ExitCode))
	}
	report, err := workspacescan.Parse(terminated.Message)
	if err != nil {
		return workspacescan.Unavailable(fmt.Sprintf("the scan report is malformed: %v", err))
	}
	return report
}

// scanTermination returns the latest terminated state of the scan
// container among the pods job owns, or nil when it never finished.
func scanTermination(pods []corev1.Pod, job *batchv1.Job) *corev1.ContainerStateTerminated {
	var latest *corev1.ContainerStateTerminated
	for _, pod := range pods {
		owner := metav1.GetControllerOfNoCopy(&pod)
		if owner == nil || owner.Kind != "Job" || owner.UID != job.UID {
			continue
		}
		for _, status := range pod.Status.InitContainerStatuses {
			terminated := status.State.Terminated
			if status.Name != workspacescan.ContainerName || terminated == nil {
				continue
			}
			if latest == nil || terminated.FinishedAt.After(latest.FinishedAt.Time) {
				latest = terminated
			}
		}
	}
	return latest
}
