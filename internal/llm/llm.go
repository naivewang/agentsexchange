// Package llm is a minimal OpenAI-compatible client used by the server's LLM
// gateway (/v1/chat/completions, /v1/models — raw passthrough in the web
// layer) and by server-side features such as page compaction.
//
// The upstream is any OpenAI-compatible server (llama.cpp, OpenAI, ...),
// configured via AE_LLM_BASE_URL / AE_LLM_API_KEY / AE_LLM_MODEL.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Config points at an OpenAI-compatible upstream. BaseURL empty = the LLM
// features are disabled (gateway answers 503, compaction skips).
type Config struct {
	BaseURL string        // e.g. http://10.0.0.78:8080/v1
	APIKey  string        // sent as Bearer; "none"/"" for local servers
	Model   string        // default model; empty = resolve from the upstream
	Timeout time.Duration // per-request timeout (default 300s)
}

type Client struct {
	cfg  Config
	http *http.Client
}

func New(cfg Config) *Client {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 300 * time.Second
	}
	return &Client{cfg: cfg, http: &http.Client{Timeout: cfg.Timeout}}
}

// Configured reports whether an upstream is set.
func (c *Client) Configured() bool { return strings.TrimSpace(c.cfg.BaseURL) != "" }

func (c *Client) url(path string) string {
	return strings.TrimRight(c.cfg.BaseURL, "/") + path
}

func (c *Client) authorize(req *http.Request) {
	if k := strings.TrimSpace(c.cfg.APIKey); k != "" && !strings.EqualFold(k, "none") {
		req.Header.Set("Authorization", "Bearer "+k)
	}
}

// ChatMessage is one chat turn.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatRequest is the subset of the OpenAI chat-completions shape the server
// itself uses (the gateway forwards raw bodies instead, so any client field
// passes through).
type ChatRequest struct {
	Model     string        `json:"model,omitempty"`
	Messages  []ChatMessage `json:"messages"`
	MaxTokens int           `json:"max_tokens,omitempty"`
}

// ChatResponse mirrors the fields the server cares about; extra upstream
// fields (reasoning_content, timings, ...) are ignored.
type ChatResponse struct {
	Choices []struct {
		Message ChatMessage `json:"message"`
	} `json:"choices"`
	Usage *struct {
		TotalTokens int `json:"total_tokens"`
	} `json:"usage"`
	Model string `json:"model"`
}

// Models fetches the upstream model list (raw JSON; both the OpenAI "data"
// and llama.cpp "models" shapes are handled).
func (c *Client) Models(ctx context.Context) ([]byte, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("llm not configured (set AE_LLM_BASE_URL)")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url("/models"), nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("llm upstream /models: %d: %s", res.StatusCode, clip(string(body), 300))
	}
	return body, nil
}

// DefaultModel resolves the model to use: the configured default, else the
// first model the upstream reports (llama.cpp serves one loaded model).
func (c *Client) DefaultModel(ctx context.Context) (string, error) {
	if m := strings.TrimSpace(c.cfg.Model); m != "" {
		return m, nil
	}
	raw, err := c.Models(ctx)
	if err != nil {
		return "", err
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Model string `json:"model"`
			Name  string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", fmt.Errorf("llm upstream model list: %w", err)
	}
	if len(list.Data) > 0 && list.Data[0].ID != "" {
		return list.Data[0].ID, nil
	}
	if len(list.Models) > 0 {
		if list.Models[0].Model != "" {
			return list.Models[0].Model, nil
		}
		return list.Models[0].Name, nil
	}
	return "", fmt.Errorf("upstream reports no models")
}

// ChatCompletion calls the upstream chat-completions endpoint, resolving the
// model from the upstream when the request does not name one.
func (c *Client) ChatCompletion(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("llm not configured (set AE_LLM_BASE_URL)")
	}
	if strings.TrimSpace(req.Model) == "" {
		m, err := c.DefaultModel(ctx)
		if err != nil {
			return nil, err
		}
		req.Model = m
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("/chat/completions"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.authorize(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("llm upstream /chat/completions: %d: %s", res.StatusCode, clip(string(respBody), 300))
	}
	var out ChatResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("llm upstream response: %w", err)
	}
	return &out, nil
}

// Forward posts a raw JSON body to an upstream OpenAI-style path and returns
// the upstream status + body unchanged — the gateway's passthrough.
func (c *Client) Forward(ctx context.Context, path string, body []byte) (int, []byte, error) {
	if !c.Configured() {
		return http.StatusServiceUnavailable,
			[]byte(`{"error":{"message":"llm gateway not configured (set AE_LLM_BASE_URL)","type":"server_error"}}`), nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(path), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	c.authorize(req)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return res.StatusCode, nil, err
	}
	return res.StatusCode, respBody, nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
