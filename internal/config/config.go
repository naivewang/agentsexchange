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
	return c
}
