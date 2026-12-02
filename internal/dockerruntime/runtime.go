package dockerruntime

import (
	"context"
	"fmt"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

type Runtime struct {
	cli *client.Client
}

func New(cli *client.Client) *Runtime {
	return &Runtime{cli: cli}
}

func (r *Runtime) Inspect(ctx context.Context, containerID string) (bool, error) {
	result, err := r.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return false, fmt.Errorf("inspect container %s: %w", containerID, err)
	}
	if result.Container.State == nil {
		return false, fmt.Errorf("inspect container %s: Docker returned no state", containerID)
	}
	return result.Container.State.Running, nil
}

type CreateOptions struct {
	ImageID     string
	Name        string
	Version     string
	Labels      map[string]string
	NetworkMode string
}

func (r *Runtime) Create(ctx context.Context, options CreateOptions) (string, error) {
	created, err := r.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:  options.Name,
		Image: options.ImageID,
		Config: &container.Config{
			Env:    []string{"APP_VERSION=" + options.Version},
			Labels: options.Labels,
		},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(options.NetworkMode)},
	})
	if err != nil {
		return "", fmt.Errorf("create container %s: %w", options.Name, err)
	}
	return created.ID, nil
}

func (r *Runtime) Start(ctx context.Context, containerID string) error {
	if _, err := r.cli.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start container %s: %w", containerID, err)
	}
	return nil
}

type CleanupOptions struct {
	LabelKey     string
	LabelValue   string
	GraceSeconds int
}

func (r *Runtime) StopAndRemove(ctx context.Context, target string, options CleanupOptions) error {
	result, err := r.cli.ContainerInspect(ctx, target, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect container %s for cleanup: %w", target, err)
	}
	info := result.Container
	if info.ID == "" || info.State == nil || info.Config == nil {
		return fmt.Errorf("inspect container %s: Docker returned incomplete container information", target)
	}
	value, ok := info.Config.Labels[options.LabelKey]
	if options.LabelKey == "" || !ok || value != options.LabelValue {
		return fmt.Errorf("refusing cleanup of %s: missing %s=%s label", target, options.LabelKey, options.LabelValue)
	}

	if info.State.Running {
		if _, err := r.cli.ContainerStop(ctx, info.ID, client.ContainerStopOptions{Timeout: &options.GraceSeconds}); err != nil {
			return fmt.Errorf("stop container %s: %w", info.ID, err)
		}
	}
	if _, err := r.cli.ContainerRemove(ctx, info.ID, client.ContainerRemoveOptions{}); err != nil {
		return fmt.Errorf("remove container %s: %w", info.ID, err)
	}
	return nil
}
