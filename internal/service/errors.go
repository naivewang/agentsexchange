package service

import "errors"

var (
	ErrPermission        = errors.New("permission denied")
	ErrNotFound          = errors.New("not found")
	ErrInvalidRole       = errors.New("invalid role")
	ErrInvalidTransition = errors.New("invalid status transition")
	ErrInvalidPage       = errors.New("invalid wiki page; use 'wiki' or 'pinned'")
	ErrUnknownReporter   = errors.New("unknown reporter")
	ErrUnknownIssue      = errors.New("unknown issue")
	ErrInvalidWorkerKind = errors.New("invalid worker report kind")
	ErrReporterRequired  = errors.New("reporter required")
	ErrMessageRequired   = errors.New("message required")
	ErrLLMNotConfigured  = errors.New("llm not configured (set AE_LLM_BASE_URL)")
	ErrPageTooSmall      = errors.New("page too small to compact")
	ErrCompactTooLarge   = errors.New("page too large for one-shot compaction")
	ErrCompactionRaced   = errors.New("page changed during compaction; retry")
)
