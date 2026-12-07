package main

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/config"
)

func TestCallbackSigningSecret(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "osmia-callbacks", Namespace: "osmia"},
		Data: map[string][]byte{
			"signing_secret": []byte("default-key-value"),
			"hmac_key":       []byte("named-key-value"),
			"empty":          {},
		},
	}
	tests := []struct {
		name string
		cfg  config.CallbacksConfig
		want []byte
	}{
		{name: "not configured", cfg: config.CallbacksConfig{AllowedHosts: []string{"hooks.example.com"}}},
		{name: "default key", cfg: config.CallbacksConfig{SigningSecret: "osmia-callbacks"}, want: []byte("default-key-value")},
		{name: "named key", cfg: config.CallbacksConfig{SigningSecret: "osmia-callbacks", SigningSecretKey: "hmac_key"}, want: []byte("named-key-value")},
		{name: "missing secret fails closed", cfg: config.CallbacksConfig{SigningSecret: "absent"}},
		{name: "missing key fails closed", cfg: config.CallbacksConfig{SigningSecret: "osmia-callbacks", SigningSecretKey: "absent"}},
		{name: "empty value fails closed", cfg: config.CallbacksConfig{SigningSecret: "osmia-callbacks", SigningSecretKey: "empty"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(secret)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))

			got := callbackSigningSecret(context.Background(), tt.cfg, client, "osmia", logger)

			assert.Equal(t, tt.want, got)
		})
	}
}
