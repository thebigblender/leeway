package rollout

import (
	"context"
	"errors"
	"testing"
	"time"
)

type drainRuntimeStub struct {
	count   int
	probes  int
	retired []Backend
	forced  bool
	err     error
}

func (r *drainRuntimeStub) InFlight(context.Context, Backend) (int, error) {
	r.probes++
	return r.count, nil
}

func (r *drainRuntimeStub) Retire(_ context.Context, backend Backend, force bool) error {
	r.retired = append(r.retired, backend)
	r.forced = force
	return r.err
}

func TestDrainAfterTerminalRouteConfirmation(t *testing.T) {
	for _, phase := range []Phase{Promoted, Aborted} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := t.Context()
			old := Plan{
				Revision: 3, Phase: Canary50, Weights: weightsFor(Canary50),
				Stable: Backend{Name: "stable", Version: "v1"}, Candidate: Backend{Name: "new", Version: "v2"},
			}
			plan := old
			plan.Revision++
			plan.Phase, plan.Weights = phase, weightsFor(phase)
			store := &memoryStore{state: State{Desired: plan, Confirmed: &old}}
			router := &testRouter{active: old.Route()}
			runtime := &drainRuntimeStub{count: 1}
			candidateRuntime := &testRuntime{candidate: Candidate{ID: "id", Name: "new", Running: true, Ready: true}}
			c := NewController(store, router, candidateRuntime, "image", runtime, time.Minute)
			step := func() {
				t.Helper()
				if err := c.Reconcile(ctx, nil); err != nil {
					t.Fatal(err)
				}
			}

			step()
			if store.state.Drain != nil || runtime.probes != 0 || len(runtime.retired) != 0 {
				t.Fatal("drain started before route confirmation")
			}
			step()
			want := old.Stable
			if phase == Aborted {
				want = old.Candidate
			}
			drain := store.state.Drain
			if !drain.pending() || drain.Backend != want || drain.Deadline.IsZero() {
				t.Fatalf("expected persisted drain for %+v, got %+v", want, drain)
			}

			step()
			if len(runtime.retired) != 0 {
				t.Fatal("cleanup started while a request was active")
			}
			if _, err := c.Command(ctx, "start", plan.Revision, "v3"); !errors.Is(err, ErrConflict) {
				t.Fatalf("start during drain returned %v", err)
			}
			runtime.count = 0
			step()
			if drain.Outcome != Drained || drain.CompletedAt == nil || runtime.forced ||
				len(runtime.retired) != 1 || runtime.retired[0] != want {
				t.Fatalf("expected graceful cleanup of %+v, got %+v and %+v", want, drain, runtime)
			}
		})
	}
}

func TestExpiredDrainResumesAndRetriesCleanup(t *testing.T) {
	ctx := t.Context()
	plan := Plan{
		Revision: 4, Phase: Aborted, Weights: weightsFor(Aborted),
		Stable: Backend{Name: "stable", Version: "v1"}, Candidate: Backend{Name: "new", Version: "v2"},
	}
	deadline := time.Now().Add(-time.Second)
	drain := &Drain{Revision: plan.Revision, Backend: plan.Candidate, Deadline: deadline}
	store := &memoryStore{state: State{Desired: plan, Confirmed: &plan, Drain: drain}}
	router := &testRouter{active: plan.Route()}
	runtime := &drainRuntimeStub{err: errors.New("Docker unavailable")}

	c := NewController(store, router, nil, "image", runtime, time.Minute)
	if err := c.Reconcile(ctx, nil); err == nil || !drain.pending() {
		t.Fatalf("failed cleanup should remain pending: drain %+v, error %v", drain, err)
	}
	runtime.err = nil
	c = NewController(store, router, nil, "image", runtime, time.Hour)
	if err := c.Reconcile(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if runtime.probes != 0 || !runtime.forced || len(runtime.retired) != 2 ||
		drain.Outcome != TimedOut || drain.CompletedAt == nil || !drain.Deadline.Equal(deadline) {
		t.Fatalf("expected retry of persisted expired drain, got %+v and %+v", drain, runtime)
	}
}
