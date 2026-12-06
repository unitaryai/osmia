package controller

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
)

const reviewCommentsPath = "/etc/osmia/review-comments.txt"

func (r *Reconciler) reviewOrigin(ctx context.Context, req reviewpoller.FollowUpRequest) (string, error) {
	if req.BranchName == "" {
		return "", fmt.Errorf("merge request source branch is unavailable")
	}
	sourceRepo := repositoryIdentity(req.SourceRepoURL)
	if sourceRepo == "" {
		return "", fmt.Errorf("merge request source repository is unavailable")
	}
	if sourceRepo != repositoryIdentity(repoURLFromPRURL(req.PRURL)) {
		return "", fmt.Errorf("merge request source and target repositories differ")
	}

	runs, err := r.taskRunStore.ListByTicketID(ctx, req.TicketID)
	if err != nil {
		return "", fmt.Errorf("listing originating task runs: %w", err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	var origin *taskrun.TaskRun
	for _, tr := range runs {
		if tr.State != taskrun.StateSucceeded || tr.ReviewPRURL != "" || req.PRURL == "" || validatedMergeRequestURL(tr.Result) != req.PRURL {
			continue
		}
		if origin == nil || tr.UpdatedAt.After(origin.UpdatedAt) {
			origin = tr
		}
	}
	if origin == nil {
		return "", fmt.Errorf("no succeeded task run for the merge request")
	}
	ticketRepo := origin.RepoURL
	if ticketRepo == "" {
		ticketRepo = r.ticketCache[req.TicketID].RepoURL
	}
	if sourceRepo != repositoryIdentity(ticketRepo) {
		return "", fmt.Errorf("merge request source repository differs from the ticket repository")
	}

	engineName := origin.ResultEngine
	if engineName == "" {
		var err error
		engineName, err = legacyReviewEngine(origin)
		if err != nil {
			return "", err
		}
	}
	if !r.hasEngine(engineName) {
		return "", fmt.Errorf("originating engine %q is unavailable", engineName)
	}
	return engineName, nil
}

func legacyReviewEngine(tr *taskrun.TaskRun) (string, error) {
	switch {
	case len(tr.EngineAttempts) > 1 || tr.RetryCount > 0:
		return "", fmt.Errorf("merge request engine is ambiguous after multiple attempts")
	case len(tr.EngineAttempts) == 1:
		return tr.EngineAttempts[0], nil
	case tr.Engine != "" && tr.CurrentEngine != "" && tr.Engine != tr.CurrentEngine:
		return "", fmt.Errorf("merge request engine is ambiguous after an engine change")
	case tr.CurrentEngine != "":
		return tr.CurrentEngine, nil
	default:
		return tr.Engine, nil
	}
}

func repositoryIdentity(raw string) string {
	if ssh, ok := strings.CutPrefix(raw, "git@"); ok {
		host, path, found := strings.Cut(ssh, ":")
		if !found {
			return ""
		}
		raw = "ssh://" + host + "/" + path
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	switch u.Scheme {
	case "http", "https", "ssh":
	default:
		return ""
	}
	path := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
	if path == "" {
		return ""
	}
	host := strings.ToLower(u.Host)
	if host == "github.com" {
		path = strings.ToLower(path)
	}
	return host + path
}

func mountReviewComments(job *batchv1.Job, req reviewpoller.FollowUpRequest) {
	const (
		annotation = "osmia.io/review-comments"
		filename   = "review-comments.txt"
		volumeName = "review-comments"
	)

	template := &job.Spec.Template
	if template.Annotations == nil {
		template.Annotations = make(map[string]string)
	}
	template.Annotations[annotation] = req.FeedbackText()
	template.Spec.Volumes = append(template.Spec.Volumes, corev1.Volume{
		Name: volumeName,
		VolumeSource: corev1.VolumeSource{
			DownwardAPI: &corev1.DownwardAPIVolumeSource{
				Items: []corev1.DownwardAPIVolumeFile{{
					Path: filename,
					FieldRef: &corev1.ObjectFieldSelector{
						APIVersion: "v1",
						FieldPath:  "metadata.annotations['" + annotation + "']",
					},
				}},
			},
		},
	})
	for i := range template.Spec.Containers {
		container := &template.Spec.Containers[i]
		if container.Name == "agent" {
			container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
				Name: volumeName, MountPath: reviewCommentsPath, SubPath: filename, ReadOnly: true,
			})
		}
	}
}
