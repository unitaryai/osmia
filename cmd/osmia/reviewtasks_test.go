package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/internal/webhook"
)

// nopReviewTaskHandler accepts every review task, and every cancel, without
// doing anything.
type nopReviewTaskHandler struct{}

func (nopReviewTaskHandler) SubmitReviewTask(context.Context, webhook.ReviewTaskRequest) (webhook.ReviewTaskResult, error) {
	return webhook.ReviewTaskResult{}, nil
}

func (nopReviewTaskHandler) CancelReviewTask(context.Context, webhook.ReviewTaskCancelRequest) (webhook.ReviewTaskCancelResult, error) {
	return webhook.ReviewTaskCancelResult{}, nil
}

func reviewTasksSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "osmia-review-tasks", Namespace: "osmia"},
		Data: map[string][]byte{
			"signing_secret": []byte("default-key-value"),
			"hmac_key":       []byte("named-key-value"),
			"empty":          {},
		},
	}
}

func TestReviewTasksSigningSecret(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config.ReviewTasksConfig
		want    []byte
		wantErr string
	}{
		{name: "not configured", wantErr: "review_tasks.signing_secret is not set"},
		{name: "default key", cfg: config.ReviewTasksConfig{SigningSecret: "osmia-review-tasks"}, want: []byte("default-key-value")},
		{name: "named key", cfg: config.ReviewTasksConfig{SigningSecret: "osmia-review-tasks", SigningSecretKey: "hmac_key"}, want: []byte("named-key-value")},
		{name: "missing secret", cfg: config.ReviewTasksConfig{SigningSecret: "absent"}, wantErr: `reading review task signing secret "absent"`},
		{name: "missing key", cfg: config.ReviewTasksConfig{SigningSecret: "osmia-review-tasks", SigningSecretKey: "absent"}, wantErr: `key "absent"`},
		{name: "empty value", cfg: config.ReviewTasksConfig{SigningSecret: "osmia-review-tasks", SigningSecretKey: "empty"}, wantErr: `key "empty" is empty`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(reviewTasksSecret())

			got, err := reviewTasksSigningSecret(context.Background(), tt.cfg, client, "osmia")

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReviewTasksOption(t *testing.T) {
	client := fake.NewSimpleClientset(reviewTasksSecret())

	t.Run("disabled registers nothing", func(t *testing.T) {
		opt, err := reviewTasksOption(context.Background(), config.ReviewTasksConfig{}, nopReviewTaskHandler{}, client, "osmia")

		require.NoError(t, err)
		assert.Nil(t, opt)
	})

	t.Run("enabled with a readable secret", func(t *testing.T) {
		cfg := config.ReviewTasksConfig{Enabled: true, SigningSecret: "osmia-review-tasks"}

		opt, err := reviewTasksOption(context.Background(), cfg, nopReviewTaskHandler{}, client, "osmia")

		require.NoError(t, err)
		require.NotNil(t, opt)
		_, err = webhook.NewServer(testLogger(), nil, opt)
		assert.NoError(t, err)
	})

	t.Run("enabled with a missing secret fails start-up", func(t *testing.T) {
		cfg := config.ReviewTasksConfig{Enabled: true, SigningSecret: "absent"}

		opt, err := reviewTasksOption(context.Background(), cfg, nopReviewTaskHandler{}, client, "osmia")

		require.Error(t, err)
		assert.Nil(t, opt)
	})
}
