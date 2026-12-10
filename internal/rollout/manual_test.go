package rollout

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/containerd/errdefs"
)

type memoryStore struct{ state State }

func (s *memoryStore) Load(context.Context) (State, error) { return s.state, nil }

func (s *memoryStore) SaveDesired(_ context.Context, revision int64, plan Plan, _ string) error {
	if s.state.Desired.Revision != revision {
		return ErrConflict
	}
	s.state.Desired = plan
	return nil
}

func (s *memoryStore) Confirm(_ context.Context, plan Plan, drainTimeout time.Duration) error {
	if s.state.Desired.Revision != plan.Revision {
		return ErrConflict
	}
	s.state.Confirmed = &plan
	if backend, ok := plan.RetiredBackend(); ok {
		s.state.Drain = &Drain{Revision: plan.Revision, Backend: backend, Deadline: time.Now().Add(drainTimeout)}
	}
	return nil
}

func (s *memoryStore) CompleteDrain(_ context.Context, revision int64, outcome DrainOutcome) error {
	if s.state.Drain == nil || s.state.Drain.Revision != revision {
		return ErrConflict
	}
	now := time.Now()
	s.state.Drain.CompletedAt = &now
	s.state.Drain.Outcome = outcome
	return nil
}

type testRouter struct {
	active  Route
	applies int
}

func (r *testRouter) Apply(route Route) error {
	r.applies++
	r.active = route
	return nil
}

func (r *testRouter) Matches(_ context.Context, route Route) (bool, error) {
	return r.active == route, nil
}

type testRuntime struct {
	Runtime
	candidate Candidate
	inspect   func()
}

func (r *testRuntime) InspectCandidate(_ context.Context, _ string) (Candidate, error) {
	if r.inspect != nil {
		r.inspect()
	}
	if r.candidate.ID == "" {
		return Candidate{}, errdefs.ErrNotFound
	}
	return r.candidate, nil
}
func (r *testRuntime) PullImage(context.Context, string) error { return nil }
func (r *testRuntime) CreateCandidate(_ context.Context, spec CandidateSpec) (string, error) {
	r.candidate = Candidate{ID: "container", Name: spec.Name, RolloutID: spec.RolloutID}
	return r.candidate.ID, nil
}
func (r *testRuntime) StartCandidate(context.Context, string) error {
	r.candidate.Running = true
	return nil
}

func TestRestartConfirmsAlreadyServingRevision(t *testing.T) {
	ctx := context.Background()
	baseline := Plan{Revision: 1, Phase: Idle, Stable: Backend{Name: "stable", Version: "v1"}, Weights: Weights{Stable: 100}}
	store := &memoryStore{state: State{Desired: baseline, Confirmed: &baseline}}
	router := &testRouter{active: baseline.Route()}
	runtime := &testRuntime{}
	controller := NewController(store, router, runtime, "approved-image", nil, time.Minute)
	plan, err := controller.Command(ctx, "start", 1, "v2")
	if err != nil {
		t.Fatal(err)
	}
	reconcile := func() {
		t.Helper()
		if err := controller.Reconcile(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	reconcile() // Pull and create.
	reconcile() // Start.
	reconcile() // Still waiting for Docker health.
	if router.applies != 0 || store.state.Confirmed.Revision != 1 {
		t.Fatalf("traffic moved before readiness: route %+v, state %+v", router.active, store.state)
	}
	runtime.candidate.Ready = true
	reconcile() // Apply, with confirmation leaving a separate crash window.
	if router.active != plan.Route() || store.state.Confirmed.Revision != 1 {
		t.Fatalf("expected live but pending route: route %+v, state %+v", router.active, store.state)
	}
	controller = NewController(store, router, nil, "approved-image", nil, time.Minute)
	reconcile()
	if store.state.Confirmed.Revision != 2 || router.applies != 1 {
		t.Fatalf("restart should confirm revision 2 without a second apply: route %+v, state %+v", router.active, store.state)
	}
}

func TestAbortSupersedesInProgressAdvance(t *testing.T) {
	ctx := context.Background()
	canary := Plan{
		Revision: 2, Phase: Canary10, Weights: Weights{90, 10},
		Stable: Backend{"stable", "v1"}, Candidate: Backend{"new", "v2"}, RolloutID: "new",
	}
	store := &memoryStore{state: State{Desired: canary, Confirmed: &canary}}
	router := &testRouter{active: canary.Route()}
	inspecting := make(chan struct{})
	resume := make(chan struct{})
	runtime := &testRuntime{
		candidate: Candidate{ID: "container", Name: "new", RolloutID: "new", Running: true, Ready: true},
		inspect:   func() { close(inspecting); <-resume },
	}
	controller := NewController(store, router, runtime, "approved-image", nil, time.Minute)
	advance, err := controller.Command(ctx, "advance", 2, "")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- controller.Reconcile(ctx, nil) }()
	<-inspecting

	abort, err := controller.Command(ctx, "abort", advance.Revision, "")
	close(resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if router.applies != 0 {
		t.Fatalf("superseded advance wrote route %+v", router.active)
	}
	for _, revision := range []int64{advance.Revision, abort.Revision} {
		if _, err := controller.Command(ctx, "advance", revision, ""); !errors.Is(err, ErrConflict) {
			t.Fatalf("advance at revision %d during pending abort returned %v", revision, err)
		}
	}
	for range 2 {
		if err := controller.Reconcile(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	if store.state.Confirmed.Revision != abort.Revision || router.active.Weights != (Weights{Stable: 100}) {
		t.Fatalf("abort did not confirm stable-only traffic: route %+v, state %+v", router.active, store.state)
	}
}
