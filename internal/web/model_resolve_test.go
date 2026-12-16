package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/eidonix-ai/autobot/internal/providers"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

func TestResolveProviderModel(t *testing.T) {
	e := newEnv(t)

	tests := []struct {
		name         string
		provID       int64
		live         []providers.Model
		canonical    string
		wantWire     string
		wantRecorded string
	}{
		{
			name:         "no probe falls back to canonical",
			provID:       100,
			live:         nil,
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "deepseek-4.1-flash-1214",
			wantRecorded: "deepseek-4.1-flash-1214",
		},
		{
			name:   "proxy with exact id and empty root (Eidonix cn4)",
			provID: 101,
			live: []providers.Model{
				{ID: "deepseek-4.1-flash-1214", Root: "", Window: 1048576, OwnedBy: "organization"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "deepseek-4.1-flash-1214",
			wantRecorded: "deepseek-4.1-flash-1214",
		},
		{
			name:   "aliased legacy id with real 1214 root (@jon)",
			provID: 102,
			live: []providers.Model{
				{ID: "deepseek-4.1-flash-1017", Root: "DeepSeek-V4.1-Flash-1214", Window: 1048576, OwnedBy: "local"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "deepseek-4.1-flash-1017",
			wantRecorded: "DeepSeek-V4.1-Flash-1214",
		},
		{
			name:   "multi-alias single-root proxy (@Dooner)",
			provID: 103,
			live: []providers.Model{
				{ID: "DeepSeek-V4.1-Flash", Root: "DeepSeek-V4.1-Flash-1214", Window: 1048576, OwnedBy: "local"},
				{ID: "deepseek-4.1-flash-1017", Root: "DeepSeek-V4.1-Flash-1214", Window: 1048576, OwnedBy: "local"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "DeepSeek-V4.1-Flash",
			wantRecorded: "DeepSeek-V4.1-Flash-1214",
		},
		{
			name:   "single-root proxy silently upgraded to newer checkpoint",
			provID: 104,
			live: []providers.Model{
				{ID: "DeepSeek-V4.1-Flash", Root: "DeepSeek-V4.1-Flash-1225", Window: 1048576, OwnedBy: "local"},
				{ID: "deepseek-4.1-flash-1017", Root: "DeepSeek-V4.1-Flash-1225", Window: 1048576, OwnedBy: "local"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "DeepSeek-V4.1-Flash",
			wantRecorded: "DeepSeek-V4.1-Flash-1225",
		},
		{
			name:   "direct flare server with 40-char hex root hash keeps canonical recorded name",
			provID: 105,
			live: []providers.Model{
				{ID: "DeepSeek-V4.1-Flash-1214", Root: "1589ebaad349c28fa53ee02584ff0b48c1728522", Window: 1048576, OwnedBy: "flare"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "DeepSeek-V4.1-Flash-1214",
			wantRecorded: "deepseek-4.1-flash-1214",
		},
		{
			name:   "local filesystem path root is ignored",
			provID: 106,
			live: []providers.Model{
				{ID: "deepseek-4.1-flash-1214", Root: "/models/deepseek-v4.1-flash-1214"},
			},
			canonical:    "deepseek-4.1-flash-1214",
			wantWire:     "deepseek-4.1-flash-1214",
			wantRecorded: "deepseek-4.1-flash-1214",
		},
		{
			name:   "multi-model provider does not rewrite unrelated model",
			provID: 107,
			live: []providers.Model{
				{ID: "gpt-4o", Root: "gpt-4o"},
				{ID: "gpt-4o-mini", Root: "gpt-4o-mini"},
			},
			canonical:    "gpt-5",
			wantWire:     "gpt-5",
			wantRecorded: "gpt-5",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.live != nil {
				e.ui.recordLiveModels(tc.provID, tc.live, nil)
			}
			gotWire, gotRecorded := e.ui.resolveProviderModel(tc.provID, tc.canonical)
			if gotWire != tc.wantWire || gotRecorded != tc.wantRecorded {
				t.Fatalf("resolveProviderModel(%d, %q) = (wire=%q, recorded=%q); want (wire=%q, recorded=%q)",
					tc.provID, tc.canonical, gotWire, gotRecorded, tc.wantWire, tc.wantRecorded)
			}
		})
	}
}

// End-to-end check: an aliased provider serving id="deepseek-4.1-flash-1017" with
// root="DeepSeek-V4.1-Flash-1214" receives "deepseek-4.1-flash-1017" on the wire and records
// "DeepSeek-V4.1-Flash-1214" in agent_runs.
func TestStartAgentSendsAdvertisedModelAndRecordsRoot(t *testing.T) {
	e := newEnv(t)
	derek := e.user("derek", true)
	ws, err := e.st.CreateWorkspace("o/r", derek, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var wireModels []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"list","data":[{"id":"deepseek-4.1-flash-1017","root":"DeepSeek-V4.1-Flash-1214","owned_by":"local","max_model_len":1048576}]}`)
		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			wireModels = append(wireModels, req.Model)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"finish","arguments":"{\"status\":\"met\",\"report\":\"All clear.\"}"}}]}}],"usage":{"prompt_tokens":50,"completion_tokens":10}}`)
		default:
			t.Logf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	p, err := e.st.CreateProvider(store.ProviderEdit{
		Name:     "epyc-flare0",
		Kind:     store.KindOpenAI,
		Endpoint: srv.URL + "/v1",
		Key:      "k",
	}, derek)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetProviderModels(p.ID, []string{"deepseek-4.1-flash-1214"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.LendProvider(p, []int64{ws.ID}, derek); err != nil {
		t.Fatal(err)
	}

	// Probe live /v1/models just like CheckRoutes does at startup.
	e.ui.CheckRoutes(context.Background())

	n := workflow.Node{ID: "a1", Type: workflow.Agent, Name: "Quick Check"}
	a := workflow.AgentSettings{
		Model:       workflow.ModelRef{Provider: 0, Model: "deepseek-4.1-flash-1214"},
		Instruction: "Say hi.",
		Goal:        "Respond.",
		MaxTurns:    5,
		MaxMinutes:  5,
		NoTools:     true,
	}
	runID, err := e.ui.startAgent(context.Background(), ws, workflow.PR, n, a, map[string]string{}, derek, false, 42)
	if err != nil {
		t.Fatalf("startAgent: %v", err)
	}

	// Wait for the background run to finish.
	deadline := time.Now().Add(5 * time.Second)
	var run *store.AgentRun
	for time.Now().Before(deadline) {
		run, err = e.st.AgentRun(runID)
		if err == nil && run.Status != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if run == nil || run.Status == "running" {
		t.Fatalf("agent run %d did not finish: %+v", runID, run)
	}
	if run.Status != "met" && run.Status != "done" {
		t.Fatalf("agent run %d unexpected status=%q run=%+v", runID, run.Status, run)
	}
	if run.Model != "DeepSeek-V4.1-Flash-1214" {
		t.Fatalf("recorded agent_runs.model = %q; want %q", run.Model, "DeepSeek-V4.1-Flash-1214")
	}
	mu.Lock()
	gotWire := append([]string(nil), wireModels...)
	mu.Unlock()
	if len(gotWire) == 0 || gotWire[0] != "deepseek-4.1-flash-1017" {
		t.Fatalf("wire models sent to /v1/chat/completions = %v; want [deepseek-4.1-flash-1017]", gotWire)
	}
}
