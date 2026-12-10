package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"

	"github.com/thebigblender/leeway/internal/dockerruntime"
	"github.com/thebigblender/leeway/internal/postgresstore"
	"github.com/thebigblender/leeway/internal/prommeasurement"
	"github.com/thebigblender/leeway/internal/rollout"
	"github.com/thebigblender/leeway/internal/traefikroute"
)

const listenAddress = "127.0.0.1:8090"

func main() {
	pauseRevision := flag.Int64("pause-before-confirming", 0, "demo only: leave this revision pending after Traefik applies it")
	drainTimeout := flag.Duration("drain-timeout", 15*time.Second, "maximum wait for in-flight requests after confirming a terminal route")
	evaluate := flag.Bool("evaluate", false, "enable automatic decisions for newly started rollouts")
	policy := rollout.DefaultEvaluation()
	flag.DurationVar(&policy.Window, "evaluation-window", policy.Window, "duration of each evaluation window")
	flag.DurationVar(&policy.Deadline, "evaluation-deadline", policy.Deadline, "time before pausing a confirmed canary split")
	allowLab := flag.Bool("allow-unauthenticated-lab", false, "allow unauthenticated loopback requests for the hand-run lab")
	flag.Parse()
	if *drainTimeout < time.Millisecond {
		log.Fatal("drain timeout must be at least 1ms")
	}
	var evaluation *rollout.EvaluationConfig
	if *evaluate {
		if policy.Window < 4*prommeasurement.ScrapeInterval || policy.Deadline <= policy.Window ||
			policy.Window > 5*time.Minute {
			log.Fatal("evaluation window must be 8s–5m and shorter than the deadline")
		}
		evaluation = &policy
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *pauseRevision, *drainTimeout, evaluation, *allowLab); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, pauseRevision int64, drainTimeout time.Duration, evaluation *rollout.EvaluationConfig, allowLab bool) error {
	auth, err := maintainerAuth(os.Getenv("LEEWAY_MAINTAINER_TOKEN_FILE"), allowLab)
	if err != nil {
		return err
	}
	dsn := os.Getenv("LEEWAY_DATABASE_URL")
	image := os.Getenv("LEEWAY_CANDIDATE_IMAGE")
	network := os.Getenv("LEEWAY_APP_NETWORK")
	if dsn == "" || image == "" || network == "" {
		return errors.New("set LEEWAY_DATABASE_URL, LEEWAY_CANDIDATE_IMAGE, and LEEWAY_APP_NETWORK")
	}

	const routes = ".leeway/routes"
	if err := os.MkdirAll(routes, 0755); err != nil {
		return err
	}
	const targets = ".leeway/metrics"
	if err := os.MkdirAll(targets, 0755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(routes, ".controller.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("claim the local routing writer lock: %w", err)
	}

	docker, err := client.New(client.WithHost("unix:///var/run/docker.sock"))
	if err != nil {
		return err
	}
	defer docker.Close()
	runtime, err := dockerruntime.NewCandidateRuntime(dockerruntime.New(docker), "leeway-manual", network, []string{image})
	if err != nil {
		return err
	}
	startCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	store, err := postgresstore.Open(startCtx, dsn)
	cancel()
	if err != nil {
		return err
	}
	defer store.Close()

	const logDirectory = ".leeway/logs"
	if err := os.MkdirAll(logDirectory, 0755); err != nil {
		return err
	}
	eventFile, err := os.OpenFile(filepath.Join(logDirectory, "rollouts.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer eventFile.Close()
	eventLog := slog.New(slog.NewJSONHandler(eventFile, nil))
	store.SetEventReporter(func(event postgresstore.Event) {
		eventLog.Info("rollout event", "rollout_id", event.RolloutID, "revision", event.Revision,
			"kind", event.Kind, "actor", event.Actor, "action", event.Action, "reason", event.Reason)
	})

	router := &traefikroute.Router{Directory: routes, API: "http://127.0.0.1:8081", Web: "http://127.0.0.1:8080"}
	controller := rollout.NewController(store, router, runtime, image, runtime, drainTimeout)
	measurement := &prommeasurement.Adapter{Directory: targets, API: "http://127.0.0.1:9090"}
	controller.ConfigureEvaluation(measurement, store, evaluation)
	listener, err := net.Listen("tcp4", listenAddress)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           auth(handler(controller, store)),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      8 * time.Second,
	}

	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		reconcile(workerCtx, controller, pauseRevision)
	}()

	log.Printf("rollout API listening on http://%s", listenAddress)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	select {
	case err = <-serverDone:
	case <-ctx.Done():
	}
	stopWorker()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdownErr := server.Shutdown(shutdownCtx)
	<-workerDone
	return errors.Join(err, shutdownErr)
}

func reconcile(ctx context.Context, controller *rollout.Controller, pauseRevision int64) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	pauseLogged := false
	beforeConfirm := func(plan rollout.Plan) bool {
		if plan.Revision != pauseRevision {
			return true
		}
		if !pauseLogged {
			log.Printf("demo pause: Traefik is serving revision %d; Postgres confirmation is pending", plan.Revision)
			pauseLogged = true
		}
		return false
	}
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 45*time.Second)
		err := controller.Reconcile(attempt, beforeConfirm)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("reconcile: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}
