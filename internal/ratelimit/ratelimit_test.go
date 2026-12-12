package ratelimit

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestAllowWithinLimit(t *testing.T) {
	l := New(3, time.Minute)
	for i := 0; i < 3; i++ {
		if !l.Allow("a") {
			t.Fatalf("hit %d should be allowed", i+1)
		}
	}
	if l.Allow("a") {
		t.Fatal("4th hit within window should be rejected")
	}
	if !l.Allow("b") {
		t.Fatal("different key should have its own budget")
	}
}

func TestRetryAfter(t *testing.T) {
	l := New(2, time.Minute)
	l.Allow("a")
	l.Allow("a")
	ra := l.RetryAfter("a")
	if ra <= 0 || ra > time.Minute {
		t.Fatalf("RetryAfter = %v, want in (0, window]", ra)
	}
	if got := l.RetryAfter("b"); got != 0 {
		t.Fatalf("RetryAfter for fresh key = %v, want 0", got)
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "1.2.3.4:5678"
	if got := ClientIP(r); got != "1.2.3.4" {
		t.Fatalf("ClientIP = %q", got)
	}
	r2 := httptest.NewRequest("GET", "/", nil)
	r2.RemoteAddr = "5.6.7.8:9"
	r2.Header.Set("X-Forwarded-For", "9.9.9.9, 10.0.0.1")
	if got := ClientIP(r2); got != "9.9.9.9" {
		t.Fatalf("ClientIP with XFF = %q", got)
	}
}
