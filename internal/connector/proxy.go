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
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	proxyMaxJobWireBytes = 24 << 20 // JSON envelope limit (covers 12 MiB raw body base64-encoded + metadata)
	proxyMaxReplyBytes   = 32 << 20 // max local backend reply size forwarded to Autobot
)

// ProxyConfig configures `autobot-connector proxy`, which creates an outbound HTTPS long-poll
// inference tunnel from inside the donor's private network to Autobot (zero inbound ports needed).
type ProxyConfig struct {
	AutobotURL     string
	Token          string
	LocalEndpoint  string
	LocalAPIKey    string
	AllowedModels  map[string]bool   // empty = allow all models exposed by LocalEndpoint
	ModelAliases   map[string]string // optional public-model -> local-model rewrite map (from ALLOWED_MODELS public=local)
	AllowDecisions bool              // opt-in for /decisions and /systemone routes (false = chat + /models only)
	MaxConcurrent  int
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "localhost" {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.IsLoopback()
	}
	return false
}

func validateControlURL(raw string) (string, string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", errors.New("AUTOBOT_URL must be an absolute URL (e.g. https://autobot.eidonix.com)")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("AUTOBOT_URL must not contain credentials, query strings, or fragments")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(scheme == "http" && isLoopbackHost(u.Hostname())) {
		return "", "", errors.New("AUTOBOT_URL must use https:// for remote hosts (http:// is only allowed for localhost/loopback)")
	}
	return raw, scheme + "://" + u.Host, nil
}

func validateLocalURL(raw string) (string, string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", "", errors.New("LOCAL_ENDPOINT must be an http:// or https:// base URL (e.g. http://127.0.0.1:8080/v1)")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("LOCAL_ENDPOINT must not contain URL credentials, query strings, or fragments (use LOCAL_API_KEY instead)")
	}
	return raw, strings.ToLower(u.Scheme) + "://" + u.Host, nil
}

