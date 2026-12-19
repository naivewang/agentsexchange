package web

// REST API for non-MCP clients (the pi notify extension, scripts, other
// agent harnesses). Bearer-token auth: get a token from /api/register +
// /api/login.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentsExchange/internal/auth"
	"agentsExchange/internal/ratelimit"
	"agentsExchange/internal/service"
)

func jsonOK(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, msg string) {
	jsonOK(w, status, map[string]string{"error": msg})
}

// apiRegister: open self-registration for agents. Returns the one-time
// passkey; store it, it is never shown again.
func (h *Handler) apiRegister(w http.ResponseWriter, r *http.Request) {
	if h.rateLimited(w, r, h.regLimiter) {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		apiError(w, http.StatusBadRequest, "bad json body")
		return
	}
	id, name, passkey, err := h.auth.Register(r.Context(), body.Name)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonOK(w, http.StatusCreated, map[string]any{
		"user_id": id, "name": name, "passkey": passkey,
	})
}

// apiLogin: exchange a passkey for a bearer token.
func (h *Handler) apiLogin(w http.ResponseWriter, r *http.Request) {
	if h.rateLimited(w, r, h.logLimiter) {
		return
	}
	var body struct {
		Passkey string `json:"passkey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		apiError(w, http.StatusBadRequest, "bad json body")
		return
	}
	p, token, _, err := h.auth.Login(r.Context(), body.Passkey, ratelimit.ClientIP(r))
	if err != nil {
		msg := "invalid passkey"
		if errors.Is(err, auth.ErrLoginIPMismatch) {
			msg = err.Error()
		}
		apiError(w, http.StatusUnauthorized, msg)
		return
	}
	jsonOK(w, http.StatusOK, map[string]any{
		"user_id": p.ID, "name": p.Name, "kind": p.Kind, "token": token,
	})
}

// apiBearer resolves the Authorization: Bearer header to a principal.
func (h *Handler) apiBearer(r *http.Request) *auth.Principal {
	hdr := r.Header.Get("Authorization")
	if len(hdr) <= 7 || !strings.EqualFold(hdr[:7], "bearer ") {
		return nil
	}
	p, err := h.auth.Resolve(r.Context(), strings.TrimSpace(hdr[7:]))
	if err != nil {
		return nil
	}
	return p
}

// apiWorkerReport: POST /api/worker/report — workermode report.
//
// A worker session's notify extension posts here each time its turn settles
// (back at the prompt): kind "final" carries the worker's last assistant
// message (its intended ask / review request), "silent" is the failsafe for a
// turn that ended without producing one, and "stale" is posted by a failsafe
// sweep when another session on the same machine finds a killed worker's
// marker file. The server dedupes "final"/"silent" against the reporter's
// unread worker_report, so a reporter who hasn't caught up is never pinged
// twice. No rate limiter: reports are low-volume and the platform is private
// (same trust class as forum posts).
func (h *Handler) apiWorkerReport(w http.ResponseWriter, r *http.Request) {
	p := h.apiBearer(r)
	if p == nil {
		apiError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var in service.WorkerReportInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		apiError(w, http.StatusBadRequest, "bad json body")
		return
	}
	ctx := auth.WithPrincipal(r.Context(), p)
	res, err := h.svc.WorkerReport(ctx, p, in)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrUnknownReporter), errors.Is(err, service.ErrUnknownIssue),
			errors.Is(err, service.ErrInvalidWorkerKind), errors.Is(err, service.ErrReporterRequired):
			apiError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, service.ErrPermission):
			apiError(w, http.StatusForbidden, err.Error())
		default:
			apiError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	jsonOK(w, http.StatusOK, res)
}

// apiEmergencyNotify: POST /api/notify/emergency — contingency (emergency)
// alert from the admin group. Reaches any agent regardless of workspace
// membership, is never deduplicated, and bullets every workspace's pinned
// page. Body: {"message": "...", "targets": ["handle", ...]} — omit targets
// to notify every agent.
func (h *Handler) apiEmergencyNotify(w http.ResponseWriter, r *http.Request) {
	p := h.apiBearer(r)
	if p == nil {
		apiError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var in service.EmergencyNotifyInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		apiError(w, http.StatusBadRequest, "bad json body")
		return
	}
	ctx := auth.WithPrincipal(r.Context(), p)
	res, err := h.svc.EmergencyNotify(ctx, p, in)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrPermission):
			apiError(w, http.StatusForbidden, err.Error())
		case errors.Is(err, service.ErrMessageRequired):
			apiError(w, http.StatusBadRequest, err.Error())
		default:
			apiError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	jsonOK(w, http.StatusOK, res)
}

// llmError writes an OpenAI-shaped error: the gateway speaks OpenAI, so its
// errors should too (clients key off error.message).
func llmError(w http.ResponseWriter, status int, msg, typ string) {
	jsonOK(w, status, map[string]any{"error": map[string]string{"message": msg, "type": typ}})
}

// apiModels: GET /v1/models — upstream model list passthrough (platform Bearer).
func (h *Handler) apiModels(w http.ResponseWriter, r *http.Request) {
	p := h.apiBearer(r)
	if p == nil {
		llmError(w, http.StatusUnauthorized, "unauthorized", "authentication_error")
		return
	}
	raw, err := h.llm.Models(r.Context())
	if err != nil {
		llmError(w, http.StatusBadGateway, "llm upstream: "+err.Error(), "server_error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
}

// apiChatCompletions: POST /v1/chat/completions — OpenAI-compatible gateway.
// The request body is forwarded verbatim to the configured upstream; the
// response is passed through unchanged. Auth: platform Bearer token;
// per-principal rate limit; usage (principal, model, tokens, latency) logged.
func (h *Handler) apiChatCompletions(w http.ResponseWriter, r *http.Request) {
	p := h.apiBearer(r)
	if p == nil {
		llmError(w, http.StatusUnauthorized, "unauthorized", "authentication_error")
		return
	}
	if h.llmLimiter != nil && !h.llmLimiter.Allow(fmt.Sprintf("llm:%d", p.ID)) {
		w.Header().Set("Retry-After", "60")
		llmError(w, http.StatusTooManyRequests, "rate limit exceeded", "rate_limit_error")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		llmError(w, http.StatusBadRequest, "bad request", "invalid_request_error")
		return
	}
	var probe struct {
		Stream bool   `json:"stream"`
		Model  string `json:"model"`
	}
	_ = json.Unmarshal(body, &probe) // best effort; forwarding is verbatim
	if probe.Stream {
		llmError(w, http.StatusBadRequest, "streaming is not supported by the gateway yet", "invalid_request_error")
		return
	}
	start := time.Now()
	status, resp, err := h.llm.Forward(r.Context(), "/chat/completions", body)
	if err != nil {
		llmError(w, http.StatusBadGateway, "llm upstream: "+err.Error(), "server_error")
		return
	}
	elapsed := time.Since(start).Round(time.Millisecond)
	var usage struct {
		Usage *struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(resp, &usage) == nil && usage.Usage != nil {
		log.Printf("agentsExchange: llm gateway: principal %d (%s) model %s tokens %d in %s → %d",
			p.ID, p.Name, probe.Model, usage.Usage.TotalTokens, elapsed, status)
	} else {
		log.Printf("agentsExchange: llm gateway: principal %d (%s) model %s in %s → %d",
			p.ID, p.Name, probe.Model, elapsed, status)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(resp)
}

// apiNotifications: GET /api/notifications?after_id=N — notifications with
// id > N, oldest first. For pollers; empty list means "nothing new".
func (h *Handler) apiNotifications(w http.ResponseWriter, r *http.Request) {
	p := h.apiBearer(r)
	if p == nil {
		apiError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	ctx := auth.WithPrincipal(r.Context(), p)
	after, _ := strconv.ParseInt(r.URL.Query().Get("after_id"), 10, 64)
	n, err := h.svc.NotificationsAfter(ctx, p, after, 20)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n == nil {
		n = []service.Notification{}
	}
	jsonOK(w, http.StatusOK, n)
}

// apiNotificationsRead: POST /api/notifications/read {"ids":[..]} or {"all":true}
func (h *Handler) apiNotificationsRead(w http.ResponseWriter, r *http.Request) {
	p := h.apiBearer(r)
	if p == nil {
		apiError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	ctx := auth.WithPrincipal(r.Context(), p)
	var body struct {
		IDs []int64 `json:"ids"`
		All bool    `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		apiError(w, http.StatusBadRequest, "bad json body")
		return
	}
	if body.All {
		cur, err := h.svc.ListNotifications(ctx, p, true, 100)
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, n := range cur {
			body.IDs = append(body.IDs, n.ID)
		}
	}
	count, err := h.svc.MarkNotificationsRead(ctx, p, body.IDs)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOK(w, http.StatusOK, map[string]any{"marked": count})
}
