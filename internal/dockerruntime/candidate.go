package dockerruntime

import (
	"context"
	_ "crypto/sha256" // Register SHA-256 for validation of image references.
	"fmt"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/thebigblender/leeway/internal/rollout"
)

const (
	ownerLabel   = "io.leeway.owner"
	rolloutLabel = "io.leeway.rollout"
)

// CandidateRuntime restricts rollout operations to an operator-configured
// network, set of image digests, and ownership label.
type CandidateRuntime struct {
	runtime *Runtime
	owner   string
	network string
	images  map[string]struct{}
}

var _ rollout.Runtime = (*CandidateRuntime)(nil)

func NewCandidateRuntime(runtime *Runtime, owner, networkName string, approvedImages []string) (*CandidateRuntime, error) {
	if strings.TrimSpace(owner) == "" || strings.Contains(owner, "=") || strings.TrimSpace(networkName) == "" || len(approvedImages) == 0 {
		return nil, fmt.Errorf("candidate runtime requires an owner, a network, and approved image digests")
	}
	images := make(map[string]struct{}, len(approvedImages))
	for _, image := range approvedImages {
		parsed, err := reference.ParseNormalizedNamed(image)
		if err != nil {
			return nil, fmt.Errorf("invalid approved image reference: %w", err)
		}
		digested, ok := parsed.(reference.Digested)
		_, tagged := parsed.(reference.Tagged)
		if !ok || tagged || digested.Digest().Algorithm() != "sha256" || parsed.String() != image {
			return nil, fmt.Errorf("approved image must use a fully qualified repository and a SHA-256 digest: %s", image)
		}
		images[image] = struct{}{}
	}
	return &CandidateRuntime{runtime: runtime, owner: owner, network: networkName, images: images}, nil
}

func (r *CandidateRuntime) PullImage(ctx context.Context, image string) error {
	if _, approved := r.images[image]; !approved {
		return fmt.Errorf("image is outside the approved digest list: %s", image)
	}
	stream, err := r.runtime.cli.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	defer stream.Close()
	if err := stream.Wait(ctx); err != nil {
		return fmt.Errorf("complete pull of %s: %w", image, err)
	}
	return nil
}

func (r *CandidateRuntime) CreateCandidate(ctx context.Context, spec rollout.CandidateSpec) (string, error) {
	if _, approved := r.images[spec.Image]; !approved {
		return "", fmt.Errorf("candidate image is outside the approved digest list: %s", spec.Image)
	}
	if strings.TrimSpace(spec.Name) == "" || strings.TrimSpace(spec.RolloutID) == "" || strings.TrimSpace(spec.Version) == "" {
		return "", fmt.Errorf("candidate requires a name, rollout ID, and version")
	}
	result, err := r.runtime.cli.NetworkInspect(ctx, r.network, client.NetworkInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("inspect candidate network: %w", err)
	}
	bridge := result.Network
	if bridge.Name != r.network || bridge.Driver != "bridge" || !bridge.Internal || bridge.ID == "" {
		return "", fmt.Errorf("candidate network must be an internal Docker bridge")
	}
	pidsLimit := int64(64)
	created, err := r.runtime.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:  spec.Name,
		Image: spec.Image,
		Config: &container.Config{
			User:   "10001",
			Env:    []string{"APP_VERSION=" + spec.Version, "APP_ADDR=:8000"},
			Labels: map[string]string{ownerLabel: r.owner, rolloutLabel: spec.RolloutID},
			Healthcheck: &container.HealthConfig{
				Test:        []string{"CMD", "/demo", "healthcheck"},
				Interval:    2 * time.Second,
				Timeout:     2 * time.Second,
				StartPeriod: 5 * time.Second,
				Retries:     3,
			},
		},
		HostConfig: &container.HostConfig{
			NetworkMode: container.NetworkMode(r.network),
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges=true"},
			Resources: container.Resources{
				Memory:    128 * 1024 * 1024,
				NanoCPUs:  500_000_000,
				PidsLimit: &pidsLimit,
			},
			LogConfig: container.LogConfig{Type: "local", Config: map[string]string{"max-size": "1m", "max-file": "2"}},
		},
		NetworkingConfig: &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{r.network: {NetworkID: bridge.ID}},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create candidate %s: %w", spec.Name, err)
	}
	return created.ID, nil
}

func (r *CandidateRuntime) StartCandidate(ctx context.Context, id string) error {
	candidate, err := r.InspectCandidate(ctx, id)
	if err != nil {
		return err
	}
	return r.runtime.Start(ctx, candidate.ID)
}

func (r *CandidateRuntime) InspectCandidate(ctx context.Context, id string) (rollout.Candidate, error) {
	result, err := r.runtime.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return rollout.Candidate{}, fmt.Errorf("inspect candidate %s: %w", id, err)
	}
	info := result.Container
	if info.ID == "" || info.Config == nil || info.State == nil {
		return rollout.Candidate{}, fmt.Errorf("Docker returned incomplete candidate information for %s", id)
	}
	rolloutID := info.Config.Labels[rolloutLabel]
	if info.Config.Labels[ownerLabel] != r.owner || rolloutID == "" {
		return rollout.Candidate{}, fmt.Errorf("container %s is outside the controller's ownership", id)
	}
	return rollout.Candidate{
		ID:        info.ID,
		Name:      strings.TrimPrefix(info.Name, "/"),
		RolloutID: rolloutID,
		Running:   info.State.Running,
		Ready:     info.State.Running && info.State.Health != nil && info.State.Health.Status == "healthy",
	}, nil
}

func (r *CandidateRuntime) ListCandidates(ctx context.Context) ([]rollout.CandidateRef, error) {
	filters := make(client.Filters).Add("label", ownerLabel+"="+r.owner, rolloutLabel)
	result, err := r.runtime.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return nil, fmt.Errorf("list candidates: %w", err)
	}
	var candidates []rollout.CandidateRef
	for _, info := range result.Items {
		rolloutID := info.Labels[rolloutLabel]
		if info.Labels[ownerLabel] != r.owner || rolloutID == "" {
			continue
		}
		candidates = append(candidates, rollout.CandidateRef{ID: info.ID, RolloutID: rolloutID})
	}
	return candidates, nil
}

func (r *CandidateRuntime) RemoveCandidate(ctx context.Context, id string) error {
	candidate, err := r.InspectCandidate(ctx, id)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	err = r.runtime.StopAndRemove(ctx, candidate.ID, CleanupOptions{LabelKey: ownerLabel, LabelValue: r.owner, GraceSeconds: 3})
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}
