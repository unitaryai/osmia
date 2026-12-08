package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/unitaryai/osmia/internal/webhook"
)

// newIncidentAdmissionReconciler returns a reconciler that has recovered its
// running jobs and may run at most limit jobs, with the engine it launches
// incident triage runs on.
func newIncidentAdmissionReconciler(t *testing.T, limit int) (*Reconciler, *recordingEngine) {
	t.Helper()
	cfg := incidentTestConfig()
	cfg.GuardRails.MaxConcurrentJobs = limit
	eng := &recordingEngine{name: "claude-code"}
	r := NewReconciler(cfg, testLogger(),
		WithEngine(eng),
		WithJobBuilder(&mockJobBuilder{}),
		WithK8sClient(fake.NewSimpleClientset()),
		WithNamespace("test-ns"),
	)
	r.jobsRecovered.Store(true)
	return r, eng
}

// TestAdmitIncidentEventAtCapacity checks that an incident is refused, not
// launched, when the controller is already running as many jobs as it may.
func TestAdmitIncidentEventAtCapacity(t *testing.T) {
	r, eng := newIncidentAdmissionReconciler(t, 1)
	require.NoError(t, r.AdmitIncidentEvent(context.Background(), incidentTestEvent("01HZFIRST")))
	second := incidentTestEvent("01HZSECOND")

	err := r.AdmitIncidentEvent(context.Background(), second)

	assert.ErrorIs(t, err, webhook.ErrTicketsAtCapacity)
	assert.Equal(t, 1, eng.buildCalled, "only the first incident is launched")
	_, tracked := r.GetTaskRun(second.Incident.ID + ":" + second.EventType)
	assert.False(t, tracked)
}

// TestAdmitIncidentEventBeforeRecovery checks that an incident is refused,
// not launched, until the Jobs a previous process left running are adopted,
// since until then the active count can miss them.
func TestAdmitIncidentEventBeforeRecovery(t *testing.T) {
	r, eng := newIncidentAdmissionReconciler(t, 5)
	r.jobsRecovered.Store(false)

	err := r.AdmitIncidentEvent(context.Background(), incidentTestEvent("01HZEARLY"))

	assert.ErrorIs(t, err, webhook.ErrTicketsNotReady)
	assert.Zero(t, eng.buildCalled)
}

func TestAdmitIncidentEventWhileShadowRecoveryPending(t *testing.T) {
	r, eng := newIncidentAdmissionReconciler(t, 5)
	r.shadowRecoveryPending.Store(true)

	err := r.AdmitIncidentEvent(context.Background(), incidentTestEvent("01HZSHADOW"))

	assert.ErrorIs(t, err, webhook.ErrTicketsNotReady)
	assert.Zero(t, eng.buildCalled)
}

// TestAdmitIncidentEventInProgressAtCapacity checks that an incident event
// delivered again while its run is in progress is accepted at the limit: it
// launches nothing, so incident.io is not told to keep retrying it.
func TestAdmitIncidentEventInProgressAtCapacity(t *testing.T) {
	r, eng := newIncidentAdmissionReconciler(t, 1)
	evt := incidentTestEvent("01HZREDELIVERED")
	require.NoError(t, r.AdmitIncidentEvent(context.Background(), evt))

	err := r.AdmitIncidentEvent(context.Background(), evt)

	assert.NoError(t, err)
	assert.Equal(t, 1, eng.buildCalled, "the redelivered incident launches nothing")
}

// TestCheckAdmissionReportsInProgress checks that work whose run is in
// progress is reported as such, even before recovery and at the limit, so
// the Admit functions accept it without a second launch decision that a
// run ending in between could turn into an unchecked launch.
func TestCheckAdmissionReportsInProgress(t *testing.T) {
	r, _ := newIncidentAdmissionReconciler(t, 1)
	evt := incidentTestEvent("01HZINPROGRESS")
	require.NoError(t, r.AdmitIncidentEvent(context.Background(), evt))
	r.jobsRecovered.Store(false)

	inProgress, err := r.checkAdmission(incidentIdempotencyKey(evt))

	require.NoError(t, err)
	assert.True(t, inProgress)

	inProgress, err = r.checkAdmission(incidentIdempotencyKey(incidentTestEvent("01HZNEW")))

	assert.ErrorIs(t, err, webhook.ErrTicketsNotReady)
	assert.False(t, inProgress)
}
