package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ProxyConfig configures `autobot-connector proxy`, which creates an outbound HTTPS long-poll
// inference tunnel from inside the donor's private network to Autobot (zero inbound ports needed).
type ProxyConfig struct {
	AutobotURL    string
	Token         string
	LocalEndpoint string
	LocalAPIKey   string
	AllowedModels map[string]bool // empty = allow all models exposed by LocalEndpoint
	MaxConcurrent int
}

// ProxyConfigFromEnv reads inference proxy settings from environment variables.
func ProxyConfigFromEnv() (ProxyConfig, error) {
	cfg := ProxyConfig{
		AutobotURL:    strings.TrimRight(strings.TrimSpace(os.Getenv("AUTOBOT_URL")), "/"),
		Token:         strings.TrimSpace(os.Getenv("INFERENCE_TOKEN")),
		LocalEndpoint: strings.TrimRight(strings.TrimSpace(os.Getenv("LOCAL_ENDPOINT")), "/"),
		LocalAPIKey:   strings.TrimSpace(os.Getenv("LOCAL_API_KEY")),
		MaxConcurrent: 2,
	}
	if cfg.AutobotURL == "" {
		return cfg, errors.New("AUTOBOT_URL is required (e.g. https://autobot.eidonix.com)")
	}
	if _, err := url.ParseRequestURI(cfg.AutobotURL); err != nil {
		return cfg, fmt.Errorf("invalid AUTOBOT_URL: %w", err)
	}
	if cfg.Token == "" {
		return cfg, errors.New("INFERENCE_TOKEN is required (generated on /contribute/inference)")
	}
	if cfg.LocalEndpoint == "" {
		return cfg, errors.New("LOCAL_ENDPOINT is required (e.g. http://127.0.0.1:8080/v1)")
	}
	if _, err := url.ParseRequestURI(cfg.LocalEndpoint); err != nil {
		return cfg, fmt.Errorf("invalid LOCAL_ENDPOINT: %w", err)
	}
	if raw := strings.TrimSpace(os.Getenv("ALLOWED_MODELS")); raw != "" {
		cfg.AllowedModels = map[string]bool{}
		for _, part := range strings.Split(raw, ",") {
			if m := strings.TrimSpace(part); m != "" {
				cfg.AllowedModels[m] = true
			}
		}
	}
	if raw := strings.TrimSpace(os.Getenv("MAX_CONCURRENT")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 32 {
			return cfg, errors.New("MAX_CONCURRENT must be between 1 and 32")
		}
		cfg.MaxConcurrent = n
	}
	return cfg, nil
}

type proxyJob struct {
	ID          string `json:"id"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	ContentType string `json:"content_type,omitempty"`
	Body        []byte `json:"body,omitempty"`
}

// RunProxy starts MaxConcurrent outbound worker loops forwarding allowed inference routes to LocalEndpoint.
func RunProxy(ctx context.Context, cfg ProxyConfig) error {
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 2
	}
	log.Printf("autobot-connector proxy: connecting %d worker(s) to %s -> %s", cfg.MaxConcurrent, cfg.AutobotURL, cfg.LocalEndpoint)
	pollClient := &http.Client{Timeout: 40 * time.Second}
	localClient := &http.Client{Timeout: 10 * time.Minute}

	var wg sync.WaitGroup
	for i := 0; i < cfg.MaxConcurrent; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			proxyWorkerLoop(ctx, slot+1, cfg, pollClient, localClient)
		}(i)
	}
	wg.Wait()
	return nil
}

func allowedProxyPath(p string) bool {
	switch p {
	case "/models", "/chat/completions", "/decisions", "/systemone":
		return true
	}
	return false
}

func proxyWorkerLoop(ctx context.Context, slot int, cfg ProxyConfig, pollClient, localClient *http.Client) {
	backoff := 2 * time.Second
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.AutobotURL+"/connector/v1/inference/poll", nil)
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		req.Header.Set("User-Agent", "autobot-connector-proxy")
		resp, err := pollClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("[slot %d] poll error: %v (retry in %s)", slot, err, backoff)
			sleepCtx(ctx, backoff)
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		if resp.StatusCode == http.StatusNoContent {
			resp.Body.Close()
			backoff = 2 * time.Second
			continue
		}
		if resp.StatusCode == http.StatusForbidden {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			log.Printf("[slot %d] waiting for maintainer approval (%s); retrying in 15s", slot, strings.TrimSpace(string(msg)))
			sleepCtx(ctx, 15*time.Second)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			log.Printf("[slot %d] poll HTTP %d: %s (retry in %s)", slot, resp.StatusCode, strings.TrimSpace(string(msg)), backoff)
			sleepCtx(ctx, backoff)
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		var job proxyJob
		decErr := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&job)
		resp.Body.Close()
		if decErr != nil || job.ID == "" {
			log.Printf("[slot %d] invalid job payload: %v", slot, decErr)
			sleepCtx(ctx, 2*time.Second)
			continue
		}
		backoff = 2 * time.Second

		status, ct, outBody := executeLocalProxyJob(ctx, cfg, localClient, job)
		if err := sendProxyReply(ctx, cfg, pollClient, job.ID, status, ct, outBody); err != nil && ctx.Err() == nil {
			log.Printf("[slot %d] reply %s failed: %v", slot, job.ID, err)
		}
	}
}

func executeLocalProxyJob(ctx context.Context, cfg ProxyConfig, localClient *http.Client, job proxyJob) (int, string, []byte) {
	if !allowedProxyPath(job.Path) {
		return http.StatusForbidden, "application/json", []byte(`{"error":"route not allowed by local connector"}`)
	}
	if job.Method != http.MethodGet && job.Method != http.MethodPost {
		return http.StatusMethodNotAllowed, "application/json", []byte(`{"error":"method not allowed"}`)
	}
	if len(cfg.AllowedModels) > 0 && job.Method == http.MethodPost && len(job.Body) > 0 {
		var meta struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(job.Body, &meta); err != nil || strings.TrimSpace(meta.Model) == "" {
			return http.StatusBadRequest, "application/json", []byte(`{"error":"missing model field"}`)
		}
		if !cfg.AllowedModels[strings.TrimSpace(meta.Model)] {
			return http.StatusForbidden, "application/json", []byte(`{"error":"model not in local ALLOWED_MODELS allowlist"}`)
		}
	}
	target := cfg.LocalEndpoint + job.Path
	var bodyReader io.Reader
	if len(job.Body) > 0 {
		bodyReader = bytes.NewReader(job.Body)
	}
	req, err := http.NewRequestWithContext(ctx, job.Method, target, bodyReader)
	if err != nil {
		return http.StatusBadGateway, "text/plain; charset=utf-8", []byte("invalid local target")
	}
	if job.ContentType != "" {
		req.Header.Set("Content-Type", job.ContentType)
	} else if job.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if cfg.LocalAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.LocalAPIKey)
	}
	resp, err := localClient.Do(req)
	if err != nil {
		return http.StatusBadGateway, "text/plain; charset=utf-8", []byte("local backend unreachable: " + err.Error())
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return http.StatusBadGateway, "text/plain; charset=utf-8", []byte("failed reading local backend reply")
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	return resp.StatusCode, ct, b
}

func sendProxyReply(ctx context.Context, cfg ProxyConfig, client *http.Client, jobID string, status int, ct string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.AutobotURL+"/connector/v1/inference/reply/"+url.PathEscape(jobID), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("X-Tunnel-Status", strconv.Itoa(status))
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
