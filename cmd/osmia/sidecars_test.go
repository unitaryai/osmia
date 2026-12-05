package main

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/version"

	"github.com/unitaryai/osmia/internal/config"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

func TestCheckSidecarAPIServerVersion(t *testing.T) {
	t.Run("no sidecars skips discovery", func(t *testing.T) {
		engines := config.EnginesConfig{Command: &command.Config{}}
		require.NoError(t, checkSidecarAPIServerVersion(engines, nil))
	})

	engines := config.EnginesConfig{Command: &command.Config{
		Sidecars: []engine.Sidecar{{Name: "session", RunAsUser: 10001}},
	}}
	for _, tt := range []struct {
		name    string
		current string
		err     error
		wantErr string
	}{
		{name: "below minimum", current: "v1.28.15", wantErr: "api server is v1.28.15"},
		{name: "at minimum", current: "v1.29.0"},
		{name: "vendor version", current: "v1.30.4-eks-a1b2c3"},
		{name: "unavailable", err: errors.New("server unavailable"), wantErr: "server unavailable"},
		{name: "invalid version", current: "unknown", wantErr: "could not parse"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := versionDiscovery{current: tt.current, err: tt.err}
			err := checkSidecarAPIServerVersion(engines, client)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

type versionDiscovery struct {
	current string
	err     error
}

func (d versionDiscovery) ServerVersion() (*version.Info, error) {
	return &version.Info{GitVersion: d.current}, d.err
}
