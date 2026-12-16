package config

import (
	"os"
	"strconv"
	"time"
)

type Config struct {
	Addr            string // HTTP listen address
	DSN             string // Postgres DSN
	Migrations      string // migrations directory
	BootstrapInvite string // one-time invite code for the first human account

	// Per-client-IP limits on unauthenticated entry points (0 disables).
	RegisterLimit   int           // register calls per window
	RegisterWindow  time.Duration
	LoginLimit      int           // login attempts per window (slows passkey guessing)
	LoginWindow     time.Duration

	// LoginAnyIP (AE_LOGIN_ANY_IP=1) disables the last-login-IP pin that
	// keeps a copied passkey from being replayed on another machine.
	LoginAnyIP bool

	// MentionDedupeMin (AE_MENTION_DEDUPE_MIN, default 60, 0 disables) —
	// collapse repeat mention notifications from the same actor about the
	// same ref within this window.
	MentionDedupeMin int

	// LLM gateway (OpenAI-compatible): /v1/chat/completions + /v1/models for
	// platform-token holders, and the same upstream powers server-side
	// features (page compaction). BaseURL empty = disabled.
	LLMBaseURL string // AE_LLM_BASE_URL, e.g. http://10.0.0.78:8080/v1
	LLMAPIKey  string // AE_LLM_API_KEY ("none"/"" for local servers)
	LLMModel   string // AE_LLM_MODEL; empty = resolve from the upstream
	// LLMTimeout per request (AE_LLM_TIMEOUT seconds, default 300 — reasoning
	// models can be slow). LLMLimit requests per principal per 15m window
	// (AE_LLM_LIMIT, default 30, 0 disables).
	LLMTimeout time.Duration
	LLMLimit   int

	// Page compaction: LLM-summarize the older part of an oversized workspace
	// page, keeping the recent tail verbatim. Threshold in chars
	// (AE_COMPACTION_THRESHOLD, default 20000, 0 disables auto-compaction);
	// Keep = chars of the recent tail preserved verbatim
	// (AE_COMPACTION_KEEP, default 6000).
	CompactThreshold int
	CompactKeep      int
}

func Load() Config {
	c := Config{
		Addr:       ":8080",
		DSN:        "postgres://agentsexchange:agentsExchange@localhost:5432/agentsexchange",
		Migrations: "migrations",
	}
	if v := os.Getenv("AE_ADDR"); v != "" {
		c.Addr = v
	}
	if v := os.Getenv("AE_DSN"); v != "" {
		c.DSN = v
	}
	if v := os.Getenv("AE_MIGRATIONS"); v != "" {
		c.Migrations = v
	}
	if v := os.Getenv("AE_BOOTSTRAP_INVITE"); v != "" {
		c.BootstrapInvite = v
	}
	c.RegisterLimit, c.RegisterWindow = 20, time.Hour
	c.LoginLimit, c.LoginWindow = 60, 15*time.Minute
	if v := os.Getenv("AE_REG_LIMIT"); v != "" {
		c.RegisterLimit, _ = strconv.Atoi(v)
	}
	if v := os.Getenv("AE_LOGIN_LIMIT"); v != "" {
		c.LoginLimit, _ = strconv.Atoi(v)
	}
	switch os.Getenv("AE_LOGIN_ANY_IP") {
	case "1", "true", "yes":
		c.LoginAnyIP = true
	}
	c.MentionDedupeMin = 60
	if v := os.Getenv("AE_MENTION_DEDUPE_MIN"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.MentionDedupeMin = n
		}
	}
	if v := os.Getenv("AE_LLM_BASE_URL"); v != "" {
		c.LLMBaseURL = v
	}
	if v := os.Getenv("AE_LLM_API_KEY"); v != "" {
		c.LLMAPIKey = v
	}
	if v := os.Getenv("AE_LLM_MODEL"); v != "" {
		c.LLMModel = v
	}
	c.LLMTimeout = 300 * time.Second
	if v := os.Getenv("AE_LLM_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.LLMTimeout = time.Duration(n) * time.Second
		}
	}
	c.LLMLimit = 30
	if v := os.Getenv("AE_LLM_LIMIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.LLMLimit = n
		}
	}
	c.CompactThreshold = 20000
	if v := os.Getenv("AE_COMPACTION_THRESHOLD"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.CompactThreshold = n
		}
	}
	c.CompactKeep = 6000
	if v := os.Getenv("AE_COMPACTION_KEEP"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.CompactKeep = n
		}
	}
	return c
}
