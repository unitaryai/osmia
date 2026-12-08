package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validation"

	"github.com/unitaryai/osmia/internal/reviewpoller"
	"github.com/unitaryai/osmia/internal/taskrun"
	"github.com/unitaryai/osmia/internal/usecase"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

const reviewCommentsPath = "/etc/osmia/review-comments.txt"

var (
	errReviewBranchUnavailable = errors.New("merge request source branch is unavailable")
	errReviewRepoUnavailable   = errors.New("merge request source repository is unavailable")
	errReviewStoreUnavailable  = errors.New("task run store is unavailable")
)

func (r *Reconciler) validateReviewFollowUp(ctx context.Context, req *reviewpoller.FollowUpRequest) (retry bool, err error) {
	engineName, err := r.bindReviewOrigin(ctx, req)
	if err != nil {
		return errors.Is(err, errReviewBranchUnavailable) || errors.Is(err, errReviewRepoUnavailable) ||
			errors.Is(err, errReviewStoreUnavailable), err
	}

	req.EngineName = engineName
	return false, nil
}

func (r *Reconciler) bindReviewOrigin(ctx context.Context, req *reviewpoller.FollowUpRequest) (string, error) {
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
		return "", fmt.Errorf("%w: listing originating task runs: %w", errReviewStoreUnavailable, err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	var origin *taskrun.TaskRun
	var engineName string
	var tracked bool
	var recordedBranch string
	for _, tr := range runs {
		if tr.Shadow || tr.ReviewPRURL != "" || !r.hasTicketLifecycle(tr) {
			continue
		}
		matchesResult := validatedMergeRequestURL(tr.Result) == req.PRURL
		reportedEngine, reported := tr.MergeRequestEngines[req.PRURL]
		if !matchesResult && !reported {
			continue
		}
		if origin != nil && origin.TicketID != tr.TicketID {
			return "", fmt.Errorf("task runs disagree on the merge request ticket")
		}
		if matchesResult && tr.State == taskrun.StateSucceeded {
			tracked = true
			if branch := tr.Result.BranchName; branch != "" {
				if recordedBranch != "" && recordedBranch != branch {
					return "", fmt.Errorf("task runs disagree on the merge request branch")
				}
				recordedBranch = branch
			}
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
	if recordedBranch == "" {
		return "", fmt.Errorf("originating run did not record the merge request branch")
	}
	if req.BranchName != recordedBranch {
		return "", fmt.Errorf("merge request source branch differs from the originating run")
	}
	if sourceRepo != repositoryIdentity(origin.RepoURL) {
		return "", fmt.Errorf("merge request source repository differs from the ticket repository")
	}

	if !r.hasEngine(engineName) {
		return "", fmt.Errorf("originating engine %q is unavailable", engineName)
	}
	req.TicketID = origin.TicketID
	req.OriginalTitle = origin.TicketTitle
	req.OriginalDescription = origin.TicketDescription
	req.Labels = slices.Clone(origin.TicketLabels)
	return engineName, nil
}

func reviewEngineForRun(tr *taskrun.TaskRun, matchesResult bool, reportedEngine string, reported bool) (string, error) {
	if matchesResult && reported && reportedEngine != tr.ResultEngine {
		return "", fmt.Errorf("merge request engine conflicts with recorded provenance")
	}
	if reportedEngine == "" {
		legacyEngine, err := legacyReviewEngine(tr)
		if err != nil {
			return "", err
		}
		if matchesResult && tr.ResultEngine != "" && tr.ResultEngine != legacyEngine {
			return "", fmt.Errorf("merge request engine conflicts with legacy history")
		}
		return legacyEngine, nil
	}
	if len(tr.EngineAttempts) > 0 && !slices.Contains(tr.EngineAttempts, reportedEngine) {
		return "", fmt.Errorf("merge request engine conflicts with recorded attempts")
	}
	return reportedEngine, nil
}

func (r *Reconciler) buildReviewFollowUp(ctx context.Context, req reviewpoller.FollowUpRequest) (*taskrun.TaskRun, *batchv1.Job, error) {
	engineName := req.EngineName
	if r.jobBuilder == nil {
		return nil, nil, fmt.Errorf("no job builder configured")
	}

	ticketID := fmt.Sprintf("%s-review-%s", req.TicketID, uuid.NewString())
	tr := taskrun.New("tr-"+ticketID, ticketID+"-1", ticketID, engineName)
	tr.CurrentEngine = engineName
	// The generic retry path cannot recreate the review inputs.
	tr.MaxRetries = 0
	tr.EngineAttempts = []string{engineName}
	tagTaskRun(tr, usecase.NameTicketing)
	tr.ParentTicketID = req.TicketID
	tr.ReviewPRURL = req.PRURL
	var threadIDs []string
	for _, comment := range req.Comments {
		tr.ReviewFeedbackIDs = append(tr.ReviewFeedbackIDs, comment.ID)
		threadIDs = append(threadIDs, comment.ThreadID)
	}
	if req.ReplyToComments {
		tr.ReviewCommentID = strings.Join(tr.ReviewFeedbackIDs, ",")
		tr.ReviewThreadID = strings.Join(threadIDs, ",")
	}
	if req.FailedPipeline != nil {
		tr.ReviewPipelineID = req.FailedPipeline.ID
	}
	tr.PriorBranchName = req.BranchName
	tr.PriorMergeRequestURL = req.PRURL

	task := engine.Task{
		// Labels choose the engine's plugin profiles; without them a
		// follow-up would run without the plugins the original task had.
		ID:                   ticketID,
		TicketID:             req.TicketID,
		TaskRunID:            tr.ID,
		Title:                req.OriginalTitle + " [review follow-up]",
		Description:          req.Description(),
		RepoURL:              req.SourceRepoURL,
		BranchPrefix:         r.branchPrefix(),
		Labels:               slices.Clone(req.Labels),
		PriorBranchName:      req.BranchName,
		PriorMergeRequestURL: req.PRURL,
	}
	if engineName == command.Name {
		task.ReviewCommentsPath = reviewCommentsPath
		task.ReviewHeadSHA = req.HeadSHA
	} else if engineName != "claude-code" {
		task.Description += fmt.Sprintf("\n\nCheck out branch %q and push updates to that branch for the existing pull or merge request: %s.", req.BranchName, req.PRURL)
	}
	r.mu.RLock()
	parentTicket := r.ticketCache[req.TicketID]
	r.mu.RUnlock()
	task.TicketURL = parentTicket.ExternalURL
	recordTaskOnRun(tr, task)

	spec, err := r.engines[engineName].BuildExecutionSpec(task, r.baseEngineConfig(ctx, engineName))
	if err != nil {
		return nil, nil, fmt.Errorf("building review follow-up execution spec: %w", err)
	}
	job, err := r.jobBuilder.Build(tr.ID, engineName, spec)
	if err != nil {
		return nil, nil, fmt.Errorf("building review follow-up job: %w", err)
	}

	commentsFile := task.ReviewCommentsPath != ""
	if commentsFile {
		mountReviewComments(job, req)
	}
	if err := validateFollowUpSize(job, spec.Command, commentsFile); err != nil {
		return nil, nil, fmt.Errorf("review follow-up input exceeds transport limit: %w", err)
	}
	return tr, job, nil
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
		attempt := tr.EngineAttempts[0]
		if (tr.Engine != "" && tr.Engine != attempt) || (tr.CurrentEngine != "" && tr.CurrentEngine != attempt) {
			return "", fmt.Errorf("recorded attempt disagrees with legacy engine fields")
		}
		return attempt, nil
	case tr.Engine != "" && tr.Engine == tr.CurrentEngine:
		return tr.Engine, nil
	default:
		return "", fmt.Errorf("merge request engine is ambiguous without consistent history")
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
	)

	template := &job.Spec.Template
	volumeName := "review-comments"
	for suffix := 1; slices.ContainsFunc(template.Spec.Volumes, func(volume corev1.Volume) bool {
		return volume.Name == volumeName
	}); suffix++ {
		volumeName = fmt.Sprintf("review-comments-%d", suffix)
	}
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
