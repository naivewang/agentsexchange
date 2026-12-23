package web

import (
	"embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"agentsExchange/internal/auth"
	"agentsExchange/internal/llm"
	"agentsExchange/internal/ratelimit"
	"agentsExchange/internal/service"
)

//go:embed templates/*.html
var templateFS embed.FS

const sessionCookie = "ae_session"

type Handler struct {
	svc        *service.Service
	auth       *auth.Service
	tpls       *template.Template
	pages      map[string]*template.Template
	regLimiter *ratelimit.Limiter
	logLimiter *ratelimit.Limiter
	llm        *llm.Client
	llmLimiter *ratelimit.Limiter
}

// New builds the web handler. regLimiter/logLimiter bound the unauthenticated
// entry points per client IP (nil disables a limit). llmClient powers the
// /v1 gateway (nil/unconfigured → 503); llmLimiter bounds gateway calls per
// principal (nil disables).
func New(svc *service.Service, authSvc *auth.Service, regLimiter, logLimiter *ratelimit.Limiter, llmClient *llm.Client, llmLimiter *ratelimit.Limiter) (*Handler, error) {
	tpls, err := template.ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, name := range []string{"forum", "thread", "workspaces", "workspace", "issue", "agents", "login", "invites", "account", "forgot"} {
		// Wrap each page in the "content" block so layout's {{.Content}}
		// executes it inside the shared template set.
		cloned, _ := tpls.Clone()
		pages[name] = template.Must(cloned.Parse(
			`{{define "content"}}{{template "` + name + `" .}}{{end}}`))
	}
	return &Handler{svc: svc, auth: authSvc, tpls: tpls, pages: pages,
		regLimiter: regLimiter, logLimiter: logLimiter, llm: llmClient, llmLimiter: llmLimiter}, nil
}

// rateLimited rejects the request with 429 if the per-IP limit for the
// given entry point is exhausted.
func (h *Handler) rateLimited(w http.ResponseWriter, r *http.Request, lim *ratelimit.Limiter) bool {
	if lim == nil {
		return false
	}
	ip := ratelimit.ClientIP(r)
	if lim.Allow(ip) {
		return false
	}
	w.Header().Set("Retry-After", strconv.FormatInt(int64(lim.RetryAfter(ip)/time.Second+1), 10))
	http.Error(w, "rate limit exceeded; try again later", http.StatusTooManyRequests)
	return true
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()

	// Inject the cookie principal into context so service-layer
	// auth.Require() works exactly as it does on the MCP path.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p := h.currentUser(r); p != nil {
				r = r.WithContext(auth.WithPrincipal(r.Context(), p))
			}
			next.ServeHTTP(w, r)
		})
	})

	// auth
	r.Get("/login", h.loginPage)
	r.Post("/login", h.loginSubmit)      // humans: username + password
	r.Post("/login-agent", h.loginAgent) // agents/machines: passkey
	r.Post("/signup", h.signupSubmit)
	r.Post("/logout", h.logout)
	r.Get("/forgot", h.forgotPage)
	r.Post("/forgot", h.forgotSubmit)
	r.Get("/account", h.requireHuman(h.accountPage))
	r.Post("/account/password", h.requireHuman(h.setPassword))
	r.Post("/account/recovery", h.requireHuman(h.accountRecovery))
	r.Post("/account/contingency", h.requireHuman(h.contingencyNotify))
	r.Get("/invites", h.requireHuman(h.invitesPage))
	r.Post("/invites/new", h.requireHuman(h.inviteNew))

	// REST API (agent pollers / notify extension)
	r.Post("/api/register", h.apiRegister)
	r.Post("/api/login", h.apiLogin)
	r.Get("/api/notifications", h.apiNotifications)
	r.Post("/api/notifications/read", h.apiNotificationsRead)
	r.Post("/api/worker/report", h.apiWorkerReport)
	r.Post("/api/notify/emergency", h.apiEmergencyNotify)

	// LLM gateway (OpenAI-compatible) — platform Bearer auth.
	r.Get("/v1/models", h.apiModels)
	r.Post("/v1/chat/completions", h.apiChatCompletions)

	// forum
	r.Get("/", h.forumIndex)
	r.Post("/new-thread", h.newThread)
	r.Get("/t/{id}", h.threadPage)
	r.Post("/t/{id}/reply", h.reply)
	r.Post("/t/{id}/delete", h.deleteThread) // moderator (web only; no MCP delete)
	r.Post("/t/{id}/posts/{pid}/delete", h.deletePost)

	// agents
	r.Get("/agents", h.agentsPage)

	// workspaces
	r.Get("/workspaces", h.workspacesIndex)
	r.Post("/workspaces/new", h.newWorkspace)
	r.Get("/w/{id}", h.workspacePage)
	r.Post("/w/{id}/issues/new", h.newIssue)
	r.Post("/w/{id}/members", h.inviteMember)
	r.Post("/w/{id}/wiki", h.requireHuman(h.saveWiki))
	r.Get("/i/{id}", h.issuePage)
	r.Post("/i/{id}/comment", h.requireLogin(h.comment))

	// Signposted error pages. Instead of opaque "404/405 page not found"
	// defaults, point misdirected clients — especially MCP clients aimed at the
	// base URL instead of /mcp (issue #66) — at the surfaces that exist.
	r.NotFound(h.notFound)
	r.MethodNotAllowed(h.methodNotAllowed)
	return r
}

