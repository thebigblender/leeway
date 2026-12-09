package dockerruntime

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/thebigblender/leeway/internal/rollout"
)

const (
	composeProject = "com.docker.compose.project"
	composeService = "com.docker.compose.service"
)

var _ rollout.DrainRuntime = (*CandidateRuntime)(nil)

var metricsClient = &http.Client{
	// Reach the inspected container directly, without a host proxy or redirects.
	Transport: &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Timeout: 2 * time.Second,
}

func (r *CandidateRuntime) InFlight(ctx context.Context, backend rollout.Backend) (int, error) {
	info, _, err := r.retiredContainer(ctx, backend)
	if errdefs.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.State.Running {
		return 0, nil
	}
	if info.NetworkSettings == nil || info.NetworkSettings.Networks[r.network] == nil {
		return 0, fmt.Errorf("retired container %s has no app network endpoint", info.ID)
	}
	ip := info.NetworkSettings.Networks[r.network].IPAddress
	if !ip.Is4() {
		return 0, fmt.Errorf("retired container %s has no valid app network IPv4 address", info.ID)
	}
	address := net.JoinHostPort(ip.String(), "8000")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/metrics", nil)
	if err != nil {
		return 0, err
	}
	response, err := metricsClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("metrics returned %s", response.Status)
	}
	return parseInFlight(response.Body)
}

func parseInFlight(metrics io.Reader) (int, error) {
	scanner := bufio.NewScanner(io.LimitReader(metrics, 1<<20))
	for scanner.Scan() {
		sample, ok := strings.CutPrefix(scanner.Text(), "demo_in_flight_requests ")
		if !ok {
			continue
		}
		count, err := strconv.Atoi(sample)
		if err != nil || count < 0 {
			return 0, fmt.Errorf("invalid in-flight gauge sample")
		}
		return count, nil
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("missing demo_in_flight_requests gauge")
}

func (r *CandidateRuntime) Retire(ctx context.Context, backend rollout.Backend, force bool) error {
	info, guard, err := r.retiredContainer(ctx, backend)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	guard.GraceSeconds = 10 // The app waits up to eight seconds after SIGTERM.
	if force {
		guard.GraceSeconds = 0
	}
	err = r.runtime.StopAndRemove(ctx, info.ID, guard)
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *CandidateRuntime) retiredContainer(ctx context.Context, backend rollout.Backend) (container.InspectResponse, CleanupOptions, error) {
	var empty container.InspectResponse
	target := backend.Name
	guard := CleanupOptions{LabelKey: ownerLabel, LabelValue: r.owner}
	expectedLabel := rolloutLabel
	expectedValue := backend.Name
	if backend.Name == "stable" {
		// The bootstrap stable uses a Compose service alias. Resolve it only
		// within the project that owns the configured app bridge.
		bridge, err := r.runtime.cli.NetworkInspect(ctx, r.network, client.NetworkInspectOptions{})
		if err != nil {
			return empty, guard, fmt.Errorf("identify bootstrap app network: %v", err)
		}
		project := bridge.Network.Labels[composeProject]
		if bridge.Network.Name != r.network || bridge.Network.Driver != "bridge" || !bridge.Network.Internal || project == "" {
			return empty, guard, fmt.Errorf("app network is not a Compose-owned internal bridge")
		}
		filters := make(client.Filters).Add("label", composeProject+"="+project, composeService+"=stable")
		list, err := r.runtime.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
		if err != nil {
			return empty, guard, fmt.Errorf("list bootstrap containers: %v", err)
		}
		switch len(list.Items) {
		case 0:
			return empty, guard, errdefs.ErrNotFound
		case 1:
			target = list.Items[0].ID
		default:
			return empty, guard, fmt.Errorf("expected exactly one bootstrap stable in Compose project %s", project)
		}
		guard = CleanupOptions{LabelKey: composeProject, LabelValue: project}
		expectedLabel, expectedValue = composeService, "stable"
	}
	result, err := r.runtime.cli.ContainerInspect(ctx, target, client.ContainerInspectOptions{})
	if err != nil {
		return empty, guard, err
	}
	info := result.Container
	if info.ID == "" || info.Config == nil || info.State == nil || info.HostConfig == nil ||
		info.Config.Labels[guard.LabelKey] != guard.LabelValue || info.Config.Labels[expectedLabel] != expectedValue ||
		string(info.HostConfig.NetworkMode) != r.network ||
		(backend.Name != "stable" && strings.TrimPrefix(info.Name, "/") != backend.Name) {
		return empty, guard, fmt.Errorf("container %s does not match the retired backend %s on the app bridge", target, backend.Name)
	}
	return info, guard, nil
}
