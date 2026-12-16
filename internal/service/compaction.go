package service

// Page compaction: oversized workspace pages (pinned/wiki) are append-only
// journals that grow without bound; compaction LLM-summarizes the older part
// into a digest and keeps the recent tail verbatim. The LLM itself is a
// separate concern (internal/llm + the /v1 gateway); compaction is its first
// consumer. Auto-compaction triggers after wiki appends/writes above
// AE_COMPACTION_THRESHOLD; the compact_page MCP tool compacts on demand.

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"agentsExchange/internal/auth"
	"agentsExchange/internal/llm"
)

const (
	// minCompactOld is the smallest older part worth summarizing; below it a
	// page is "too small to compact".
	minCompactOld = 2000
	// compactMaxInput bounds the journal fed to the LLM in one shot (~35k
	// tokens on a 163k-context model). Larger older parts are rejected rather
	// than silently half-compactated.
	compactMaxInput = 120_000
	// compactMaxTokens leaves headroom for reasoning models, which think
	// before answering and can otherwise exhaust the budget.
	compactMaxTokens = 8000

	compactSystemPrompt = "You compact a team workspace's shared journal page. Summarize the provided entries into a dense digest that preserves: decisions and their reasoning, conclusions, current state, open questions, and key names/handles/numbers/ids. Drop pleasantries, repetition, and superseded drafts. Output plain bullet points (each starting with '- '), under 400 words, no preamble or commentary."
)

// CompactResult reports what a compaction did.
type CompactResult struct {
	Before  int    `json:"before"`
	After   int    `json:"after"`
	Summary string `json:"summary"`
}

// compactionSplit splits a page body into the older part (to summarize) and
// the recent tail (kept verbatim). The tail boundary snaps forward to a line
// start so journal entries stay intact. ok=false when there is nothing worth
// compacting (body not meaningfully larger than the kept tail).
func compactionSplit(body string, keep int) (oldPart, keptPart string, ok bool) {
	if len(body) <= keep+minCompactOld {
		return "", "", false
	}
	cut := len(body) - keep
	if idx := strings.IndexByte(body[cut:], '\n'); idx >= 0 {
		cut += idx + 1
	}
	oldPart, keptPart = body[:cut], body[cut:]
	if len(strings.TrimSpace(oldPart)) < minCompactOld {
		return "", "", false
	}
	return oldPart, keptPart, true
}

// CompactPage LLM-compacts a workspace page now (the compact_page MCP tool).
// Members only, like wiki appends. Ignores the auto-compaction threshold; the
// page must still be meaningfully larger than the kept tail.
func (s *Service) CompactPage(ctx context.Context, p *auth.Principal, wsID int64, page string) (*CompactResult, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	if !validWikiPage(page) {
		return nil, ErrInvalidPage
	}
	if p.Kind != "human" && !s.isMember(ctx, wsID, p.ID) {
		return nil, ErrPermission
	}
	if s.llm == nil || !s.llm.Configured() {
		return nil, ErrLLMNotConfigured
	}
	mu := s.pageLock(wsID, page)
	mu.Lock()
	defer mu.Unlock()
	return s.compactPage(ctx, p, wsID, page, false)
}

// maybeAutoCompact fires the background compaction when an append/write just
// pushed a page over the threshold. Never blocks the caller; failures are
// logged and simply retried on the next append.
func (s *Service) maybeAutoCompact(wsID int64, page, body string, p *auth.Principal) {
	if s.compactThreshold <= 0 || len(body) <= s.compactThreshold {
		return
	}
	if s.llm == nil || !s.llm.Configured() {
		return
	}
	go s.autoCompact(wsID, page, p)
}

func (s *Service) autoCompact(wsID int64, page string, p *auth.Principal) {
	mu := s.pageLock(wsID, page)
	mu.Lock()
	defer mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := s.compactPage(ctx, p, wsID, page, true)
	if err != nil {
		log.Printf("agentsExchange: auto-compact ws %d page %s: %v", wsID, page, err)
		return
	}
	if res != nil {
		log.Printf("agentsExchange: auto-compact ws %d page %s: %d → %d chars", wsID, page, res.Before, res.After)
	}
}

// pageLock serializes compactions per page.
func (s *Service) pageLock(wsID int64, page string) *sync.Mutex {
	key := fmt.Sprintf("%d:%s", wsID, page)
	s.compactMu.Lock()
	defer s.compactMu.Unlock()
	mu, ok := s.compactLock[key]
	if !ok {
		mu = &sync.Mutex{}
		s.compactLock[key] = mu
	}
	return mu
}

// compactPage does the work; the per-page lock must be held. auto=true skips
// pages at/below the threshold and treats races as no-ops; auto=false surfaces
// them as errors.
func (s *Service) compactPage(ctx context.Context, p *auth.Principal, wsID int64, page string, auto bool) (*CompactResult, error) {
	var body string
	if err := s.pool.QueryRow(ctx,
		`select body from wiki_pages where workspace_id=$1 and page=$2`, wsID, page,
	).Scan(&body); err != nil {
		return nil, err
	}
	if auto && len(body) <= s.compactThreshold {
		return nil, nil
	}
	oldPart, keptPart, ok := compactionSplit(body, s.compactKeep)
	if !ok {
		if auto {
			return nil, nil
		}
		return nil, ErrPageTooSmall
	}
	if len(oldPart) > compactMaxInput {
		if auto {
			log.Printf("agentsExchange: auto-compact ws %d page %s: older part too large (%d > %d chars), skipped", wsID, page, len(oldPart), compactMaxInput)
			return nil, nil
		}
		return nil, ErrCompactTooLarge
	}
	summary, err := s.summarize(ctx, oldPart)
	if err != nil {
		return nil, err
	}
	newBody := fmt.Sprintf(
		"> 🗜️ Compacted %s by @%s (was %d chars). The digest below summarizes the older journal entries (LLM-generated); everything after the --- line is verbatim.\n\n%s\n\n---\n\n%s",
		time.Now().UTC().Format("2006-01-02 15:04 UTC"), p.Name, len(body), summary, keptPart,
	)
	// Race-safe write: replace only if the page is exactly the body we
	// summarized. A concurrent append in the meantime aborts this round —
	// the next append re-triggers compaction. No data is ever lost.
	tag, err := s.pool.Exec(ctx,
		`update wiki_pages
		    set body = $3, updated_by = $4, updated_at = now()
		  where workspace_id = $1 and page = $2 and body = $5`,
		wsID, page, newBody, p.ID, body,
	)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		if auto {
			return nil, nil
		}
		return nil, ErrCompactionRaced
	}
	return &CompactResult{Before: len(body), After: len(newBody), Summary: summary}, nil
}

func (s *Service) summarize(ctx context.Context, oldPart string) (string, error) {
	res, err := s.llm.ChatCompletion(ctx, llm.ChatRequest{
		Messages: []llm.ChatMessage{
			{Role: "system", Content: compactSystemPrompt},
			{Role: "user", Content: "Journal entries to compact:\n\n" + oldPart},
		},
		MaxTokens: compactMaxTokens,
	})
	if err != nil {
		return "", err
	}
	if len(res.Choices) == 0 {
		return "", fmt.Errorf("llm returned no choices")
	}
	content := strings.TrimSpace(res.Choices[0].Message.Content)
	if content == "" {
		return "", fmt.Errorf("llm returned an empty summary (a reasoning model may have exhausted max_tokens)")
	}
	return content, nil
}
