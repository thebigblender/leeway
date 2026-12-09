package rollout

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestEvaluate(t *testing.T) {
	bucket := func(lower, upper float64) *Percentile { return &Percentile{Lower: lower, Upper: &upper} }
	fast, slow := bucket(0, .005), bucket(.25, .5)
	for _, tt := range []struct {
		name, reason      string
		stable, candidate *Sample
		want              DecisionAction
	}{
		{"missing", "missing_or_invalid_samples", nil, nil, Hold},
		{"sparse", "insufficient_requests", &Sample{Requests: 500}, &Sample{Requests: 5}, Hold},
		{"error", "candidate_error_regression", &Sample{Requests: 500}, &Sample{Requests: 500, Errors: 100}, Rollback},
		{"shared errors", "shared_incident", &Sample{Requests: 500, Errors: 40}, &Sample{Requests: 500, Errors: 100}, Hold},
		{"latency sparse", "insufficient_latency_samples", &Sample{Requests: 300}, &Sample{Requests: 300}, Hold},
		{"latency", "candidate_p95_regression",
			&Sample{Requests: 500, LatencyRequests: 500, P95: fast},
			&Sample{Requests: 500, LatencyRequests: 500, P95: slow}, Rollback},
		{"shared latency", "shared_incident",
			&Sample{Requests: 500, LatencyRequests: 500, P95: slow},
			&Sample{Requests: 500, LatencyRequests: 500, P95: slow}, Hold},
		{"unclear", "inconclusive_comparison",
			&Sample{Requests: 500, LatencyRequests: 500, P95: fast},
			&Sample{Requests: 500, LatencyRequests: 500, Errors: 8, P95: fast}, Hold},
		{"healthy with slow p99", "within_error_and_latency_margins",
			&Sample{Requests: 500, LatencyRequests: 500, P95: fast},
			&Sample{Requests: 500, LatencyRequests: 500, P95: fast, P99: slow}, Advance},
	} {
		t.Run(tt.name, func(t *testing.T) {
			action, reason, _ := Evaluate(DefaultEvaluation(), Evidence{Stable: tt.stable, Candidate: tt.candidate})
			if action != tt.want || reason != tt.reason {
				t.Fatalf("got %s (%s), want %s (%s)", action, reason, tt.want, tt.reason)
			}
		})
	}
}

type measurementStub struct {
	calls int
	last  Evidence
	err   error
}

func (*measurementStub) PublishTargets(Plan) error { return nil }
func (m *measurementStub) Measure(_ context.Context, _ Plan, start, end time.Time) (Evidence, error) {
	m.calls++
	m.last = Evidence{Start: start, End: end}
	return m.last, m.err
}

func (s *memoryStore) SaveDecision(_ context.Context, decision Decision, plan *Plan) error {
	if s.state.Desired.Revision != decision.Revision || s.state.Confirmed.Revision != decision.ConfirmedRevision {
		return ErrConflict
	}
	s.state.Decision = &decision
	if plan != nil {
		s.state.Desired = *plan
	}
	return nil
}

func TestFreshWindowAndIndependentHealthRollback(t *testing.T) {
	config := DefaultEvaluation()
	now := time.Now()
	confirmedAt := now.Add(-config.Window - time.Second)
	plan := Plan{Revision: 2, Phase: Canary10, Weights: weightsFor(Canary10), RolloutID: "new",
		Candidate: Backend{Name: "new"}, Stable: Backend{Name: "stable"}, Evaluation: &config}
	store := &memoryStore{state: State{Desired: plan, Confirmed: &plan, ConfirmedAt: &confirmedAt}}
	router := &testRouter{active: plan.Route()}
	runtime := &testRuntime{candidate: Candidate{ID: "id", Name: "new", RolloutID: "new", Ready: true}}
	measurement := &measurementStub{}
	controller := NewController(store, router, runtime, "image", nil, time.Minute)
	controller.ConfigureEvaluation(measurement, store, &config)
	for range 2 {
		if err := controller.Reconcile(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if measurement.calls != 1 || measurement.last.Start.Before(confirmedAt) ||
		store.state.Decision.Action != Hold {
		t.Fatalf("expected one post-confirmation comparison and hold, got %+v", store.state.Decision)
	}
	runtime.candidate.Ready = false
	store.state.Desired = advancePlan(plan) // Candidate fails during a pending advance.
	router.active = Route{}
	if err := controller.Reconcile(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if store.state.Desired.Phase != Aborted || store.state.Decision.Reason != "candidate_unhealthy" ||
		store.state.Decision.ConfirmedRevision != 2 || store.state.Decision.Revision != 3 ||
		measurement.calls != 1 {
		t.Fatalf("health must interrupt pending advance despite missing measurements: %+v", store.state)
	}
}

func TestPrometheusOutageHoldsHealthyCandidate(t *testing.T) {
	config := DefaultEvaluation()
	confirmedAt := time.Now().Add(-config.Window - time.Second)
	plan := Plan{Revision: 2, Phase: Canary10, Weights: weightsFor(Canary10), RolloutID: "new",
		Candidate: Backend{Name: "new"}, Stable: Backend{Name: "stable"}, Evaluation: &config}
	store := &memoryStore{state: State{Desired: plan, Confirmed: &plan, ConfirmedAt: &confirmedAt}}
	runtime := &testRuntime{candidate: Candidate{ID: "id", Name: "new", RolloutID: "new", Ready: true}}
	measurement := &measurementStub{err: errors.New("Prometheus unreachable")}
	controller := NewController(store, &testRouter{active: plan.Route()}, runtime, "image", nil, time.Minute)
	controller.ConfigureEvaluation(measurement, store, &config)
	if err := controller.Reconcile(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if store.state.Desired.Revision != plan.Revision || store.state.Decision.Action != Hold ||
		store.state.Decision.Reason != "measurements_unavailable" {
		t.Fatalf("expected a hold with the same traffic split, got %+v", store.state)
	}
}
