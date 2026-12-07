package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/unitaryai/osmia/internal/callback"
	"github.com/unitaryai/osmia/internal/config"
)

// defaultCallbackSigningSecretKey is the key read from the signing Secret
// when callbacks.signing_secret_key is not set.
const defaultCallbackSigningSecretKey = "signing_secret"

// buildCallbackHandler returns the handler that sends run results to callback
// URLs. It is always built, so that a run asking for a callback is refused
// with a clear reason rather than ignored. Without callbacks.signing_secret
// the handler has no secret and refuses every callback: an unsigned callback
// is never sent. A configured secret that cannot be read is an error, so an
// operator who asked for callbacks does not silently get none.
func buildCallbackHandler(ctx context.Context, cfg config.CallbacksConfig, k8sClient kubernetes.Interface, namespace string, logger *slog.Logger) (*callback.Handler, error) {
	secret, err := callbackSigningSecret(ctx, cfg, k8sClient, namespace)
	if err != nil {
		return nil, err
	}
	return callback.NewHandler(callback.Config{
		Secret:            secret,
		AllowedHosts:      cfg.AllowedHosts,
		AllowInsecureHTTP: cfg.AllowInsecureHTTP,
		RequestTimeout:    time.Duration(cfg.RequestTimeoutSeconds) * time.Second,
		Retry:             callback.RetryPolicy{MaxAttempts: cfg.MaxAttempts},
		MaxFindingsBytes:  cfg.MaxFindingsBytes,
	}, logger.With("component", "callback")), nil
}

// callbackSigningSecret reads the signing secret. It returns nil when none is
// configured, and an error when one is configured but is missing or empty.
func callbackSigningSecret(ctx context.Context, cfg config.CallbacksConfig, k8sClient kubernetes.Interface, namespace string) ([]byte, error) {
	if cfg.SigningSecret == "" {
		return nil, nil
	}
	key := cfg.SigningSecretKey
	if key == "" {
		key = defaultCallbackSigningSecretKey
	}
	value, err := readSecretValue(ctx, k8sClient, namespace, cfg.SigningSecret, key)
	if err != nil {
		return nil, fmt.Errorf("reading callback signing secret %q: %w", cfg.SigningSecret, err)
	}
	if value == "" {
		return nil, fmt.Errorf("callback signing secret %q key %q is empty", cfg.SigningSecret, key)
	}
	return []byte(value), nil
}
