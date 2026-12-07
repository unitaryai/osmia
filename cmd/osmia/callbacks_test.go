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
		name    string
		cfg     config.CallbacksConfig
		want    []byte
		wantErr string
	}{
		{name: "not configured"},
		{name: "default key", cfg: config.CallbacksConfig{SigningSecret: "osmia-callbacks"}, want: []byte("default-key-value")},
		{name: "named key", cfg: config.CallbacksConfig{SigningSecret: "osmia-callbacks", SigningSecretKey: "hmac_key"}, want: []byte("named-key-value")},
		{name: "missing secret", cfg: config.CallbacksConfig{SigningSecret: "absent"}, wantErr: `reading callback signing secret "absent"`},
		{name: "missing key", cfg: config.CallbacksConfig{SigningSecret: "osmia-callbacks", SigningSecretKey: "absent"}, wantErr: `key "absent"`},
		{name: "empty value", cfg: config.CallbacksConfig{SigningSecret: "osmia-callbacks", SigningSecretKey: "empty"}, wantErr: `key "empty" is empty`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(secret)

			got, err := callbackSigningSecret(context.Background(), tt.cfg, client, "osmia")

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
