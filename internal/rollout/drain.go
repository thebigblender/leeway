package rollout

import (
	"context"
	"fmt"
	"time"
)

// DrainRuntime observes and cleans up a backend without going through the
// traffic router, which has already stopped sending requests to it.
type DrainRuntime interface {
	InFlight(context.Context, Backend) (int, error)
	Retire(context.Context, Backend, bool) error
}

type DrainOutcome string

const (
	Drained  DrainOutcome = "drained"
	TimedOut DrainOutcome = "timed_out"
)

type Drain struct {
	Revision    int64        `json:"revision"`
	Backend     Backend      `json:"backend"`
	Deadline    time.Time    `json:"deadline"`
	CompletedAt *time.Time   `json:"completed_at,omitempty"`
	Outcome     DrainOutcome `json:"outcome,omitempty"`
}

func (d *Drain) pending() bool { return d != nil && d.CompletedAt == nil }

// RetiredBackend returns the destination to drain after the terminal route
// has been confirmed. The previous stable still serves on abort.
func (p Plan) RetiredBackend() (Backend, bool) {
	switch p.Phase {
	case Promoted:
		return p.Stable, true
	case Aborted:
		return p.Candidate, true
	default:
		return Backend{}, false
	}
}

func (c *Controller) reconcileDrain(ctx context.Context, state State) error {
	drain := state.Drain
	if !drain.pending() {
		return nil
	}
	retired, ok := state.Desired.RetiredBackend()
	weights := state.Desired.Weights
	if !ok || drain.Revision != state.Desired.Revision || drain.Backend != retired ||
		retired.Name == "" || state.Desired.Stable.Name == state.Desired.Candidate.Name ||
		weights != weightsFor(state.Desired.Phase) {
		return fmt.Errorf("drain target does not match confirmed revision %d", state.Desired.Revision)
	}

	outcome := TimedOut
	if time.Now().Before(drain.Deadline) {
		probeCtx, cancel := context.WithDeadline(ctx, drain.Deadline)
		count, err := c.drainRuntime.InFlight(probeCtx, drain.Backend)
		cancel()
		if time.Now().Before(drain.Deadline) {
			if err != nil {
				return fmt.Errorf("observe retired backend %s: %w", drain.Backend.Name, err)
			}
			if count > 0 {
				return nil
			}
			outcome = Drained
		}
	}

	// A pending drain blocks start. The reconciler is the only route writer,
	// so no command can put the retired backend back in service here.
	if err := c.drainRuntime.Retire(ctx, drain.Backend, outcome == TimedOut); err != nil {
		return fmt.Errorf("retire backend %s: %w", drain.Backend.Name, err)
	}
	return c.store.CompleteDrain(ctx, drain.Revision, outcome)
}
