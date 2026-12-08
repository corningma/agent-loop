package server_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/flow"
	"github.com/corningma/agent-loop/internaltest"
	"github.com/corningma/agent-loop/model/providers"
	"github.com/corningma/agent-loop/runtime"
	"github.com/corningma/agent-loop/server"
)

func newTestServer(t *testing.T, cfg config.Server, script []providers.MockScript) (*httptest.Server, *internaltest.Harness) {
	t.Helper()
	h := internaltest.New(t, internaltest.Options{Script: script})
	if cfg.MaxBodyBytes == 0 {
		cfg.MaxBodyBytes = 1 << 20
	}
	srv := server.New(h.Loop, cfg, core.SilentLogger())
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, h
}

func TestHealthAndDiscovery(t *testing.T) {
	ts, _ := newTestServer(t, config.Server{}, nil)

	for _, path := range []string{"/health", "/v1/agents", "/v1/tools", "/v1/flows"} {
		res, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d", path, res.StatusCode)
		}
	}
}

func TestRunEndpointReturnsResult(t *testing.T) {
	ts, _ := newTestServer(t, config.Server{}, []providers.MockScript{{Match: "hello", Reply: "hi from api"}})

	body, _ := json.Marshal(map[string]any{"agent": "tester", "message": "hello"})
	res, err := http.Post(ts.URL+"/v1/runs", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}

	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["output"] != "hi from api" {
		t.Errorf("output = %v", out["output"])
	}
	if out["status"] != "completed" {
		t.Errorf("status = %v", out["status"])
	}
}

func TestRunRejectsMissingFields(t *testing.T) {
	ts, _ := newTestServer(t, config.Server{}, nil)
	body, _ := json.Marshal(map[string]any{"agent": "tester"})
	res, err := http.Post(ts.URL+"/v1/runs", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", res.StatusCode)
	}
	var payload map[string]any
	json.NewDecoder(res.Body).Decode(&payload)
	errObj, _ := payload["error"].(map[string]any)
	if errObj["code"] != "VALIDATION_FAILED" {
		t.Errorf("code = %v", errObj["code"])
	}
}

func TestRunRejectsMalformedJSON(t *testing.T) {
	ts, _ := newTestServer(t, config.Server{}, nil)
	res, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader("{oops"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", res.StatusCode)
	}
}

func TestUnknownRouteIs404(t *testing.T) {
	ts, _ := newTestServer(t, config.Server{}, nil)
	res, err := http.Get(ts.URL + "/v1/nope")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d", res.StatusCode)
	}
}

func TestSSEStreamsOrderedEvents(t *testing.T) {
	ts, _ := newTestServer(t, config.Server{}, []providers.MockScript{{Match: "hello", Reply: "streamed"}})

	body, _ := json.Marshal(map[string]any{"agent": "tester", "message": "hello", "stream": true})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/runs", bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer res.Body.Close()

	if ct := res.Header.Get("content-type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}

	events := []string{}
	scanner := bufio.NewScanner(res.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	resultSeen := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			name := strings.TrimPrefix(line, "event: ")
			events = append(events, name)
			if name == "result" {
				resultSeen = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}

	if !resultSeen {
		t.Fatalf("no result event; events = %v", events)
	}
	// Ordering matters: run.start must come before the result frame.
	joined := strings.Join(events, ",")
	if !strings.Contains(joined, "run.start") {
		t.Errorf("events = %v", events)
	}
	if idx := strings.Index(joined, "run.start"); idx > strings.Index(joined, "result") {
		t.Errorf("run.start came after result: %v", events)
	}
}

func TestAuthIsEnforced(t *testing.T) {
	ts, _ := newTestServer(t, config.Server{APIKey: "sekret"}, nil)

	res, err := http.Get(ts.URL + "/v1/agents")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated = %d", res.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/agents", nil)
	req.Header.Set("authorization", "Bearer sekret")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("authenticated = %d", res.StatusCode)
	}

	// /health stays open for probes.
	health, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	health.Body.Close()
	if health.StatusCode != http.StatusOK {
		t.Errorf("health = %d", health.StatusCode)
	}
}

func TestFlowEndpointRunsRegisteredFlow(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{
		Script: []providers.MockScript{{Match: "classify", Reply: "classified"}},
	})
	srv := server.New(h.Loop, config.Server{MaxBodyBytes: 1 << 20}, core.SilentLogger())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// No flows registered in the harness, so the endpoint must report a
	// classified error rather than panicking.
	body, _ := json.Marshal(map[string]any{"input": map[string]any{"message": "x"}})
	res, err := http.Post(ts.URL+"/v1/flows/missing/run", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusInternalServerError && res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", res.StatusCode)
	}
}

// TestFlowsEndpointExposesEdges: a viewer that only sees node ids can draw a
// flat list, not a graph. The edges are part of the flow's shape.
func TestFlowsEndpointExposesEdges(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{
		Script: []providers.MockScript{{Match: "", Reply: "ok"}},
	})
	// Rebuild the loop with one explicit flow so the shape is known.
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    h.Cfg,
		Flows:     []*flow.Definition{edgeFlow()},
		Providers: h.Loop.Providers,
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer loop.Close()

	srv := server.New(loop, config.Server{MaxBodyBytes: 1 << 20}, core.SilentLogger())
	req := httptest.NewRequest(http.MethodGet, "/v1/flows", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body struct {
		Flows []struct {
			Nodes []map[string]any `json:"nodes"`
		} `json:"flows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Flows) != 1 || len(body.Flows[0].Nodes) != 2 {
		t.Fatalf("unexpected shape: %+v", body)
	}
	if got := body.Flows[0].Nodes[0]["next"]; got != "b" {
		t.Fatalf("node a next = %v, want b", got)
	}
	if got := body.Flows[0].Nodes[1]["onErrorNext"]; got != "a" {
		t.Fatalf("node b onErrorNext = %v, want a", got)
	}
}

// edgeFlow is a two-node flow with a static edge and an error edge.
func edgeFlow() *flow.Definition {
	return &flow.Definition{
		Name:  "grafy",
		Entry: "a",
		Nodes: []*flow.Node{
			{ID: "a", Kind: flow.KindTransform, Description: "first", Next: "b",
				Run: func(*flow.Context) (any, error) { return 1, nil }},
			{ID: "b", Kind: flow.KindTransform, OnErrorNext: "a",
				Run: func(*flow.Context) (any, error) { return 2, nil }},
		},
	}
}
