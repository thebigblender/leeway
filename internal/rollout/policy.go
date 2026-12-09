package rollout

import "math"

// Evaluate is a pure, per-checkpoint policy. Docker health is handled
// separately so telemetry loss cannot hide a failed candidate.
func Evaluate(config EvaluationConfig, evidence Evidence) (DecisionAction, string, *Interval) {
	s, c := evidence.Stable, evidence.Candidate
	if s == nil || c == nil {
		return Hold, "missing_or_invalid_samples", nil
	}
	if s.Requests < config.MinRequests || c.Requests < config.MinRequests {
		return Hold, "insufficient_requests", nil
	}

	stableRate := float64(s.Errors) / float64(s.Requests)
	candidateRate := float64(c.Errors) / float64(c.Requests)
	diff := differenceInterval(s.Errors, s.Requests, c.Errors, c.Requests)
	latencyReady := s.LatencyRequests >= config.MinLatency && c.LatencyRequests >= config.MinLatency &&
		s.P95 != nil && c.P95 != nil
	if (stableRate >= config.SharedError && candidateRate >= config.SharedError) ||
		(latencyReady && s.P95.Lower >= config.SharedP95 && c.P95.Lower >= config.SharedP95) {
		return Hold, "shared_incident", &diff
	}
	if diff.Lower > config.ErrorMargin {
		return Rollback, "candidate_error_regression", &diff
	}
	if !latencyReady {
		return Hold, "insufficient_latency_samples", &diff
	}
	if s.P95.Upper != nil && c.P95.Lower-*s.P95.Upper > config.P95Margin {
		return Rollback, "candidate_p95_regression", &diff
	}
	if diff.Upper > config.ErrorMargin || c.P95.Upper == nil ||
		*c.P95.Upper-s.P95.Lower > config.P95Margin {
		return Hold, "inconclusive_comparison", &diff
	}
	return Advance, "within_error_and_latency_margins", &diff
}

// Newcombe's hybrid Wilson interval for the difference of independent
// binomial proportions (candidate minus stable), at nominal 95% confidence.
func differenceInterval(stableErrors, stableTotal, candidateErrors, candidateTotal int64) Interval {
	ps, ls, us := wilson(stableErrors, stableTotal)
	pc, lc, uc := wilson(candidateErrors, candidateTotal)
	return Interval{pc - ps - math.Hypot(pc-lc, us-ps), pc - ps + math.Hypot(uc-pc, ps-ls)}
}

func wilson(events, total int64) (rate, lower, upper float64) {
	const z = 1.959963984540054
	n := float64(total)
	rate = float64(events) / n
	denominator := 1 + z*z/n
	center := (rate + z*z/(2*n)) / denominator
	radius := z * math.Sqrt(rate*(1-rate)/n+z*z/(4*n*n)) / denominator
	return rate, math.Max(0, center-radius), math.Min(1, center+radius)
}
