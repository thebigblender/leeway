package main

import (
	"context"
	"testing"

	"github.com/thebigblender/leeway/internal/rollout"
)

type fakeCandidateInspector struct {
	states []rollout.Candidate
	calls  int
}

func (f *fakeCandidateInspector) InspectCandidate(context.Context, string) (rollout.Candidate, error) {
	state := f.states[f.calls]
	f.calls++
	return state, nil
}

func TestWaitForCandidateRequiresReadiness(t *testing.T) {
	inspector := &fakeCandidateInspector{states: []rollout.Candidate{
		{Running: true},
		{Running: true, Ready: true},
	}}
	if err := waitForCandidate(context.Background(), inspector, "candidate"); err != nil || inspector.calls != 2 {
		t.Fatalf("wait did not observe readiness: %v after %d inspections", err, inspector.calls)
	}
}
