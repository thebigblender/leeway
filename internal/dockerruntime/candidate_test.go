package dockerruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/thebigblender/leeway/internal/rollout"
)

const testImage = "registry.example/leeway/demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func testRuntime(t *testing.T, handler func(*http.Request) (int, string)) *CandidateRuntime {
	t.Helper()
	transport := testTransport(func(req *http.Request) (*http.Response, error) {
		status, body := handler(req)
		return &http.Response{
			StatusCode: status, Body: io.NopCloser(strings.NewReader(body)),
			Header: http.Header{"Content-Type": {"application/json"}}, Request: req,
		}, nil
	})
	cli, err := client.New(client.WithHost("tcp://docker-check.invalid"), client.WithAPIVersion("1.57"), client.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	runtime, err := NewCandidateRuntime(New(cli), "owner-a", "leeway_app", []string{testImage})
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

func TestPullRequiresApprovedDigestAndChecksStreamErrors(t *testing.T) {
	calls := 0
	runtime := testRuntime(t, func(req *http.Request) (int, string) {
		calls++
		_, digest, _ := strings.Cut(testImage, "@")
		if req.Method != "POST" || req.URL.Path != "/v1.57/images/create" || req.URL.Query().Get("tag") != digest {
			t.Fatalf("unexpected pull request: %s %s", req.Method, req.URL)
		}
		return 200, `{"errorDetail":{"message":"pull failed after the request opened"}}` + "\n"
	})
	if _, err := NewCandidateRuntime(runtime.runtime, "owner-a", "leeway_app", []string{"registry.example/leeway/demo:latest"}); err == nil {
		t.Fatal("mutable tag accepted as a trusted image")
	}
	if err := runtime.PullImage(context.Background(), strings.Replace(testImage, "demo@", "other@", 1)); err == nil || calls != 0 {
		t.Fatalf("unapproved image reached Docker: %v", err)
	}
	if err := runtime.PullImage(context.Background(), testImage); err == nil || !strings.Contains(err.Error(), "pull failed after") || calls != 1 {
		t.Fatalf("did not surface Docker's streamed pull error: %v", err)
	}
}

func TestCreateCandidateHasNoHostAccessAndIsBounded(t *testing.T) {
	runtime := testRuntime(t, func(req *http.Request) (int, string) {
		switch req.URL.Path {
		case "/v1.57/networks/leeway_app":
			return 200, `{"Name":"leeway_app","Id":"network-id","Internal":true,"Driver":"bridge"}`
		case "/v1.57/containers/create":
			var config container.CreateRequest
			if err := json.NewDecoder(req.Body).Decode(&config); err != nil {
				t.Fatal(err)
			}
			host := config.HostConfig
			if config.Image != testImage || config.User != "10001" || config.Labels[ownerLabel] != "owner-a" || config.Labels[rolloutLabel] != "r-1" || config.Healthcheck.Test[1] != "/demo" {
				t.Fatalf("wrong candidate configuration: %+v", config.Config)
			}
			if host.Privileged || len(host.Binds)+len(host.Mounts)+len(host.PortBindings)+len(host.Devices) != 0 || host.PublishAllPorts || host.NetworkMode != "leeway_app" {
				t.Fatalf("candidate can access the host: %+v", host)
			}
			if host.Memory != 128*1024*1024 || host.NanoCPUs != 500_000_000 || host.PidsLimit == nil || *host.PidsLimit != 64 || host.LogConfig.Config["max-size"] != "1m" {
				t.Fatalf("candidate is missing resource limits: %+v", host)
			}
			return 201, `{"Id":"candidate-id"}`
		default:
			t.Fatalf("unexpected request: %s", req.URL)
			return 500, ""
		}
	})
	id, err := runtime.CreateCandidate(context.Background(), rollout.CandidateSpec{Name: "test", Image: testImage, Version: "v2", RolloutID: "r-1"})
	if err != nil || id != "candidate-id" {
		t.Fatalf("create candidate: %s, %v", id, err)
	}
}

func TestCreateRejectsExternalBridge(t *testing.T) {
	runtime := testRuntime(t, func(req *http.Request) (int, string) {
		if req.URL.Path != "/v1.57/networks/leeway_app" {
			t.Fatalf("container operation attempted on unsafe network: %s", req.URL)
		}
		return 200, `{"Name":"leeway_app","Id":"network-id","Internal":false,"Driver":"bridge"}`
	})
	_, err := runtime.CreateCandidate(context.Background(), rollout.CandidateSpec{Name: "test", Image: testImage, Version: "v2", RolloutID: "r-1"})
	if err == nil || !strings.Contains(err.Error(), "internal Docker bridge") {
		t.Fatalf("adapter accepted an external bridge: %v", err)
	}
}

func TestDiscoveryAndCleanupRespectOwnershipAndRetry(t *testing.T) {
	const candidate = `{"Id":"candidate-id","Config":{"Labels":{"io.leeway.owner":"owner-a","io.leeway.rollout":"r-1"}},"State":{"Running":true,"Health":{"Status":"healthy"}}}`
	removed := false
	runtime := testRuntime(t, func(req *http.Request) (int, string) {
		switch req.Method + " " + req.URL.Path {
		case "GET /v1.57/containers/json":
			if filters := req.URL.Query().Get("filters"); !strings.Contains(filters, "io.leeway.owner=owner-a") || !strings.Contains(filters, rolloutLabel) || req.URL.Query().Get("all") != "1" {
				t.Fatalf("discovery missing its ownership filters: %s", req.URL)
			}
			return 200, `[{"Id":"candidate-id","Labels":{"io.leeway.owner":"owner-a","io.leeway.rollout":"r-1"}},{"Id":"compose-id","Labels":{"io.leeway.owner":"owner-b","io.leeway.rollout":"r-1"}}]`
		case "GET /v1.57/containers/compose-id/json":
			return 200, `{"Id":"compose-id","Config":{},"State":{"Running":true}}`
		case "GET /v1.57/containers/candidate-id/json":
			if removed {
				return 404, `{"message":"No such container"}`
			}
			return 200, candidate
		case "POST /v1.57/containers/candidate-id/stop":
			return 204, ""
		case "DELETE /v1.57/containers/candidate-id":
			if req.URL.Query().Has("force") {
				t.Fatal("unexpected forced removal")
			}
			removed = true
			return 204, ""
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
			return 500, ""
		}
	})
	ctx := context.Background()
	found, err := runtime.ListCandidates(ctx)
	if err != nil || len(found) != 1 || found[0].ID != "candidate-id" {
		t.Fatalf("discovery returned %v, %v", found, err)
	}
	if candidate, err := runtime.InspectCandidate(ctx, found[0].ID); err != nil || !candidate.Ready {
		t.Fatalf("health inspection returned %v, %v", candidate, err)
	}
	if err := runtime.RemoveCandidate(ctx, "compose-id"); err == nil {
		t.Fatal("cleanup accepted a foreign container")
	}
	for range 2 {
		if err := runtime.RemoveCandidate(ctx, "candidate-id"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLogFramesRedactAndRespectByteLimit(t *testing.T) {
	var input, output bytes.Buffer
	frame := func(text string) {
		header := [8]byte{1}
		binary.BigEndian.PutUint32(header[4:], uint32(len(text)))
		input.Write(header[:])
		input.WriteString(text)
	}
	frame("demo server starting\npassword=example\n")
	frame(strings.Repeat("x", logByteLimit))
	frame("demo server starting\n")
	if err := streamDemoLogFrames(&input, &output); err != nil {
		t.Fatal(err)
	}
	if output.String() != "demo server starting\n[redacted]\n" || input.Len() <= logByteLimit {
		t.Fatalf("unbounded or unredacted log stream: %q", output.String())
	}
}
