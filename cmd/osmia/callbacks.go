package main

import (
	"context"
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
// with a clear reason rather than ignored. When the signing secret cannot be
// read the handler has none and refuses every callback: an unsigned callback
// is never sent.
func buildCallbackHandler(ctx context.Context, cfg config.CallbacksConfig, k8sClient kubernetes.Interface, namespace string, logger *slog.Logger) *callback.Handler {
	return callback.NewHandler(callback.Config{
		Secret:            callbackSigningSecret(ctx, cfg, k8sClient, namespace, logger),
		AllowedHosts:      cfg.AllowedHosts,
		AllowInsecureHTTP: cfg.AllowInsecureHTTP,
		RequestTimeout:    time.Duration(cfg.RequestTimeoutSeconds) * time.Second,
		Retry:             callback.RetryPolicy{MaxAttempts: cfg.MaxAttempts},
		MaxFindingsBytes:  cfg.MaxFindingsBytes,
	}, logger.With("component", "callback"))
}

// callbackSigningSecret reads the signing secret, or returns nil when none is
// configured or it cannot be read.
func callbackSigningSecret(ctx context.Context, cfg config.CallbacksConfig, k8sClient kubernetes.Interface, namespace string, logger *slog.Logger) []byte {
	if cfg.SigningSecret == "" {
		if len(cfg.AllowedHosts) > 0 {
			logger.Error("callbacks.allowed_hosts is set but callbacks.signing_secret is not; no callback will be sent")
		}
		return nil
	}
	key := cfg.SigningSecretKey
	if key == "" {
		key = defaultCallbackSigningSecretKey
	}
	value, err := readSecretValue(ctx, k8sClient, namespace, cfg.SigningSecret, key)
	if err != nil {
		logger.Error("failed to read the callback signing secret; no callback will be sent",
			"secret", cfg.SigningSecret,
			"key", key,
			"error", err,
		)
		return nil
	}
	if value == "" {
		logger.Error("the callback signing secret is empty; no callback will be sent",
			"secret", cfg.SigningSecret,
			"key", key,
		)
		return nil
	}
	return []byte(value)
}