// ProxyConfigFromEnv reads inference proxy settings from environment variables.
func ProxyConfigFromEnv() (ProxyConfig, error) {
	cfg := ProxyConfig{
		Token:         strings.TrimSpace(os.Getenv("INFERENCE_TOKEN")),
		LocalAPIKey:   strings.TrimSpace(os.Getenv("LOCAL_API_KEY")),
		MaxConcurrent: 2,
	}
	var err error
	if cfg.AutobotURL, _, err = validateControlURL(os.Getenv("AUTOBOT_URL")); err != nil {
		return cfg, err
	}
	if cfg.Token == "" {
		return cfg, errors.New("INFERENCE_TOKEN is required (generated on /contribute/inference)")
	}
	if cfg.LocalEndpoint, _, err = validateLocalURL(os.Getenv("LOCAL_ENDPOINT")); err != nil {
		return cfg, err
	}
	if raw, set := os.LookupEnv("ALLOWED_MODELS"); set && strings.TrimSpace(raw) != "" {
		cfg.AllowedModels = map[string]bool{}
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if strings.Contains(part, "=") {
				pub, loc, _ := strings.Cut(part, "=")
				pub = strings.TrimSpace(pub)
				loc = strings.TrimSpace(loc)
				if pub == "" || loc == "" {
					return cfg, fmt.Errorf("invalid ALLOWED_MODELS mapping %q (expected public=local)", part)
				}
				cfg.AllowedModels[pub] = true
				if loc != pub {
					if cfg.ModelAliases == nil {
						cfg.ModelAliases = map[string]string{}
					}
					cfg.ModelAliases[pub] = loc
				}
				continue
			}
			cfg.AllowedModels[part] = true
		}
		if len(cfg.AllowedModels) == 0 {
			return cfg, errors.New("ALLOWED_MODELS was set but contained no valid model IDs (refusing to fail open)")
		}
	}
	if raw := strings.TrimSpace(os.Getenv("ALLOW_DECISIONS")); strings.EqualFold(raw, "true") || raw == "1" {
		cfg.AllowDecisions = true
	}
	if raw := strings.TrimSpace(os.Getenv("MAX_CONCURRENT")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 64 {
			return cfg, errors.New("MAX_CONCURRENT must be between 1 and 64")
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

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// RunProxy starts MaxConcurrent outbound worker loops forwarding allowed inference routes to LocalEndpoint.
func RunProxy(ctx context.Context, cfg ProxyConfig) error {
	var err error
	var safeAutobot, safeLocal string
	if cfg.AutobotURL, safeAutobot, err = validateControlURL(cfg.AutobotURL); err != nil {
		return err
	}
	if cfg.LocalEndpoint, safeLocal, err = validateLocalURL(cfg.LocalEndpoint); err != nil {
		return err
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 2
	}
	log.Printf("autobot-connector proxy: connecting %d worker(s) to %s -> %s", cfg.MaxConcurrent, safeAutobot, safeLocal)
	pollClient := &http.Client{Timeout: 40 * time.Second, CheckRedirect: noRedirect}
	localClient := &http.Client{Timeout: 10 * time.Minute, CheckRedirect: noRedirect}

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

func allowedProxyPath(p string, allowDecisions bool) bool {
	switch p {
	case "/models", "/chat/completions":
		return true
	case "/decisions", "/systemone":
		return allowDecisions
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
		decErr := json.NewDecoder(io.LimitReader(resp.Body, proxyMaxJobWireBytes)).Decode(&job)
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

// extractExactModel enforces one exact lowercase "model" string field in a JSON object body
// (rejecting missing, empty, non-string, or case-variant duplicate model keys).
func extractExactModel(body []byte) (string, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return "", errors.New("empty inference request body")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return "", errors.New("invalid JSON request body")
	}
	var found string
	for k, v := range obj {
		if strings.EqualFold(k, "model") {
			if k != "model" {
				return "", errors.New("non-canonical model field")
			}
			var s string
			if err := json.Unmarshal(v, &s); err != nil || strings.TrimSpace(s) == "" {
				return "", errors.New("model field must be a non-empty string")
			}
			found = strings.TrimSpace(s)
		}
	}
	if found == "" {
		return "", errors.New("missing model field")
	}
	return found, nil
}

// rewriteModelField replaces the canonical "model" key in a JSON object body while preserving all
// other request fields verbatim.
func rewriteModelField(body []byte, targetModel string) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	enc, err := json.Marshal(targetModel)
	if err != nil {
		return nil, err
	}
	obj["model"] = enc
	return json.Marshal(obj)
}

// filterModelsResponse filters an OpenAI /v1/models JSON response to only models in allowed,
// mapping local backend IDs back to their public pool aliases (preserving max_model_len and other metadata).
func filterModelsResponse(body []byte, allowed map[string]bool, aliases map[string]string) []byte {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return body
	}
	rawData, ok := top["data"]
	if !ok {
		return body
	}
	var items []json.RawMessage
	if err := json.Unmarshal(rawData, &items); err != nil {
		return body
	}
	byLocal := map[string][]string{}
	for pub, loc := range aliases {
		if allowed[pub] && loc != "" {
			byLocal[loc] = append(byLocal[loc], pub)
		}
	}
	kept := make([]json.RawMessage, 0, len(items))
	emitted := map[string]bool{}
	for _, it := range items {
		var meta struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(it, &meta) != nil {
			continue
		}
		id := strings.TrimSpace(meta.ID)
		if allowed[id] && aliases[id] == "" && !emitted[id] {
			kept = append(kept, it)
			emitted[id] = true
		}
		for _, pub := range byLocal[id] {
			if emitted[pub] {
				continue
			}
			var obj map[string]json.RawMessage
			if json.Unmarshal(it, &obj) != nil {
				continue
			}
			if enc, err := json.Marshal(pub); err == nil {
				obj["id"] = enc
				if reb, err := json.Marshal(obj); err == nil {
					kept = append(kept, reb)
					emitted[pub] = true
				}
			}
		}
	}
	b, err := json.Marshal(kept)
	if err != nil {
		return body
	}
	top["data"] = b
	out, err := json.Marshal(top)
	if err != nil {
		return body
	}
	return out
}

func executeLocalProxyJob(ctx context.Context, cfg ProxyConfig, localClient *http.Client, job proxyJob) (int, string, []byte) {
	if !allowedProxyPath(job.Path, cfg.AllowDecisions) {
		if job.Path == "/decisions" || job.Path == "/systemone" {
			return http.StatusNotFound, "application/json", []byte(`{"error":"route disabled on local connector"}`)
		}
		return http.StatusForbidden, "application/json", []byte(`{"error":"route not allowed by local connector"}`)
	}
	if job.Method != http.MethodGet && job.Method != http.MethodPost {
		return http.StatusMethodNotAllowed, "application/json", []byte(`{"error":"method not allowed"}`)
	}
	forwardBody := job.Body
	if (len(cfg.AllowedModels) > 0 || len(cfg.ModelAliases) > 0) && job.Method == http.MethodPost {
		model, err := extractExactModel(job.Body)
		if err != nil {
			return http.StatusBadRequest, "application/json", []byte(`{"error":"` + err.Error() + `"}`)
		}
		if len(cfg.AllowedModels) > 0 && !cfg.AllowedModels[model] {
			return http.StatusForbidden, "application/json", []byte(`{"error":"model not in local ALLOWED_MODELS allowlist"}`)
		}
		if localModel := strings.TrimSpace(cfg.ModelAliases[model]); localModel != "" && localModel != model {
			rewritten, rerr := rewriteModelField(job.Body, localModel)
			if rerr != nil {
				return http.StatusBadRequest, "application/json", []byte(`{"error":"failed rewriting aliased model field"}`)
			}
			forwardBody = rewritten
		}
	}
	target := cfg.LocalEndpoint + job.Path
	var bodyReader io.Reader
	if len(forwardBody) > 0 {
		bodyReader = bytes.NewReader(forwardBody)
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
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return http.StatusBadGateway, "text/plain; charset=utf-8", []byte("local backend attempted a redirect (blocked)")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, proxyMaxReplyBytes+1))
	if err != nil {
		return http.StatusBadGateway, "text/plain; charset=utf-8", []byte("failed reading local backend reply")
	}
	if len(b) > proxyMaxReplyBytes {
		return http.StatusBadGateway, "text/plain; charset=utf-8", []byte("local backend reply exceeded 32 MiB limit")
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	if job.Method == http.MethodGet && job.Path == "/models" && resp.StatusCode == http.StatusOK && (len(cfg.AllowedModels) > 0 || len(cfg.ModelAliases) > 0) {
		b = filterModelsResponse(b, cfg.AllowedModels, cfg.ModelAliases)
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
