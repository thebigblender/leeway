package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		probe := http.Client{Timeout: time.Second}
		response, err := probe.Get("http://127.0.0.1:8000/ready")
		if err != nil {
			log.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			log.Fatalf("readiness returned HTTP %d", response.StatusCode)
		}
		return
	}

	version := os.Getenv("APP_VERSION")
	demo_fail := os.Getenv("DEMO_FAIL") == "1"

	var delay time.Duration
	if rawDelay := os.Getenv("DEMO_DELAY"); rawDelay != "" {
		parsedDelay, err := time.ParseDuration(rawDelay)
		if err != nil || parsedDelay < 0 {
			log.Fatal("invalid DEMO_DELAY: expected a non-negative duration")
		}
		delay = parsedDelay
	}

	mux := http.NewServeMux()

	workRequests := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "demo_work_requests_total",
		Help: "Number of /work responses by version and HTTP status.",
	}, []string{"version", "status"})
	workRequests.WithLabelValues(version, "200")
	workRequests.WithLabelValues(version, "500")
	prometheus.MustRegister(workRequests)

	workDuration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "demo_work_duration_seconds",
		Help: "Time spent handling /work requests.",
	}, []string{"version"})
	workDuration.WithLabelValues(version)
	prometheus.MustRegister(workDuration)

	inFlight := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "demo_in_flight_requests",
		Help: "Number of application requests currently being handled by this instance.",
	})
	prometheus.MustRegister(inFlight)

	trackInFlight := func(handler http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			inFlight.Inc()
			defer inFlight.Dec()
			handler(w, r)
		}
	}

	mux.Handle("/metrics", promhttp.Handler())

	mux.HandleFunc("/version", trackInFlight(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, version)
	}))

	mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/work", trackInFlight(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		defer func() {
			workDuration.WithLabelValues(version).Observe(time.Since(started).Seconds())
		}()
		time.Sleep(delay)
		if demo_fail {
			http.Error(w, "demo failure", http.StatusInternalServerError)
			workRequests.WithLabelValues(version, "500").Inc()
			return
		}
		fmt.Fprintln(w, "work complete")
		workRequests.WithLabelValues(version, "200").Inc()
	}))

	mux.HandleFunc("/slow", trackInFlight(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Second)
		fmt.Fprintln(w, "slow work complete")
	}))

	addr := os.Getenv("APP_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8000"
	}
	fmt.Fprintln(os.Stderr, "demo server starting")
	if err := serve(&http.Server{Addr: addr, Handler: mux}); err != nil {
		log.Fatal(err)
	}
}

func serve(server *http.Server) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
