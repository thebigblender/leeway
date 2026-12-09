package prommeasurement

import (
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/prometheus/common/model"

	"github.com/thebigblender/leeway/internal/rollout"
)

type bucket struct {
	bound float64
	count int64
}

func summarize(matrix model.Matrix, role string, backend rollout.Backend, start, end time.Time) *rollout.Sample {
	series := make(map[string][]model.SamplePair)
	buckets := make(map[float64][]model.SamplePair)
	for _, stream := range matrix {
		labels := stream.Metric
		if string(labels["role"]) != role || string(labels["instance"]) != backend.Name+":8000" {
			continue
		}
		name := string(labels[model.MetricNameLabel])
		switch name {
		case "up", "process_start_time_seconds":
		case "demo_work_requests_total":
			if string(labels["version"]) != backend.Version {
				return nil
			}
			name = string(labels["status"])
			if name != "200" && name != "500" {
				return nil // The trusted demo emits these two statuses.
			}
		case "demo_work_duration_seconds_bucket":
			bound, err := strconv.ParseFloat(string(labels["le"]), 64)
			if string(labels["version"]) != backend.Version || err != nil || bound <= 0 || math.IsNaN(bound) || buckets[bound] != nil {
				return nil
			}
			buckets[bound] = stream.Values
			continue
		default:
			continue
		}
		if _, exists := series[name]; exists {
			return nil
		}
		series[name] = stream.Values
	}
	up := series["up"]
	if !covered(up, start, end) || !sameProcess(up, series["process_start_time_seconds"]) {
		return nil
	}
	okCount, ok := delta(up, series["200"])
	errorCount, valid := delta(up, series["500"])
	if !ok || !valid {
		return nil
	}
	sample := &rollout.Sample{
		First: up[0].Timestamp.Time(), Last: up[len(up)-1].Timestamp.Time(),
		Requests: okCount + errorCount, Errors: errorCount,
	}

	// Preserve valid error evidence even when latency telemetry is incomplete.
	histogram := make([]bucket, 0, len(buckets))
	for bound, pairs := range buckets {
		count, ok := delta(up, pairs)
		if !ok {
			return sample
		}
		histogram = append(histogram, bucket{bound, count})
	}
	slices.SortFunc(histogram, func(a, b bucket) int {
		switch {
		case a.bound < b.bound:
			return -1
		case a.bound > b.bound:
			return 1
		default:
			return 0
		}
	})
	if len(histogram) < 2 || !math.IsInf(histogram[len(histogram)-1].bound, 1) {
		return sample
	}
	for i := 1; i < len(histogram); i++ {
		if histogram[i].count < histogram[i-1].count {
			return sample
		}
	}
	sample.LatencyRequests = histogram[len(histogram)-1].count
	sample.P95 = percentile(histogram, sample.LatencyRequests, .95)
	sample.P99 = percentile(histogram, sample.LatencyRequests, .99)
	return sample
}

func covered(up []model.SamplePair, start, end time.Time) bool {
	maxGap := ScrapeInterval + ScrapeInterval/2
	if len(up) < 2 || !up[0].Timestamp.Time().After(start) ||
		up[0].Timestamp.Time().Sub(start) > maxGap ||
		up[len(up)-1].Timestamp.Time().After(end) ||
		end.Sub(up[len(up)-1].Timestamp.Time()) > maxGap {
		return false
	}
	for i, point := range up {
		if point.Value != 1 || (i > 0 &&
			(!point.Timestamp.After(up[i-1].Timestamp) || point.Timestamp.Sub(up[i-1].Timestamp) > maxGap)) {
			return false
		}
	}
	return true
}

func sameProcess(up, started []model.SamplePair) bool {
	if len(up) != len(started) || len(started) == 0 {
		return false
	}
	start := float64(started[0].Value)
	if start <= 0 || math.IsInf(start, 0) || math.IsNaN(start) {
		return false
	}
	for i, p := range started {
		if p.Timestamp != up[i].Timestamp || float64(p.Value) != start {
			return false
		}
	}
	return true
}

func delta(up, values []model.SamplePair) (int64, bool) {
	if len(up) != len(values) || len(values) < 2 {
		return 0, false
	}
	var previous float64
	for i, point := range values {
		n := float64(point.Value)
		if point.Timestamp != up[i].Timestamp || math.IsNaN(n) || n < previous || n > 1<<53 || math.Trunc(n) != n {
			return 0, false
		}
		previous = n
	}
	return int64(previous - float64(values[0].Value)), true
}

func percentile(histogram []bucket, total int64, quantile float64) *rollout.Percentile {
	if total == 0 {
		return nil
	}
	rank := quantile * float64(total)
	var lower float64
	var previous int64
	for _, b := range histogram {
		if float64(b.count) >= rank {
			if math.IsInf(b.bound, 1) {
				return &rollout.Percentile{Estimate: lower, Lower: lower}
			}
			fraction := (rank - float64(previous)) / float64(b.count-previous)
			return &rollout.Percentile{
				Estimate: lower + (b.bound-lower)*fraction, Lower: lower, Upper: &b.bound,
			}
		}
		lower, previous = b.bound, b.count
	}
	return nil
}
