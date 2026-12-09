package main

import (
	"context"
	"fmt"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/webhook"
)

// defaultReviewTasksSigningSecretKey is the key read from the review task
// signing Secret when review_tasks.signing_secret_key is not set.
const defaultReviewTasksSigningSecretKey = "signing_secret"

// reviewTaskService submits and cancels review tasks.
type reviewTaskService interface {
	webhook.ReviewTaskHandler
	webhook.ReviewTaskCanceller
}

// reviewTasksOption returns the webhook server option that registers the
// review task endpoint, or nil when review tasks are not enabled. The
// signing secret is read once, here; a secret that is missing, unreadable
// or empty is an error, so a controller asked to accept review tasks never
// runs unable to authenticate them.
func reviewTasksOption(ctx context.Context, cfg config.ReviewTasksConfig, service reviewTaskService, k8sClient kubernetes.Interface, namespace string) (webhook.Option, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	secret, err := reviewTasksSigningSecret(ctx, cfg, k8sClient, namespace)
	if err != nil {
		return nil, err
	}
	return webhook.WithReviewTasks(webhook.ReviewTaskConfig{
		Secret:       secret,
		ReplayWindow: time.Duration(cfg.EffectiveReplayWindowSeconds()) * time.Second,
		Handler:      service,
		Canceller:    service,
	}), nil
}

// reviewTasksSigningSecret reads the key review task requests are signed
// with. It returns an error when none is configured, or when the one
// configured is missing or empty.
func reviewTasksSigningSecret(ctx context.Context, cfg config.ReviewTasksConfig, k8sClient kubernetes.Interface, namespace string) ([]byte, error) {
	if cfg.SigningSecret == "" {
		return nil, fmt.Errorf("review_tasks.signing_secret is not set")
	}
	key := cfg.SigningSecretKey
	if key == "" {
		key = defaultReviewTasksSigningSecretKey
	}
	value, err := readSecretValue(ctx, k8sClient, namespace, cfg.SigningSecret, key)
	if err != nil {
		return nil, fmt.Errorf("reading review task signing secret %q: %w", cfg.SigningSecret, err)
	}
	if value == "" {
		return nil, fmt.Errorf("review task signing secret %q key %q is empty", cfg.SigningSecret, key)
	}
	return []byte(value), nil
}
