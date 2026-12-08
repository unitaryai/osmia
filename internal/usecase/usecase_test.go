package usecase

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGates_ZeroValueIsGateFree(t *testing.T) {
	var g Gates

	assert.False(t, g.ApprovalGates)
	assert.False(t, g.CostEstimation)
	assert.False(t, g.EngineSelector)
	assert.False(t, g.GuardRails)
	assert.False(t, g.MarkInProgress)
	assert.False(t, g.MemoryQuery)
	assert.False(t, g.NotifyStart)
	assert.False(t, g.RepoURLRequired)
	assert.False(t, g.TicketLifecycle)
	assert.False(t, g.Tournament)
}
