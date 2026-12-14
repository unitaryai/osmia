package jobbuilder

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuild_NodeSelector(t *testing.T) {
	zone := map[string]string{"topology.kubernetes.io/zone": "eu-west-1b"}

	tests := []struct {
		name string
		opts []Option
		want map[string]string
	}{
		{name: "configured selector places the agent pod", opts: []Option{WithNodeSelector(zone)}, want: zone},
		{name: "no selector leaves the scheduler free to choose", want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job, err := NewJobBuilder("default", tt.opts...).Build("tr-ns", "claude-code", validSpec())

			require.NoError(t, err)
			assert.Equal(t, tt.want, job.Spec.Template.Spec.NodeSelector)
		})
	}
}
