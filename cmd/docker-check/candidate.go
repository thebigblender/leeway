package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/thebigblender/leeway/internal/dockerruntime"
	"github.com/thebigblender/leeway/internal/rollout"
)

func checkCandidate(ctx context.Context, runtime *dockerruntime.Runtime, image, network string) (err error) {
	runID := "leeway-candidate-check-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	candidateRuntime, err := dockerruntime.NewCandidateRuntime(runtime, runID, network, []string{image})
	if err != nil {
		return err
	}
	if err := candidateRuntime.PullImage(ctx, image); err != nil {
		return err
	}
	fmt.Println("Pulled approved image digest")
	id, err := candidateRuntime.CreateCandidate(ctx, rollout.CandidateSpec{
		Name: runID, Image: image, Version: "v2", RolloutID: runID,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Created test candidate %s (%s)\n", runID, id)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if cleanupErr := candidateRuntime.RemoveCandidate(cleanupCtx, id); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("clean up test candidate %s: %w", id, cleanupErr))
			return
		}
		if cleanupErr := candidateRuntime.RemoveCandidate(cleanupCtx, id); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("retry removal of test candidate %s: %w", id, cleanupErr))
			return
		}
		fmt.Println("Cleanup succeeded twice for the same ID")
	}()
	if err := candidateRuntime.StartCandidate(ctx, id); err != nil {
		return err
	}
	settings, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{json .}}", id).Output()
	if err != nil {
		return fmt.Errorf("inspect live candidate isolation settings: %w", err)
	}
	var live container.InspectResponse
	if err := json.Unmarshal(settings, &live); err != nil {
		return fmt.Errorf("decode live candidate isolation settings: %w", err)
	}
	host := live.HostConfig
	if host == nil || host.Privileged || len(live.Mounts) != 0 || len(host.PortBindings) != 0 || host.PublishAllPorts ||
		host.Memory != 128*1024*1024 || host.NanoCPUs != 500_000_000 || host.PidsLimit == nil || *host.PidsLimit != 64 {
		return fmt.Errorf("candidate has unexpected privileges, mounts, ports, or resource limits")
	}
	fmt.Println("Candidate has no mounts or published ports and has CPU, memory, and PID limits")
	if err := waitForCandidate(ctx, candidateRuntime, id); err != nil {
		return err
	}
	probe := exec.CommandContext(ctx, "docker", "compose", "exec", "-T", "prometheus", "wget",
		"-qO", "/dev/null", "http://"+runID+":8000/ready")
	probe.Stderr = os.Stderr
	if err := probe.Run(); err != nil {
		return fmt.Errorf("check readiness from Prometheus container: %w", err)
	}
	fmt.Println("Candidate healthy and /ready reachable from Prometheus")

	owned, err := candidateRuntime.ListCandidates(ctx)
	if err != nil {
		return err
	}
	if len(owned) != 1 || owned[0].ID != id || owned[0].RolloutID != runID {
		return fmt.Errorf("discovery did not return exactly the labeled test candidate")
	}
	fmt.Println("Ownership scan found only the test candidate")
	return candidateRuntime.StreamCandidateLogs(ctx, id, os.Stdout)
}

type candidateInspector interface {
	InspectCandidate(context.Context, string) (rollout.Candidate, error)
}

func waitForCandidate(ctx context.Context, runtime candidateInspector, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		candidate, err := runtime.InspectCandidate(ctx, id)
		if err != nil {
			return err
		}
		if !candidate.Running {
			return fmt.Errorf("candidate %s exited before readiness", id)
		}
		if candidate.Ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for candidate readiness: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