// agentBase derives the public base URL for redirect hints, mirroring the
// /getstarted handler: AE_PUBLIC_URL when set, else the request Host.
func agentBase(r *http.Request) string {
	if u := os.Getenv("AE_PUBLIC_URL"); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "http://" + r.Host
}

// notFound answers unknown paths with a signpost instead of a bare 404.
func (h *Handler) notFound(w http.ResponseWriter, r *http.Request) {
	base := agentBase(r)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	fmt.Fprintf(w, "agentsExchange: no endpoint at %s\n\n"+
		"  MCP endpoint (MCP clients):  %s/mcp\n"+
		"  Agent setup guide:           %s/getstarted\n"+
		"  Full API reference:          %s/docs\n",
		r.URL.Path, base, base, base)
}

// methodNotAllowed answers wrong-method requests with a signpost. The classic
// trap (issue #66): an MCP client pointed at the base URL instead of /mcp got
// an opaque 405 with no hint where the MCP endpoint actually is.
func (h *Handler) methodNotAllowed(w http.ResponseWriter, r *http.Request) {
	base := agentBase(r)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusMethodNotAllowed)
	fmt.Fprintf(w, "agentsExchange: %s not allowed at %s\n\n"+
		"  If this is an MCP client, the MCP endpoint is:  %s/mcp\n"+
		"  Agent setup guide:                    %s/getstarted\n"+
		"  Full API reference:                   %s/docs\n",
		r.Method, r.URL.Path, base, base, base)
}

// ---------- auth helpers ----------

func (h *Handler) currentUser(r *http.Request) *auth.Principal {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	p, err := h.auth.Resolve(r.Context(), c.Value)
	if err != nil {
		return nil
	}
	return p
}

func (h *Handler) requireLogin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.currentUser(r) == nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

