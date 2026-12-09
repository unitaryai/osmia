package engine_test

import (
	"regexp"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/unitaryai/osmia/pkg/engine"
)

func TestSecretFileNamesAreSorted(t *testing.T) {
	assert.True(t, slices.IsSorted(engine.SecretFileNames))
}

func TestSecretFilePathPatternMatchesTheSecretFileNames(t *testing.T) {
	pattern := regexp.MustCompile(engine.SecretFilePathPattern())
	tests := []struct {
		path string
		want bool
	}{
		{path: ".env", want: true},
		{path: "/workspace/repo/.env", want: true},
		{path: "/context/git.example.com/acme/lib/web/.env.local", want: true},
		{path: "/workspace/repo/.env.staging.local", want: true},
		{path: "/workspace/repo/certs/server.pem", want: true},
		{path: "/workspace/repo/tls.key", want: true},
		{path: "/workspace/repo/.ssh/id_ed25519", want: true},
		{path: "/workspace/repo/.netrc", want: true},
		{path: "/workspace/repo/.env.example", want: false},
		{path: "/workspace/repo/.env.staging", want: false},
		{path: "/workspace/repo/id_rsa.pub", want: false},
		{path: "/workspace/repo/keys.go", want: false},
		{path: "/workspace/repo/pem/README.md", want: false},
		{path: "/workspace/repo/a.env", want: false},
		{path: "/workspace/repo/xpem", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			assert.Equal(t, tt.want, pattern.MatchString(tt.path))
		})
	}
}
