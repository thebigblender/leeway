package prommeasurement

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/prometheus/common/model"

	"github.com/thebigblender/leeway/internal/rollout"
)

// ScrapeInterval matches the rollout Prometheus configuration.
const ScrapeInterval = 2 * time.Second

type Adapter struct {
	Directory string
	API       string
}

type target struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

func (a *Adapter) PublishTargets(plan rollout.Plan) error {
	targets := make([]target, 0, 2)
	for _, backend := range []struct {
		name   string
		role   string
		weight int
	}{
		{plan.Stable.Name, "stable", plan.Weights.Stable},
		{plan.Candidate.Name, "candidate", plan.Weights.Candidate},
	} {
		if backend.weight > 0 {
			targets = append(targets, target{
				Targets: []string{backend.name + ":8000"},
				Labels:  map[string]string{"rollout_revision": strconv.FormatInt(plan.Revision, 10), "role": backend.role},
			})
		}
	}
	data, err := json.Marshal(targets)
	if err != nil {
		return err
	}
	path := filepath.Join(a.Directory, "targets.json")
	old, err := os.ReadFile(path)
	if err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	file, err := os.CreateTemp(a.Directory, ".targets-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := file.Chmod(0644); err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (a *Adapter) Measure(ctx context.Context, plan rollout.Plan, start, end time.Time) (rollout.Evidence, error) {
	evidence := rollout.Evidence{Start: start, End: end}
	query := fmt.Sprintf(`{job="leeway-rollout",rollout_revision="%d",__name__=~"up|process_start_time_seconds|demo_work_requests_total|demo_work_duration_seconds_bucket"}[%dms]`,
		plan.Revision, end.Sub(start).Milliseconds())
	params := url.Values{"query": {query}, "time": {end.Format(time.RFC3339Nano)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.API+"/api/v1/query?"+params.Encode(), nil)
	if err != nil {
		return evidence, err
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return evidence, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return evidence, fmt.Errorf("Prometheus returned %s", resp.Status)
	}
	var result struct {
		Status   string   `json:"status"`
		Warnings []string `json:"warnings"`
		Data     struct {
			Type   string       `json:"resultType"`
			Matrix model.Matrix `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&result); err != nil {
		return evidence, err
	}
	if result.Status != "success" || result.Data.Type != "matrix" || len(result.Warnings) > 0 {
		return evidence, fmt.Errorf("Prometheus did not return a complete sample matrix")
	}
	evidence.Stable = summarize(result.Data.Matrix, "stable", plan.Stable, start, end)
	evidence.Candidate = summarize(result.Data.Matrix, "candidate", plan.Candidate, start, end)
	return evidence, nil
}
