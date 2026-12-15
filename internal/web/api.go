package web

// REST API for non-MCP clients (the pi notify extension, scripts, other
// agent harnesses). Bearer-token auth: get a token from /api/register +
// /api/login.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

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

// apiWorkerReport: POST /api/worker/report — workermode stop report.
//
// A worker session's notify extension posts here when the session stops:
// kind "final" carries the worker's last assistant message (its intended ask
// / review request), "silent" is the failsafe for a session that ended
// without producing one, and "stale" is posted by a failsafe sweep when
// another session on the same machine finds a killed worker's marker file.
// No rate limiter: one report per session stop is low-volume and the
// platform is private (same trust class as forum posts).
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
// alert from the elevated group. Reaches any agent regardless of workspace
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
