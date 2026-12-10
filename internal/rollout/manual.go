package rollout

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
)

type Phase string

const (
	Idle     Phase = "idle"
	Canary10 Phase = "canary_10"
	Canary50 Phase = "canary_50"
	Promoted Phase = "promoted"
	Aborted  Phase = "aborted"
)

type Backend struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type Plan struct {
	Revision   int64             `json:"revision"`
	Phase      Phase             `json:"phase"`
	Stable     Backend           `json:"stable"`
	Candidate  Backend           `json:"candidate"`
	RolloutID  string            `json:"rollout_id,omitempty"`
	Image      string            `json:"image,omitempty"`
	Weights    Weights           `json:"weights"`
	Evaluation *EvaluationConfig `json:"evaluation,omitempty"`
}

type Route struct {
	Revision  int64
	Stable    Backend
	Candidate Backend
	Weights   Weights
}

type Weights struct {
	Stable    int `json:"stable"`
	Candidate int `json:"candidate"`
}

func weightsFor(phase Phase) Weights {
	var candidateWeight int
	switch phase {
	case Canary10:
		candidateWeight = 10
	case Canary50:
		candidateWeight = 50
	case Promoted:
		candidateWeight = 100
	}
	return Weights{100 - candidateWeight, candidateWeight}
}

func (p Plan) Route() Route {
	return Route{Revision: p.Revision, Stable: p.Stable, Candidate: p.Candidate, Weights: p.Weights}
}

type State struct {
	Desired     Plan       `json:"desired"`
	Confirmed   *Plan      `json:"confirmed"`
	ConfirmedAt *time.Time `json:"confirmed_at"`
	Drain       *Drain     `json:"drain,omitempty"`
	Decision    *Decision  `json:"decision,omitempty"`
}

type Store interface {
	Load(context.Context) (State, error)
	SaveDesired(context.Context, int64, Plan, string) error
	Confirm(context.Context, Plan, time.Duration) error
	CompleteDrain(context.Context, int64, DrainOutcome) error
}

type Router interface {
	Apply(Route) error
	Matches(context.Context, Route) (bool, error)
}

var ErrConflict = errors.New("rollout conflict")

type Controller struct {
	store        Store
	router       Router
	runtime      Runtime
	image        string
	drainRuntime DrainRuntime
	drainTimeout time.Duration
	measurement  Measurement
	decisions    DecisionStore
	evaluation   *EvaluationConfig

	// Serialize intent commits with route publication and confirmation.
	// Docker operations run outside this lock so an abort can supersede them.
	mu sync.Mutex
}

func NewController(store Store, router Router, runtime Runtime, image string, drainRuntime DrainRuntime, drainTimeout time.Duration) *Controller {
	return &Controller{store: store, router: router, runtime: runtime, image: image, drainRuntime: drainRuntime, drainTimeout: drainTimeout}
}

func (c *Controller) Status(ctx context.Context) (State, error) {
	return c.store.Load(ctx)
}

func (c *Controller) Command(ctx context.Context, action string, revision int64, version string) (Plan, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	state, err := c.store.Load(ctx)
	if err != nil {
		return Plan{}, err
	}
	next := state.Desired
	if revision != next.Revision {
		return Plan{}, fmt.Errorf("%w: current desired revision is %d", ErrConflict, next.Revision)
	}
	pending := state.Confirmed == nil || state.Confirmed.Revision != revision
	active := isCanary(next.Phase)
	next.Revision++

	switch action {
	case "start":
		if pending || active {
			return Plan{}, fmt.Errorf("%w: start requires a confirmed idle, promoted, or aborted rollout", ErrConflict)
		}
		if state.Drain.pending() {
			return Plan{}, fmt.Errorf("%w: wait for revision %d to finish draining", ErrConflict, state.Drain.Revision)
		}
		if next.Phase == Promoted {
			next.Stable = next.Candidate
		}
		if version == next.Stable.Version {
			return Plan{}, fmt.Errorf("%w: candidate version must differ from stable", ErrConflict)
		}
		next.Phase = Canary10
		next.RolloutID = "leeway-" + strings.ToLower(rand.Text())
		next.Candidate = Backend{Name: next.RolloutID, Version: version}
		next.Image = c.image
		next.Evaluation = c.evaluation
	case "advance":
		if pending || !active {
			return Plan{}, fmt.Errorf("%w: advance requires a confirmed 10%% or 50%% canary", ErrConflict)
		}
		next = advancePlan(state.Desired)
	case "abort":
		// A promotion request can still be superseded until confirmed.
		if !active && !(pending && next.Phase == Promoted) {
			return Plan{}, fmt.Errorf("%w: abort requires an active rollout", ErrConflict)
		}
		next.Phase = Aborted
	default:
		return Plan{}, fmt.Errorf("unknown rollout action %q", action)
	}
	next.Weights = weightsFor(next.Phase)
	return next, c.store.SaveDesired(ctx, revision, next, action)
}

// Reconcile is called by one worker. beforeConfirm is an optional demo hook
// invoked only after Traefik reports the desired route active.
func (c *Controller) Reconcile(ctx context.Context, beforeConfirm func(Plan) bool) error {
	state, err := c.store.Load(ctx)
	if err != nil {
		return err
	}
	plan := state.Desired
	if c.measurement != nil {
		publishErr := c.measurement.PublishTargets(plan)
		if changed, err := c.assess(ctx, state, publishErr); changed || err != nil {
			return err
		}
	}
	route := plan.Route()
	pending := state.Confirmed == nil || state.Confirmed.Revision != plan.Revision
	matches, err := c.router.Matches(ctx, route)
	if err != nil {
		return err
	}

	if !matches && pending && route.Weights.Candidate > 0 {
		ready, err := c.ensureCandidate(ctx, plan)
		if err != nil || !ready {
			return err
		}
	}

	if matches && !pending {
		return c.reconcileDrain(ctx, state)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	current, err := c.store.Load(ctx)
	if err != nil || current.Desired.Revision != plan.Revision {
		return err
	}
	if !matches {
		return c.router.Apply(route)
	}
	if beforeConfirm != nil && !beforeConfirm(plan) {
		return nil
	}
	return c.store.Confirm(ctx, plan, c.drainTimeout)
}

func (c *Controller) ensureCandidate(ctx context.Context, plan Plan) (bool, error) {
	candidate, err := c.runtime.InspectCandidate(ctx, plan.Candidate.Name)
	if errdefs.IsNotFound(err) {
		if err := c.runtime.PullImage(ctx, plan.Image); err != nil {
			return false, err
		}
		_, err := c.runtime.CreateCandidate(ctx, CandidateSpec{
			Name: plan.Candidate.Name, Image: plan.Image,
			Version: plan.Candidate.Version, RolloutID: plan.RolloutID,
		})
		return false, err
	}
	if err != nil {
		return false, err
	}
	if candidate.RolloutID != plan.RolloutID || candidate.Name != plan.Candidate.Name {
		return false, fmt.Errorf("Docker returned a different candidate for %s", plan.RolloutID)
	}
	if !candidate.Running {
		return false, c.runtime.StartCandidate(ctx, candidate.ID)
	}
	return candidate.Ready, nil
}
