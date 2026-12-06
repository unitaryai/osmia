package controller

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
)

const reviewCommentsPath = "/etc/osmia/review-comments.txt"

func (r *Reconciler) reviewOrigin(ctx context.Context, req reviewpoller.FollowUpRequest) (engineName, branch string, err error) {
	runs, err := r.taskRunStore.ListByTicketID(ctx, req.TicketID)
	if err != nil {
		return "", "", fmt.Errorf("listing originating task runs: %w", err)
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
		return "", "", fmt.Errorf("no succeeded task run for the merge request")
	}
	engineName = origin.ResultEngine
	if engineName == "" {
		engineName = origin.CurrentEngine
	}
	if engineName == "" {
		engineName = origin.Engine
	}
	if !r.hasEngine(engineName) {
		return "", "", fmt.Errorf("originating engine %q is unavailable", engineName)
	}
	branch = origin.Result.BranchName
	if branch == "" {
		branch = req.BranchName
	}
	if branch == "" {
		return "", "", fmt.Errorf("merge request source branch is unavailable")
	}
	return engineName, branch, nil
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
