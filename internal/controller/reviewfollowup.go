package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validation"

	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
)

const reviewCommentsPath = "/etc/osmia/review-comments.txt"

var (
	errReviewBranchUnavailable = errors.New("merge request source branch is unavailable")
	errReviewRepoUnavailable   = errors.New("merge request source repository is unavailable")
)

func (r *Reconciler) validateReviewFollowUp(ctx context.Context, req reviewpoller.FollowUpRequest) (retry bool, err error) {
	_, err = r.reviewOrigin(ctx, req)
	return errors.Is(err, errReviewBranchUnavailable) || errors.Is(err, errReviewRepoUnavailable), err
}

func (r *Reconciler) reviewOrigin(ctx context.Context, req reviewpoller.FollowUpRequest) (string, error) {
	if req.BranchName == "" {
		return "", errReviewBranchUnavailable
	}
	sourceRepo := repositoryIdentity(req.SourceRepoURL)
	if sourceRepo == "" {
		return "", errReviewRepoUnavailable
	}
	if sourceRepo != repositoryIdentity(repoURLFromPRURL(req.PRURL)) {
		return "", fmt.Errorf("merge request source and target repositories differ")
	}

	runs, err := r.taskRunStore.List(ctx)
	if err != nil {
		return "", fmt.Errorf("listing originating task runs: %w", err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	var origin *taskrun.TaskRun
	var engineName string
	var tracked bool
	for _, tr := range runs {
		if tr.ReviewPRURL != "" {
			continue
		}
		matchesResult := validatedMergeRequestURL(tr.Result) == req.PRURL
		reportedEngine, reported := tr.MergeRequestEngines[req.PRURL]
		if !matchesResult && !reported {
			continue
		}
		if matchesResult && tr.TicketID == req.TicketID && tr.State == taskrun.StateSucceeded {
			tracked = true
		}
		runEngine, err := reviewEngineForRun(tr, matchesResult, reportedEngine, reported)
		if err != nil {
			return "", err
		}
		if origin != nil && engineName != runEngine {
			return "", fmt.Errorf("task runs disagree on the merge request engine")
		}
		if origin == nil || tr.CreatedAt.Before(origin.CreatedAt) || (tr.CreatedAt.Equal(origin.CreatedAt) && tr.ID < origin.ID) {
			origin, engineName = tr, runEngine
		}
	}
	if !tracked {
		return "", fmt.Errorf("no succeeded task run for the merge request")
	}
	ticketRepo := origin.RepoURL
	if ticketRepo == "" {
		ticketRepo = r.ticketCache[req.TicketID].RepoURL
	}
	if sourceRepo != repositoryIdentity(ticketRepo) {
		return "", fmt.Errorf("merge request source repository differs from the ticket repository")
	}

	if !r.hasEngine(engineName) {
		return "", fmt.Errorf("originating engine %q is unavailable", engineName)
	}
	return engineName, nil
}

func reviewEngineForRun(tr *taskrun.TaskRun, matchesResult bool, reportedEngine string, reported bool) (string, error) {
	if matchesResult {
		if reported && reportedEngine != tr.ResultEngine {
			return "", fmt.Errorf("merge request engine conflicts with recorded provenance")
		}
		reportedEngine = tr.ResultEngine
	}
	if reportedEngine == "" {
		return legacyReviewEngine(tr)
	}
	if len(tr.EngineAttempts) > 0 && !slices.Contains(tr.EngineAttempts, reportedEngine) {
		return "", fmt.Errorf("merge request engine conflicts with recorded attempts")
	}
	return reportedEngine, nil
}

func validateFollowUpSize(job *batchv1.Job, commandArgs []string, commentsFile bool) error {
	if commentsFile {
		size := 0
		for key, value := range job.Spec.Template.Annotations {
			size += len(key) + len(value)
		}
		if size >= validation.TotalAnnotationSizeLimitB {
			return fmt.Errorf("pod annotations size %d bytes must be under 256 KiB", size)
		}
		return nil
	}

	const maxPromptBytes = 120 * 1024
	for _, arg := range commandArgs {
		if len(arg) >= maxPromptBytes {
			return fmt.Errorf("prompt argument size %d bytes must be under 120 KiB", len(arg))
		}
	}
	return nil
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
