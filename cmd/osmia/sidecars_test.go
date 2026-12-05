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
		wantErr bool
	}{
		{name: "below minimum", current: "v1.28.15", wantErr: true},
		{name: "at minimum with vendor suffix", current: "v1.29.0-eks-a1b2c3"},
		{name: "unavailable", err: errors.New("server unavailable"), wantErr: true},
		{name: "invalid version", current: "unknown", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := versionDiscovery{current: tt.current, err: tt.err}
			err := checkSidecarAPIServerVersion(engines, client)
			if tt.wantErr {
				require.Error(t, err)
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
