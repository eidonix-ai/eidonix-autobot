package connector

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProxyConfigFromEnvAliasesAndMaxConcurrent64(t *testing.T) {
	t.Setenv("AUTOBOT_URL", "https://autobot.eidonix.com")
	t.Setenv("INFERENCE_TOKEN", "ab_inf_test")
	t.Setenv("LOCAL_ENDPOINT", "http://127.0.0.1:8000/v1")
	t.Setenv("ALLOWED_MODELS", "deepseek-4.1-flash-1017=DeepSeek-V4.1-Flash-1017, GLM-5.3-Flash")
	t.Setenv("MAX_CONCURRENT", "64")

	cfg, err := ProxyConfigFromEnv()
	if err != nil {
		t.Fatalf("ProxyConfigFromEnv: %v", err)
	}
	if cfg.MaxConcurrent != 64 {
		t.Fatalf("MaxConcurrent = %d, want 64", cfg.MaxConcurrent)
	}
	if !cfg.AllowedModels["deepseek-4.1-flash-1017"] || !cfg.AllowedModels["GLM-5.3-Flash"] {
		t.Fatalf("unexpected AllowedModels: %+v", cfg.AllowedModels)
	}
	if got := cfg.ModelAliases["deepseek-4.1-flash-1017"]; got != "DeepSeek-V4.1-Flash-1017" {
		t.Fatalf("ModelAliases[deepseek-4.1-flash-1017] = %q, want DeepSeek-V4.1-Flash-1017", got)
	}

	// Reject >64 and malformed alias mappings.
	t.Setenv("MAX_CONCURRENT", "65")
	if _, err := ProxyConfigFromEnv(); err == nil {
		t.Fatalf("expected error for MAX_CONCURRENT=65")
	}
	t.Setenv("MAX_CONCURRENT", "4")
	t.Setenv("ALLOWED_MODELS", "deepseek-4.1-flash-1017=")
	if _, err := ProxyConfigFromEnv(); err == nil {
		t.Fatalf("expected error for malformed empty-target ALLOWED_MODELS mapping")
	}
}

func TestExecuteLocalProxyJobRewritesAliasedModelAndModelsList(t *testing.T) {
	var seenModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"DeepSeek-V4.1-Flash-1017","max_model_len":1048576},{"id":"unlisted-secret-model","max_model_len":8192}]}`))
		case "/v1/chat/completions":
			b, _ := io.ReadAll(r.Body)
			var req struct {
				Model       string  `json:"model"`
				Temperature float64 `json:"temperature"`
			}
			_ = json.Unmarshal(b, &req)
			seenModel = req.Model
			if req.Model != "DeepSeek-V4.1-Flash-1017" {
				http.Error(w, "unknown model", http.StatusNotFound)
				return
			}
			if req.Temperature != 0.25 {
				http.Error(w, "lost extra field", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := ProxyConfig{
		LocalEndpoint: srv.URL + "/v1",
		AllowedModels: map[string]bool{"deepseek-4.1-flash-1017": true},
		ModelAliases:  map[string]string{"deepseek-4.1-flash-1017": "DeepSeek-V4.1-Flash-1017"},
	}

	// 1. GET /models remaps DeepSeek-V4.1-Flash-1017 -> deepseek-4.1-flash-1017 while preserving max_model_len and dropping unlisted models.
	status, _, body := executeLocalProxyJob(context.Background(), cfg, srv.Client(), proxyJob{
		ID: "j1", Method: http.MethodGet, Path: "/models",
	})
	if status != http.StatusOK {
		t.Fatalf("GET /models status = %d body=%s", status, body)
	}
	if !strings.Contains(string(body), `"id":"deepseek-4.1-flash-1017"`) || !strings.Contains(string(body), `"max_model_len":1048576`) {
		t.Fatalf("unexpected /models body: %s", body)
	}
	if strings.Contains(string(body), "unlisted-secret-model") {
		t.Fatalf("/models leaked unlisted model: %s", body)
	}

	// 2. POST /chat/completions with public model rewrites to local model while preserving extra JSON fields.
	status, _, body = executeLocalProxyJob(context.Background(), cfg, srv.Client(), proxyJob{
		ID:     "j2",
		Method: http.MethodPost,
		Path:   "/chat/completions",
		Body:   []byte(`{"model":"deepseek-4.1-flash-1017","temperature":0.25,"messages":[{"role":"user","content":"hi"}]}`),
	})
	if status != http.StatusOK || seenModel != "DeepSeek-V4.1-Flash-1017" {
		t.Fatalf("POST /chat/completions status=%d seenModel=%q body=%s", status, seenModel, body)
	}

	// 3. Direct request for unallowed model is rejected locally.
	status, _, _ = executeLocalProxyJob(context.Background(), cfg, srv.Client(), proxyJob{
		ID:     "j3",
		Method: http.MethodPost,
		Path:   "/chat/completions",
		Body:   []byte(`{"model":"unlisted-secret-model","messages":[{"role":"user","content":"hi"}]}`),
	})
	if status != http.StatusForbidden {
		t.Fatalf("expected 403 for unallowed model, got %d", status)
	}
}