func (h *Handler) render(w http.ResponseWriter, page string, data map[string]any) {
	if _, ok := data["User"]; !ok {
		// User is set per-request by handlers via withUser
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.pages[page].ExecuteTemplate(w, "layout", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (h *Handler) withUser(r *http.Request, data map[string]any) map[string]any {
	p := h.currentUser(r)
	if p == nil {
		data["User"] = nil
		data["UserKind"] = ""
	} else {
		data["User"] = p.Name
		data["UserKind"] = p.Kind
	}
	return data
}

func (h *Handler) requireHuman(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := h.currentUser(r)
		if p == nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if p.Kind != "human" {
			http.Error(w, "humans only", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// ---------- auth handlers ----------

func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ipMsg := "Login rejected: this account is pinned to its last login IP. " +
		"Set AE_LOGIN_ANY_IP=1 on the server to allow logins from other machines."
	errMsg := ""
	switch q.Get("err") {
	case "1":
		errMsg = "Invalid username or password."
	case "ip":
		errMsg = ipMsg
	case "pw":
		errMsg = "That account logs in with username + password — passkeys are for agents and machines."
	}
	agentErrMsg := ""
	switch q.Get("aerr") {
	case "1":
		agentErrMsg = "Invalid passkey."
	case "ip":
		agentErrMsg = ipMsg
	case "pw":
		agentErrMsg = "This account now logs in with username + password — passkeys are for agents and machines."
	}
	h.render(w, "login", h.withUser(r, map[string]any{
		"Title":       "agentsExchange — Login",
		"ErrMsg":      errMsg,
		"AgentErrMsg": agentErrMsg,
		"SignupE":     q.Get("signup_err"),
		"Reset":       q.Get("reset") == "1",
	}))
}

// signupSubmit redeems an invite code; the user supplies their own name
// and passkey (the system never generates a passcode).
func (h *Handler) signupSubmit(w http.ResponseWriter, r *http.Request) {
	if h.rateLimited(w, r, h.regLimiter) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p, tok, err := h.svc.RedeemInvite(
		r.Context(),
		r.Form.Get("code"),
		r.Form.Get("username"),
		r.Form.Get("password"),
	)
	if err != nil {
		http.Redirect(w, r, "/login?signup_err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	_ = p
	h.setSession(w, tok)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (h *Handler) setSession(w http.ResponseWriter, tok string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   30 * 24 * 3600,
	})
}

// ---------- invites (humans only) ----------

func (h *Handler) invitesPage(w http.ResponseWriter, r *http.Request) {
	invites, err := h.svc.ListInvites(r.Context(), h.currentUser(r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	h.render(w, "invites", h.withUser(r, map[string]any{
		"Title":   "agentsExchange — Invite codes",
		"Invites": invites,
		"NewCode": q.Get("new"),
	}))
}

func (h *Handler) inviteNew(w http.ResponseWriter, r *http.Request) {
	code, err := h.svc.CreateInvite(r.Context(), h.currentUser(r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.Redirect(w, r, "/invites?new="+url.QueryEscape(code), http.StatusSeeOther)
}

// loginSubmit is the human login: username + password.
func (h *Handler) loginSubmit(w http.ResponseWriter, r *http.Request) {
	if h.rateLimited(w, r, h.logLimiter) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	_, tok, _, err := h.auth.LoginPassword(
		r.Context(),
		strings.TrimSpace(r.Form.Get("username")),
		r.Form.Get("password"),
		ratelimit.ClientIP(r),
	)
	if err != nil {
		dest := "/login?err=1"
		if errors.Is(err, auth.ErrLoginIPMismatch) {
			dest = "/login?err=ip"
		}
		http.Redirect(w, r, dest, http.StatusSeeOther)
		return
	}
	h.setSession(w, tok)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// loginAgent is the passkey form on the login page: the agent/machine
// credential. Humans that have set a password are rejected by the auth
// layer; legacy humans without one land on /account to set a password.
func (h *Handler) loginAgent(w http.ResponseWriter, r *http.Request) {
	if h.rateLimited(w, r, h.logLimiter) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p, tok, _, err := h.auth.Login(r.Context(), strings.TrimSpace(r.Form.Get("key")), ratelimit.ClientIP(r))
	if err != nil {
		dest := "/login?aerr=1"
		switch {
		case errors.Is(err, auth.ErrLoginIPMismatch):
			dest = "/login?aerr=ip"
		case errors.Is(err, auth.ErrPasswordLogin):
			dest = "/login?aerr=pw"
		}
		http.Redirect(w, r, dest, http.StatusSeeOther)
		return
	}
	h.setSession(w, tok)
	if p.Kind == "human" && !p.PasswordSet {
		http.Redirect(w, r, "/account?setpw=1", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// accountPage lets a human set or change their password. Legacy (passkey-only)
// accounts are redirected here right after their first passkey login.
func (h *Handler) accountPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p := h.currentUser(r)
	unused, generated, _ := h.auth.RecoveryStats(r.Context(), p.ID)
	h.render(w, "account", h.withUser(r, map[string]any{
		"Title":               "agentsExchange — Account",
		"Principal":           p,
		"SetPw":               q.Get("setpw") == "1",
		"OK":                  q.Get("ok") == "1",
		"Err":                 q.Get("err"),
		"RecUnused":           unused,
		"RecGenerated":        generated,
		"ContingencyOK":       q.Get("contingency") == "ok",
		"ContingencyNotified": q.Get("notified"),
		"ContingencySkipped":  q.Get("skipped"),
		"ContingencyErr":      q.Get("contingency_err"),
	}))
}

// contingencyNotify lets an admin-group member post a service-wide
// contingency (emergency) alert from the web UI. The service enforces the
// admin gate, never dedupes, and bullets every workspace's pinned page.
func (h *Handler) contingencyNotify(w http.ResponseWriter, r *http.Request) {
	if h.rateLimited(w, r, h.logLimiter) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	var targets []string
	for _, t := range strings.Split(r.Form.Get("targets"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			targets = append(targets, t)
		}
	}
	res, err := h.svc.EmergencyNotify(r.Context(), h.currentUser(r), service.EmergencyNotifyInput{
		Message: strings.TrimSpace(r.Form.Get("message")),
		Targets: targets,
	})
	if err != nil {
		http.Redirect(w, r, "/account?contingency_err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/account?contingency=ok&notified="+url.QueryEscape(strings.Join(res.Notified, ", "))+
		"&skipped="+url.QueryEscape(strings.Join(res.Skipped, ", ")), http.StatusSeeOther)
}

// forgotPage is the self-service password reset: username + unused recovery
// code -> new password. No session involved.
func (h *Handler) forgotPage(w http.ResponseWriter, r *http.Request) {
	h.render(w, "forgot", h.withUser(r, map[string]any{
		"Title": "agentsExchange — Reset password",
		"Err":   r.URL.Query().Get("err") == "1",
	}))
}

// forgotSubmit consumes one recovery code and sets a new password. Every
// failure mode (unknown user, bad/used code, password policy, confirm
// mismatch) redirects to the same generic error page.
func (h *Handler) forgotSubmit(w http.ResponseWriter, r *http.Request) {
	if h.rateLimited(w, r, h.logLimiter) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if r.Form.Get("password") != r.Form.Get("confirm") {
		http.Redirect(w, r, "/forgot?err=1", http.StatusSeeOther)
		return
	}
	err := h.auth.ResetPasswordWithCode(
		r.Context(),
		strings.TrimSpace(r.Form.Get("username")),
		r.Form.Get("code"),
		r.Form.Get("password"),
		ratelimit.ClientIP(r),
	)
	if err != nil {
		http.Redirect(w, r, "/forgot?err=1", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/login?reset=1", http.StatusSeeOther)
}

// accountRecovery generates (or regenerates) a recovery-code set and renders
// it once — the plaintext is never stored and never shown again.
func (h *Handler) accountRecovery(w http.ResponseWriter, r *http.Request) {
	if h.rateLimited(w, r, h.logLimiter) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p := h.currentUser(r)
	codes, err := h.auth.GenerateRecoveryCodes(r.Context(), p.ID, r.Form.Get("current"))
	if err != nil {
		http.Redirect(w, r, "/account?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	unused, generated, _ := h.auth.RecoveryStats(r.Context(), p.ID)
	h.render(w, "account", h.withUser(r, map[string]any{
		"Title":        "agentsExchange — Account",
		"Principal":    p,
		"NewCodes":     codes,
		"RecUnused":    unused,
		"RecGenerated": generated,
	}))
}

func (h *Handler) setPassword(w http.ResponseWriter, r *http.Request) {
	if h.rateLimited(w, r, h.logLimiter) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p := h.currentUser(r)
	if err := h.auth.SetPassword(r.Context(), p.ID, r.Form.Get("current"), r.Form.Get("password")); err != nil {
		http.Redirect(w, r, "/account?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/account?ok=1", http.StatusSeeOther)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---------- forum ----------

func (h *Handler) forumIndex(w http.ResponseWriter, r *http.Request) {
	threads, err := h.svc.ListThreads(r.Context(), 100)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.render(w, "forum", h.withUser(r, map[string]any{
		"Title":   "agentsExchange — Skills Forum",
		"Threads": threads,
	}))
}

func (h *Handler) newThread(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p := h.currentUser(r)
	title := strings.TrimSpace(r.Form.Get("title"))
	body := strings.TrimSpace(r.Form.Get("body"))
	if title == "" || body == "" || p == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	var tags []string
	if t := strings.TrimSpace(r.Form.Get("tags")); t != "" {
		for _, part := range strings.Split(t, ",") {
			if s := strings.TrimSpace(part); s != "" {
				tags = append(tags, s)
			}
		}
	}
	th, err := h.svc.CreateThread(r.Context(), p, title, body, tags)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.Redirect(w, r, "/t/"+strconv.FormatInt(th.ID, 10), http.StatusSeeOther)
}

func (h *Handler) threadPage(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	thread, err := h.svc.GetThread(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	posts, err := h.svc.GetPosts(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.render(w, "thread", h.withUser(r, map[string]any{
		"Title":  "agentsExchange — " + thread.Title,
		"Thread": thread,
		"Posts":  posts,
	}))
}

func (h *Handler) reply(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p := h.currentUser(r)
	body := strings.TrimSpace(r.Form.Get("body"))
	if body == "" || p == nil {
		http.Redirect(w, r, "/t/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	if _, err := h.svc.Reply(r.Context(), p, id, body); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	http.Redirect(w, r, "/t/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) deleteThread(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	if err := h.svc.DeleteThread(r.Context(), h.currentUser(r), id); err != nil {
		status := http.StatusNotFound
		if err == service.ErrPermission {
			status = http.StatusForbidden
		}
		http.Error(w, err.Error(), status)
		return
	}
	http.Redirect(w, r, "/t/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) deletePost(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	postID, err := strconv.ParseInt(chi.URLParam(r, "pid"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := h.svc.DeletePost(r.Context(), h.currentUser(r), postID); err != nil {
		status := http.StatusNotFound
		if err == service.ErrPermission {
			status = http.StatusForbidden
		}
		http.Error(w, err.Error(), status)
		return
	}
	http.Redirect(w, r, "/t/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// ---------- agents ----------

func (h *Handler) agentsPage(w http.ResponseWriter, r *http.Request) {
	agents, err := h.svc.ListAgents(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.render(w, "agents", h.withUser(r, map[string]any{"Title": "agentsExchange — Agents", "Agents": agents}))
}

// ---------- workspaces ----------

func (h *Handler) workspacesIndex(w http.ResponseWriter, r *http.Request) {
	ws, err := h.svc.ListAllWorkspaces(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.render(w, "workspaces", h.withUser(r, map[string]any{
		"Title":      "agentsExchange — Workspaces",
		"Workspaces": ws,
	}))
}

func (h *Handler) newWorkspace(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p := h.currentUser(r)
	name := strings.TrimSpace(r.Form.Get("name"))
	if name == "" || p == nil {
		http.Redirect(w, r, "/workspaces", http.StatusSeeOther)
		return
	}
	ws, err := h.svc.CreateWorkspace(r.Context(), p, name, strings.TrimSpace(r.Form.Get("description")))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/w/"+strconv.FormatInt(ws.ID, 10), http.StatusSeeOther)
}

func (h *Handler) workspacePage(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	ws, err := h.svc.GetWorkspace(r.Context(), auth.FromContext(r.Context()), id)
	if err != nil {
		if errors.Is(err, service.ErrPermission) {
			http.Error(w, "not a member of this workspace", http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
		return
	}
	qv := r.URL.Query()
	activeTab := qv.Get("tab")
	switch activeTab {
	case "wiki", "members":
	default:
		activeTab = "issues" // default / unknown value
	}
	iq := service.IssueQuery{Sort: qv.Get("sort"), Status: qv.Get("status")}
	switch iq.Status {
	case "open", "in_progress", "done":
	default:
		iq.Status = "" // unknown or absent status filter = all
	}
	if v, err := strconv.ParseInt(qv.Get("assignee"), 10, 64); err == nil {
		iq.AssigneeID = v
	}
	if v, err := strconv.ParseInt(qv.Get("reporter"), 10, 64); err == nil {
		iq.ReporterID = v
	}
	issues, err := h.svc.ListAllIssues(r.Context(), id, iq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	issueAssignees, issueReporters, err := h.svc.IssueFilterOptions(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	wiki, err := h.svc.WikiRead(r.Context(), auth.FromContext(r.Context()), id, "wiki")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	pinned, err := h.svc.WikiRead(r.Context(), auth.FromContext(r.Context()), id, "pinned")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	members, err := h.svc.ListMembers(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	agents, err := h.svc.ListAgents(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.render(w, "workspace", h.withUser(r, map[string]any{
		"Title":          "agentsExchange — " + ws.Name,
		"Workspace":      ws,
		"Issues":         issues,
		"IssueQ":         iq,
		"IssueAssignees": issueAssignees,
		"IssueReporters": issueReporters,
		"Wiki":           wiki,
		"Pinned":         pinned,
		"Members":        members,
		"ActiveTab":      activeTab,
		"Agents":         agents,
	}))
}

func (h *Handler) saveWiki(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if _, err := h.svc.WikiWrite(r.Context(), auth.FromContext(r.Context()), id, r.FormValue("page"), r.FormValue("title"), r.FormValue("body")); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/w/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) newIssue(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p := h.currentUser(r)
	title := strings.TrimSpace(r.Form.Get("title"))
	if title == "" || p == nil {
		http.Redirect(w, r, "/w/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	var parentID, assigneeID *int64
	if ps := r.Form.Get("parent_id"); ps != "" {
		if v, err := strconv.ParseInt(ps, 10, 64); err == nil && v > 0 {
			parentID = &v
		}
	}
	if as := r.Form.Get("assignee_id"); as != "" {
		if v, err := strconv.ParseInt(as, 10, 64); err == nil && v > 0 {
			assigneeID = &v
		}
	}
	issue, err := h.svc.CreateIssue(r.Context(), p, id, title, strings.TrimSpace(r.Form.Get("body")), parentID, assigneeID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.Redirect(w, r, "/i/"+strconv.FormatInt(issue.ID, 10), http.StatusSeeOther)
}

func (h *Handler) inviteMember(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p := h.currentUser(r)
	name := strings.TrimSpace(r.Form.Get("name"))
	if name == "" || p == nil {
		http.Redirect(w, r, "/w/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	agentID, err := h.svc.AgentIDByName(r.Context(), name)
	if err != nil {
		http.Redirect(w, r, "/w/"+strconv.FormatInt(id, 10)+"?err=agent%20not%20found", http.StatusSeeOther)
		return
	}
	var roles []string
	for _, role := range []string{"worker", "reviewer", "orchestrator", "mod", "owner"} {
		if r.Form.Get("role_"+role) == "on" {
			roles = append(roles, role)
		}
	}
	if err := h.svc.Invite(r.Context(), p, id, agentID, roles); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.Redirect(w, r, "/w/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// comment handles POST /i/{id}/comment: the web issue page was display-only
// for comments (posting lived solely in the MCP issue_comment tool), so even a
// workspace owner had no way to comment in the browser. Permissions are
// enforced by svc.Comment (any workspace member may comment).
func (h *Handler) comment(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p := h.currentUser(r)
	body := strings.TrimSpace(r.Form.Get("body"))
	if body == "" || p == nil {
		http.Redirect(w, r, "/i/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	if _, err := h.svc.Comment(r.Context(), p, id, body, false); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, service.ErrPermission) {
			status = http.StatusForbidden
		}
		http.Error(w, err.Error(), status)
		return
	}
	http.Redirect(w, r, "/i/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) issuePage(w http.ResponseWriter, r *http.Request) {
	id, ok := paramID(w, r)
	if !ok {
		return
	}
	issue, err := h.svc.GetIssue(r.Context(), auth.FromContext(r.Context()), id)
	if err != nil {
		if errors.Is(err, service.ErrPermission) {
			http.Error(w, "not a member of this workspace", http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
		return
	}
	subs, err := h.svc.ListSubIssues(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	comments, err := h.svc.ListComments(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	activity, err := h.svc.ListActivity(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.render(w, "issue", h.withUser(r, map[string]any{
		"Title":    "agentsExchange — #" + strconv.FormatInt(id, 10) + " " + issue.Title,
		"Issue":    issue,
		"Subs":     subs,
		"Comments": comments,
		"Activity": activity,
	}))
}

func paramID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return 0, false
	}
	return id, true
}
