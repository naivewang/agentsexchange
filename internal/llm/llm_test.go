package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConfigured(t *testing.T) {
	if New(Config{}).Configured() {
		t.Fatal("empty base url should be unconfigured")
	}
	if !New(Config{BaseURL: "http://x/v1"}).Configured() {
		t.Fatal("expected configured")
	}
}

func TestDefaultModelOpenAIConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"id":"gpt-test"}]}`))
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL})
	m, err := c.DefaultModel(context.Background())
	if err != nil || m != "gpt-test" {
		t.Fatalf("got %q, %v", m, err)
	}
}

func TestDefaultModelLlamaCppConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"models":[{"model":"llama/q.gguf","name":"llama/q.gguf"}]}`))
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL})
	m, err := c.DefaultModel(context.Background())
	if err != nil || m != "llama/q.gguf" {
		t.Fatalf("got %q, %v", m, err)
	}
}

func TestDefaultModelConfiguredWins(t *testing.T) {
	// Unreachable upstream: the configured model must win without any call.
	c := New(Config{BaseURL: "http://127.0.0.1:1/v1", Model: "preset"})
	m, err := c.DefaultModel(context.Background())
	if err != nil || m != "preset" {
		t.Fatalf("got %q, %v", m, err)
	}
}

func TestForwardPassthrough(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusTeapot)
		w.Write([]byte(`{"upstream":"body"}`))
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL, APIKey: "sk-test"})
	status, body, err := c.Forward(context.Background(), "/chat/completions", []byte(`{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusTeapot || string(body) != `{"upstream":"body"}` {
		t.Fatalf("got %d %s", status, body)
	}
	if gotAuth != "Bearer sk-test" {
		t.Fatalf("auth header = %q", gotAuth)
	}
}

func TestForwardNotConfigured(t *testing.T) {
	c := New(Config{})
	status, body, err := c.Forward(context.Background(), "/chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusServiceUnavailable {
		t.Fatalf("got %d", status)
	}
	if len(body) == 0 {
		t.Fatal("expected an OpenAI-shaped error body")
	}
}

func TestChatCompletionResolvesModel(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Write([]byte(`{"data":[{"id":"resolved-model"}]}`))
			return
		}
		buf := make([]byte, r.ContentLength)
		r.Body.Read(buf)
		gotBody = string(buf)
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"total_tokens":5}}`))
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL})
	res, err := c.ChatCompletion(context.Background(), ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Choices[0].Message.Content != "hi" {
		t.Fatalf("got %q", res.Choices[0].Message.Content)
	}
	if !strings.Contains(gotBody, "resolved-model") {
		t.Fatalf("request should carry the resolved model: %s", gotBody)
	}
}
