package rollout

import "context"

// Runtime is the container lifecycle the rollout controller can exercise with
// either Docker or a fake in tests.
type Runtime interface {
	PullImage(ctx context.Context, reference string) error
	CreateCandidate(ctx context.Context, spec CandidateSpec) (string, error)
	StartCandidate(ctx context.Context, id string) error
	InspectCandidate(ctx context.Context, id string) (Candidate, error)
	ListCandidates(ctx context.Context) ([]CandidateRef, error)
	RemoveCandidate(ctx context.Context, id string) error
}

type CandidateSpec struct {
	Name      string
	Image     string
	Version   string
	RolloutID string
}

type Candidate struct {
	ID        string
	Name      string
	RolloutID string
	Running   bool
	Ready     bool
}

// CandidateRef is a discovery result. Use InspectCandidate for current state.
type CandidateRef struct {
	ID        string
	RolloutID string
}
