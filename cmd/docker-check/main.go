package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/thebigblender/leeway/internal/dockerruntime"
)

const (
	smokeContainerName = "leeway-runtime-smoke"
	smokePurposeLabel  = "io.leeway.purpose"
	smokePurposeValue  = "runtime-smoke"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	var mode, target string
	networkMode := "none"
	switch {
	case len(args) == 1 && args[0] != "" && args[0] != "start-smoke" && args[0] != "stop-smoke" && args[0] != "check-candidate":
		mode, target = "inspect", args[0]
	case len(args) == 2 && (args[0] == "start-smoke" || args[0] == "stop-smoke") && args[1] != "":
		mode, target = args[0], args[1]
	case len(args) == 3 && (args[0] == "start-smoke" || args[0] == "check-candidate") && args[1] != "" && args[2] != "":
		mode, target, networkMode = args[0], args[1], args[2]
	default:
		return fmt.Errorf("usage: %s <container-id> | start-smoke <image-id> [network] | stop-smoke <container-id> | check-candidate <image@digest> <network>", os.Args[0])
	}

	//connect to Docker daemon
	cli, err := client.New(client.WithHost("unix:///var/run/docker.sock"))
	if err != nil {
		return fmt.Errorf("open Docker client: %w", err)
	}
	defer cli.Close()

	timeout := 3 * time.Second
	if mode == "stop-smoke" {
		timeout = 10 * time.Second
	} else if mode == "check-candidate" {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	//get a response
	res, err := cli.Ping(ctx, client.PingOptions{})
	if err != nil {
		return fmt.Errorf("ping Docker: %w", err)
	}
	fmt.Printf("Docker reachable (API %s)\n", res.APIVersion)

	dockerRuntime := dockerruntime.New(cli)
	switch mode {
	case "start-smoke":
		return startSmoke(ctx, dockerRuntime, target, networkMode)
	case "check-candidate":
		return checkCandidate(ctx, dockerRuntime, target, networkMode)
	case "stop-smoke":
		err := dockerRuntime.StopAndRemove(ctx, target, dockerruntime.CleanupOptions{
			LabelKey:     smokePurposeLabel,
			LabelValue:   smokePurposeValue,
			GraceSeconds: 3,
		})
		if errdefs.IsNotFound(err) {
			fmt.Printf("Smoke container %s is already gone\n", target)
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Printf("Removed smoke container %s\n", target)
		return nil
	}

	running, err := dockerRuntime.Inspect(ctx, target)
	if err != nil {
		return err
	}
	fmt.Printf("Container running: %t\n", running)
	return nil
}

func startSmoke(ctx context.Context, dockerRuntime *dockerruntime.Runtime, imageID, networkMode string) error {
	containerID, err := dockerRuntime.Create(ctx, dockerruntime.CreateOptions{
		Name:        smokeContainerName,
		ImageID:     imageID,
		Version:     "v2",
		Labels:      map[string]string{smokePurposeLabel: smokePurposeValue},
		NetworkMode: networkMode,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Created %s (%s)\n", smokeContainerName, containerID)

	if err := dockerRuntime.Start(ctx, containerID); err != nil {
		return err
	}
	fmt.Printf("Started %s\n", smokeContainerName)
	return nil
}
