package rollout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/containerd/errdefs"
)

type EvaluationConfig struct {
	Window      time.Duration `json:"window_ns"`
	Deadline    time.Duration `json:"deadline_ns"`
	MinRequests int64         `json:"min_requests"`
	MinLatency  int64         `json:"min_latency_requests"`
	ErrorMargin float64       `json:"error_margin"`
	SharedError float64       `json:"shared_error_rate"`
	P95Margin   float64       `json:"p95_margin_seconds"`
	SharedP95   float64       `json:"shared_p95_seconds"`
}

func DefaultEvaluation() EvaluationConfig {
	return EvaluationConfig{
		Window: 30 * time.Second, Deadline: 3 * time.Minute,
		MinRequests: 200, MinLatency: 400, ErrorMargin: .02, SharedError: .05,
		P95Margin: .10, SharedP95: .25,
	}
}

type Percentile struct {
	Estimate float64  `json:"estimate_seconds"`
	Lower    float64  `json:"bucket_lower_seconds"`
	Upper    *float64 `json:"bucket_upper_seconds,omitempty"`
}

type Sample struct {
	First           time.Time   `json:"first_scrape"`
	Last            time.Time   `json:"last_scrape"`
	Requests        int64       `json:"requests"`
	Errors          int64       `json:"errors_5xx"`
	LatencyRequests int64       `json:"latency_requests"`
	P95             *Percentile `json:"p95,omitempty"`
	P99             *Percentile `json:"p99,omitempty"`
}

type Evidence struct {
	Start     time.Time `json:"window_start"`
	End       time.Time `json:"window_end"`
	Stable    *Sample   `json:"stable,omitempty"`
	Candidate *Sample   `json:"candidate,omitempty"`
}

type Measurement interface {
	PublishTargets(Plan) error
	Measure(context.Context, Plan, time.Time, time.Time) (Evidence, error)
}

type DecisionAction string

const (
	Hold     DecisionAction = "hold"
	Pause    DecisionAction = "pause"
	Advance  DecisionAction = "advance"
	Rollback DecisionAction = "rollback"
)

type Interval struct {
	Lower float64 `json:"lower"`
	Upper float64 `json:"upper"`
}

type Decision struct {
	Revision          int64            `json:"revision"`
	ConfirmedRevision int64            `json:"confirmed_revision"`
	RolloutID         string           `json:"rollout_id"`
	Action            DecisionAction   `json:"action"`
	Reason            string           `json:"reason"`
	At                time.Time        `json:"at"`
	Deadline          time.Time        `json:"deadline"`
	Config            EvaluationConfig `json:"thresholds"`
	Evidence          *Evidence        `json:"evidence,omitempty"`
	ErrorDiff         *Interval        `json:"error_rate_difference_95ci,omitempty"`
}

type DecisionStore interface {
	SaveDecision(context.Context, Decision, *Plan) error
}

// ConfigureEvaluation sets the policy for future starts. Each rollout stores
// its policy with its plan so a restart cannot change its checkpoint schedule.
func (c *Controller) ConfigureEvaluation(measurement Measurement, store DecisionStore, config *EvaluationConfig) {
	c.measurement, c.decisions, c.evaluation = measurement, store, config
}

func isCanary(phase Phase) bool { return phase == Canary10 || phase == Canary50 }

func advancePlan(plan Plan) Plan {
	plan.Revision++
	if plan.Phase == Canary10 {
		plan.Phase = Canary50
	} else {
		plan.Phase = Promoted
	}
	plan.Weights = weightsFor(plan.Phase)
	return plan
}

// assess runs independently of the proxy's /version probe. An unhealthy
// candidate can make that probe fail, which must not prevent rollback.
func (c *Controller) assess(ctx context.Context, state State, publishErr error) (bool, error) {
	plan := state.Desired
	if plan.Evaluation == nil || state.Confirmed == nil || state.ConfirmedAt == nil ||
		!isCanary(state.Confirmed.Phase) || state.Confirmed.RolloutID != plan.RolloutID ||
		plan.Phase == Aborted {
		return false, nil
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	config := *plan.Evaluation
	deadline := state.ConfirmedAt.Add(config.Deadline)
	decision := Decision{
		Revision: plan.Revision, ConfirmedRevision: state.Confirmed.Revision, RolloutID: plan.RolloutID,
		Deadline: deadline, Config: config,
	}

	candidate, healthErr := c.runtime.InspectCandidate(ctx, plan.Candidate.Name)
	if errdefs.IsNotFound(healthErr) || (healthErr == nil && candidate.Name == plan.Candidate.Name &&
		candidate.RolloutID == plan.RolloutID && !candidate.Ready) {
		decision.Action, decision.Reason = Rollback, "candidate_unhealthy"
		return c.recordDecision(ctx, decision, plan)
	}
	if state.Confirmed.Revision != plan.Revision {
		return false, nil
	}
	if healthErr == nil && (candidate.Name != plan.Candidate.Name || candidate.RolloutID != plan.RolloutID) {
		healthErr = fmt.Errorf("candidate identity mismatch")
	}
	previous := state.Decision
	splitStart := *state.ConfirmedAt
	if previous != nil && previous.Revision == plan.Revision {
		if previous.Action == Pause {
			return false, nil
		}
		if previous.Evidence != nil {
			splitStart = previous.Evidence.End
		}
	}
	if !now.Before(deadline) {
		decision.Action, decision.Reason = Pause, "evaluation_deadline"
		return c.recordDecision(ctx, decision, plan)
	}
	if now.Add(-config.Window).Before(splitStart) {
		return false, nil
	}

	start := now.Add(-config.Window)
	evidence := Evidence{Start: start, End: now}
	switch {
	case healthErr != nil:
		decision.Action, decision.Reason = Hold, "candidate_health_unavailable"
	case publishErr != nil:
		decision.Action, decision.Reason = Hold, "scrape_discovery_unavailable"
	default:
		// A matching revision must still be on the proxy before its samples
		// can authorize an advance or comparative rollback.
		matches, err := c.router.Matches(ctx, plan.Route())
		if err != nil || !matches {
			decision.Action, decision.Reason = Hold, "route_unverified"
			break
		}
		measureCtx, cancel := context.WithDeadline(ctx, deadline)
		sample, err := c.measurement.Measure(measureCtx, plan, start, now)
		cancel()
		if err != nil {
			decision.Action, decision.Reason = Hold, "measurements_unavailable"
			break
		}
		evidence = sample
		decision.Action, decision.Reason, decision.ErrorDiff = Evaluate(config, evidence)
	}
	decision.Evidence = &evidence
	if !time.Now().Before(deadline) {
		decision.Action, decision.Reason = Pause, "evaluation_deadline"
	}
	return c.recordDecision(ctx, decision, plan)
}

func (c *Controller) recordDecision(ctx context.Context, decision Decision, plan Plan) (bool, error) {
	var next *Plan
	switch decision.Action {
	case Advance:
		newPlan := advancePlan(plan)
		next = &newPlan
	case Rollback:
		plan.Revision++
		plan.Phase, plan.Weights = Aborted, weightsFor(Aborted)
		next = &plan
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	decision.At = time.Now().UTC()
	err := c.decisions.SaveDecision(ctx, decision, next)
	if errors.Is(err, ErrConflict) {
		return true, nil
	}
	return next != nil, err
}
