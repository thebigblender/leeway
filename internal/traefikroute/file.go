package traefikroute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thebigblender/leeway/internal/rollout"
)

type Router struct {
	Directory string
	API       string
	Web       string
	Client    *http.Client
}

type routeRouter struct {
	Rule        string   `json:"rule"`
	EntryPoints []string `json:"entryPoints"`
	Service     string   `json:"service"`
	Middlewares []string `json:"middlewares"`
	Status      string   `json:"status,omitempty"`
}

type target struct {
	Name   string `json:"name"`
	Weight int    `json:"weight"`
}

type weighted struct {
	Services []target `json:"services"`
}

type server struct {
	URL string `json:"url"`
}

type loadBalancer struct {
	Servers []server `json:"servers"`
}

type service struct {
	Weighted     *weighted     `json:"weighted,omitempty"`
	LoadBalancer *loadBalancer `json:"loadBalancer,omitempty"`
	Status       string        `json:"status,omitempty"`
}

type middleware struct {
	Headers struct {
		CustomResponseHeaders map[string]string `json:"customResponseHeaders"`
	} `json:"headers"`
}

type configuration struct {
	Routers     map[string]routeRouter `json:"routers"`
	Services    map[string]service     `json:"services"`
	Middlewares map[string]middleware  `json:"middlewares"`
}

const (
	routerName     = "demo"
	revisionHeader = "X-Leeway-Revision"
)

func configFor(route rollout.Route) configuration {
	name := "rollout-r" + strconv.FormatInt(route.Revision, 10)
	headers := middleware{}
	headers.Headers.CustomResponseHeaders = map[string]string{revisionHeader: strconv.FormatInt(route.Revision, 10)}
	config := configuration{
		Routers: map[string]routeRouter{
			routerName: {Rule: "PathPrefix(`/`)", EntryPoints: []string{"web"}, Service: name, Middlewares: []string{name}},
		},
		Services:    make(map[string]service),
		Middlewares: map[string]middleware{name: headers},
	}
	backends := []struct {
		name   string
		docker string
		weight int
	}{
		{"stable", route.Stable.Name, route.Weights.Stable},
		{"candidate", route.Candidate.Name, route.Weights.Candidate},
	}
	balancer := &weighted{}
	for _, backend := range backends {
		if backend.weight == 0 {
			continue
		}
		balancer.Services = append(balancer.Services, target{Name: backend.name, Weight: backend.weight})
		config.Services[backend.name] = service{LoadBalancer: &loadBalancer{
			Servers: []server{{URL: "http://" + backend.docker + ":8000"}},
		}}
	}
	config.Services[name] = service{Weighted: balancer}
	return config
}

func (r *Router) Apply(route rollout.Route) error {
	data, err := json.MarshalIndent(struct {
		HTTP configuration `json:"http"`
	}{HTTP: configFor(route)}, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(r.Directory, "routes.yaml")
	old, err := os.ReadFile(path)
	if err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// JSON is valid YAML. The temporary file has no provider-supported
	// extension, so Traefik sees only complete configurations.
	file, err := os.CreateTemp(r.Directory, ".routes-")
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
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(r.Directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func bareName(name string) string { return strings.TrimSuffix(name, "@file") }

func (r *Router) Matches(ctx context.Context, route rollout.Route) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.API+"/api/rawdata", nil)
	if err != nil {
		return false, err
	}
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("read active Traefik route: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("Traefik API returned %s", res.Status)
	}

	var live configuration
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&live); err != nil {
		return false, fmt.Errorf("decode active Traefik route: %w", err)
	}
	want := configFor(route)
	expected := want.Routers[routerName]
	actual := live.Routers[routerName+"@file"]
	if actual.Status != "enabled" || bareName(actual.Service) != expected.Service ||
		actual.Rule != expected.Rule || !slices.Equal(actual.EntryPoints, expected.EntryPoints) {
		return false, nil
	}
	primary := live.Services[expected.Service+"@file"]
	if primary.Status != "enabled" || primary.Weighted == nil {
		return false, nil
	}
	wantTargets := want.Services[expected.Service].Weighted.Services
	actualTargets := primary.Weighted.Services
	if len(actualTargets) != len(wantTargets) {
		return false, nil
	}
	for i, backend := range wantTargets {
		if bareName(actualTargets[i].Name) != backend.Name || actualTargets[i].Weight != backend.Weight {
			return false, nil
		}
		child := live.Services[backend.Name+"@file"]
		if child.Status != "enabled" || child.LoadBalancer == nil ||
			!slices.Equal(child.LoadBalancer.Servers, want.Services[backend.Name].LoadBalancer.Servers) {
			return false, nil
		}
	}
	// The API describes Traefik's live configuration. A revision header
	// on the public router also proves the serving handler has switched.
	probe, err := http.NewRequestWithContext(ctx, http.MethodGet, r.Web+"/version", nil)
	if err != nil {
		return false, err
	}
	result, err := client.Do(probe)
	if err != nil {
		return false, fmt.Errorf("probe serving Traefik route: %w", err)
	}
	defer result.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(result.Body, 4096))
	return result.StatusCode == http.StatusOK && result.Header.Get(revisionHeader) == strconv.FormatInt(route.Revision, 10), nil
}
