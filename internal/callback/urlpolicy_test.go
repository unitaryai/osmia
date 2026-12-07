package callback

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestURLPolicyCheck(t *testing.T) {
	tests := []struct {
		name              string
		allowedHosts      []string
		allowInsecureHTTP bool
		url               string
		wantErr           string
	}{
		{
			name:         "https to an allowed host",
			allowedHosts: []string{"hooks.example.com"},
			url:          "https://hooks.example.com/osmia/results",
		},
		{
			name:         "host compared without regard to case, on any port",
			allowedHosts: []string{"Hooks.Example.com"},
			url:          "https://HOOKS.example.com:8443/results",
		},
		{
			name:         "host not on the list",
			allowedHosts: []string{"hooks.example.com"},
			url:          "https://metadata.internal/latest",
			wantErr:      `callback host "metadata.internal" is not in callbacks.allowed_hosts`,
		},
		{
			name:         "subdomain of an allowed host",
			allowedHosts: []string{"example.com"},
			url:          "https://evil.example.com/results",
			wantErr:      "is not in callbacks.allowed_hosts",
		},
		{
			name:         "allowed name used as a prefix of another host",
			allowedHosts: []string{"hooks.example.com"},
			url:          "https://hooks.example.com.attacker.test/results",
			wantErr:      "is not in callbacks.allowed_hosts",
		},
		{
			name:    "empty allow list allows nothing",
			url:     "https://hooks.example.com/results",
			wantErr: "is not in callbacks.allowed_hosts",
		},
		{
			name:         "http refused by default",
			allowedHosts: []string{"hooks.example.com"},
			url:          "http://hooks.example.com/results",
			wantErr:      "callback URL must use https",
		},
		{
			name:              "http allowed for local testing",
			allowedHosts:      []string{"127.0.0.1"},
			allowInsecureHTTP: true,
			url:               "http://127.0.0.1:8080/results",
		},
		{
			name:              "other schemes refused even with insecure http allowed",
			allowedHosts:      []string{"hooks.example.com"},
			allowInsecureHTTP: true,
			url:               "file://hooks.example.com/etc/passwd",
			wantErr:           `callback URL scheme "file" is not https`,
		},
		{
			name:         "credentials in the URL",
			allowedHosts: []string{"hooks.example.com"},
			url:          "https://user:pass@hooks.example.com/results",
			wantErr:      "callback URL must not contain credentials",
		},
		{
			name:         "relative URL",
			allowedHosts: []string{"hooks.example.com"},
			url:          "/results",
			wantErr:      `callback URL scheme "" is not https`,
		},
		{
			name:         "no host",
			allowedHosts: []string{"hooks.example.com"},
			url:          "https:///results",
			wantErr:      "callback URL has no host",
		},
		{
			name:         "not a URL",
			allowedHosts: []string{"hooks.example.com"},
			url:          "https://hooks.example.com/%zz?token=s3cret",
			wantErr:      "callback URL is not a valid URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := NewURLPolicy(tt.allowedHosts, tt.allowInsecureHTTP)

			err := policy.Check(tt.url)

			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
			assert.NotContains(t, err.Error(), "s3cret", "the URL can carry a token and must not be repeated")
		})
	}
}
