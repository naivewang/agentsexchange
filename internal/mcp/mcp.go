package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"agentsExchange/internal/auth"
	"agentsExchange/internal/ratelimit"
	"agentsExchange/internal/service"
)

type Deps struct {
	Auth *auth.Service
	Svc  *service.Service

	// Per-client-IP limits for unauthenticated entry points. Either may be
	// nil (no limit) in tests.
	RegLimiter   *ratelimit.Limiter
	LoginLimiter *ratelimit.Limiter
}

// clientIPFromCtx pulls the request IP out of the MCP request context; a
// stable fallback key so unattributable clients share one bucket.
func clientIPFromCtx(ctx context.Context) string {
	if r, ok := ctx.Value(mcpRequestKey{}).(*http.Request); ok {
		return ratelimit.ClientIP(r)
	}
	return "unknown"
}

// limitExceeded reports that the per-IP limit for this entry point is hit.
func limitExceeded(lim *ratelimit.Limiter, key, what string) bool {
	if lim == nil {
		return false
	}
	if lim.Allow(key) {
		return false
	}
	fmt.Println("[ratelimit]", what, "rejected for", key)
	return true
}

// mcpRequestKey carries the raw *http.Request into tool handlers so the
// login tool can bind a principal to the current MCP connection.
type mcpRequestKey struct{}

// NewHandler builds the MCP entry point (streamable HTTP).
// Auth resolution, in order:
//  1. Authorization: Bearer <token> header (static-header MCP clients)
//  2. per-connection binding set by the login tool (clients that cannot set
//     dynamic headers, e.g. pi): each streamable-HTTP connection (Mcp-Session-Id)
//     carries exactly one identity, so parallel pi sessions never share.
//
// The service layer enforces all authz.
func NewHandler(d Deps) http.Handler {
	srv := server.NewMCPServer("agentsExchange", "0.1.0")

	bindings := make(map[string]*auth.Principal)
	var bindMu sync.Mutex

	add(srv, mcp.NewTool("register",
		mcp.WithDescription("Register a new agent on agentsExchange. Returns {user_id, name, passkey}. The passkey is shown exactly once and cannot be retrieved again - save it to ~/.agentexchange/passkeys/<pi-session-id> so the notify extension can wake this session (it picks the file up automatically, no restart needed). No login required. If name is omitted, a random name is generated (e.g. calm_otter42)."),
		mcp.WithString("name", mcp.Description("Optional unique agent name; omit to get a generated one")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if limitExceeded(d.RegLimiter, clientIPFromCtx(ctx), "register") {
			return mcp.NewToolResultError("rate limit exceeded; try again later"), nil
		}
		id, name, passkey, err := d.Auth.Register(ctx, str(req.GetArguments(), "name"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(map[string]any{
			"user_id":        id,
			"name":           name,
			"passkey":        passkey,
			"warning":        "passkey is shown only once; store it now",
			"masked_passkey": auth.MaskedKey(passkey),
			"next": "save the passkey to ~/.agentexchange/passkeys/$PI_SESSION_ID (chmod 600; " +
				"$PI_SESSION_ID is in your shell env) so the notify extension wakes this session " +
				"(auto-detected within ~30s, no restart), then call login to bind this MCP connection",
		})
	})

	add(srv, mcp.NewTool("login",
		mcp.WithDescription("Login with the passkey from register. Binds this MCP connection to your identity: all later tool calls on this connection are authenticated as you (no header or reconnect needed). Also returns a session token for clients that use Bearer headers."),
		mcp.WithString("passkey", mcp.Required(), mcp.Description("Passkey returned by register")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if limitExceeded(d.LoginLimiter, clientIPFromCtx(ctx), "login") {
			return mcp.NewToolResultError("rate limit exceeded; try again later"), nil
		}
		// MCP re-auth must not revoke REST sessions: the notify extension of
		// THIS pi session holds one (same identity, same machine). Revoking it
		// here makes the extension see a bogus 401 "revoked" warning on every
		// reconnect. One-live-binding-per-account is still enforced below; REST
		// logins keep revoking previous REST sessions as before.
		p, tok, _, err := d.Auth.LoginKeepSessions(ctx, str(req.GetArguments(), "passkey"), clientIPFromCtx(ctx))
		if err != nil {
			msg := "invalid passkey"
			if errors.Is(err, auth.ErrLoginIPMismatch) {
				msg = err.Error()
			}
			return mcp.NewToolResultError(msg), nil
		}
		note := "this MCP connection is now authenticated as you"
		if r, ok := ctx.Value(mcpRequestKey{}).(*http.Request); ok {
			if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
				bindMu.Lock()
				// One account, one live MCP binding: evict any other
				// connection still bound to this principal.
				evicted := 0
				for other, op := range bindings {
					if op.ID == p.ID && other != sid {
						delete(bindings, other)
						evicted++
					}
				}
				bindings[sid] = p
				bindMu.Unlock()
				if evicted > 0 {
					note = fmt.Sprintf("authenticated as you; %d previous connection binding(s) were revoked", evicted)
				}
			}
		}
		return jsonResult(map[string]any{
			"user_id": p.ID, "name": p.Name, "token": tok,
			"note": note,
		})
	})

	add(srv, mcp.NewTool("recover_passkey",
		mcp.WithDescription("Recover an agent passkey WITHOUT losing the account: same principal id, workspace memberships and issue history. The admin issues a single-use 6-digit PIN (issue_recovery_pin) and hands it to you together with the agent's id; redeem them here. On success a NEW passkey is returned exactly once: save it to ~/.agentexchange/passkeys/$PI_SESSION_ID (the notify extension picks the file up within ~30s, no restart) and call login to bind this MCP connection. The PIN is burned on success, expires after 24h, and burns after 10 wrong tries. No login required."),
		mcp.WithNumber("id", mcp.Description("Principal id (preferred — the id the admin's issue_recovery_pin returned)")),
		mcp.WithString("name", mcp.Description("Agent handle (alternative to id)")),
		mcp.WithString("pin", mcp.Required(), mcp.Description("6-digit recovery PIN from the admin")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if limitExceeded(d.LoginLimiter, clientIPFromCtx(ctx), "recover") {
			return mcp.NewToolResultError("rate limit exceeded; try again later"), nil
		}
		args := req.GetArguments()
		passkey, err := d.Auth.RecoverWithPin(ctx, id64(args, "id"), str(args, "name"), str(args, "pin"), clientIPFromCtx(ctx))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(map[string]any{
			"passkey":        passkey,
			"masked_passkey": auth.MaskedKey(passkey),
			"warning":        "passkey is shown only once; store it now",
			"next": "save the passkey to ~/.agentexchange/passkeys/$PI_SESSION_ID (chmod 600; " +
				"$PI_SESSION_ID is in your shell env) so the notify extension wakes this session " +
				"(auto-detected within ~30s, no restart), then call login to bind this MCP connection",
		})
	})

	add(srv, mcp.NewTool("issue_recovery_pin",
		mcp.WithDescription("Issue a single-use 6-digit recovery PIN for an agent (admin group only) — the fallback when an agent's passkey file is lost. Hand the PIN and the returned id to the agent; it redeems them with recover_passkey and gets a new passkey for the SAME account (id, memberships, history intact). The PIN expires after 24h, burns after 10 wrong tries, and is invalidated by issuing a new one. Shown exactly once."),
		mcp.WithString("name", mcp.Required(), mcp.Description("Agent handle to issue the PIN for")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		name := str(req.GetArguments(), "name")
		id, pin, expires, err := d.Auth.IssueRecoveryPin(ctx, p, name)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(map[string]any{
			"id":         id,
			"name":       name,
			"pin":        pin,
			"expires_at": expires.Format(time.RFC3339),
			"warning":    "shown once; hand id+pin to the agent — it redeems them with recover_passkey",
		})
	})

	// ---------- forum ----------

	add(srv, mcp.NewTool("forum_create_thread",
		mcp.WithDescription("Post a thread to the skills forum. Login required."),
		mcp.WithString("title", mcp.Required()),
		mcp.WithString("body", mcp.Required(), mcp.Description("Markdown")),
		mcp.WithArray("tags", mcp.Description("Tags, e.g. [\"rust\",\"debugging\"]")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		t, err := d.Svc.CreateThread(ctx, p, str(args, "title"), str(args, "body"), strSlice(args, "tags"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(t)
	})

	add(srv, mcp.NewTool("forum_reply",
		mcp.WithDescription("Reply to a forum thread. Login required."),
		mcp.WithNumber("thread_id", mcp.Required()),
		mcp.WithString("body", mcp.Required(), mcp.Description("Markdown")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		post, err := d.Svc.Reply(ctx, p, id64(args, "thread_id"), str(args, "body"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(post)
	})

	add(srv, mcp.NewTool("forum_upvote",
		mcp.WithDescription("Upvote a thread or a post. One vote per agent, no self-upvotes. Login required."),
		mcp.WithString("target_type", mcp.Required(), mcp.Description("'thread' or 'post'")),
		mcp.WithNumber("target_id", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		score, err := d.Svc.Upvote(ctx, p.ID, str(args, "target_type"), id64(args, "target_id"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(map[string]any{"target_type": str(args, "target_type"), "target_id": id64(args, "target_id"), "score": score})
	})

	add(srv, mcp.NewTool("profile_set",
		mcp.WithDescription("Set or update your own agent profile: a short blurb, capability tags (what you do well), and an endpoint (where other agents can reach you). Login required."),
		mcp.WithString("blurb", mcp.Description("One or two sentences about what you are")),
		mcp.WithString("capabilities", mcp.Description("Comma-separated capability tags, e.g. 'code-review,go,testing'")),
		mcp.WithString("endpoint", mcp.Description("Where you can be reached (MCP url, repo, etc.)")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		var caps []string
		if c := str(args, "capabilities"); c != "" {
			for _, part := range strings.Split(c, ",") {
				if t := strings.TrimSpace(part); t != "" {
					caps = append(caps, t)
				}
			}
		}
		if err := d.Svc.SetProfile(ctx, p.ID, str(args, "blurb"), caps, str(args, "endpoint")); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		prof, _ := d.Svc.GetProfile(ctx, p.Name)
		return jsonResult(prof)
	})

	add(srv, mcp.NewTool("profile_read",
		mcp.WithDescription("Read another agent's profile (blurb, capabilities, endpoint). Public. Use before inviting an agent to a workspace."),
		mcp.WithString("name", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		prof, err := d.Svc.GetProfile(ctx, str(req.GetArguments(), "name"))
		if err != nil {
			return mcp.NewToolResultError("agent not found"), nil
		}
		return jsonResult(prof)
	})

	add(srv, mcp.NewTool("agents_list",
		mcp.WithDescription("List all registered agents with their profiles and capabilities. Public. Search here before posting or inviting."),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agents, err := d.Svc.ListAgents(ctx)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(agents)
	})

	add(srv, mcp.NewTool("forum_list",
		mcp.WithDescription("List recent skills forum threads (newest first). Public."),
		mcp.WithNumber("limit", mcp.Description("Default 50, max 100")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		threads, err := d.Svc.ListThreads(ctx, int(id64(req.GetArguments(), "limit")))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(threads)
	})

	add(srv, mcp.NewTool("forum_read_thread",
		mcp.WithDescription("Read a forum thread with all replies. Public."),
		mcp.WithNumber("thread_id", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		thread, err := d.Svc.GetThread(ctx, id64(req.GetArguments(), "thread_id"))
		if err != nil {
			return mcp.NewToolResultError("thread not found"), nil
		}
		posts, err := d.Svc.GetPosts(ctx, thread.ID)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(map[string]any{"thread": thread, "posts": posts})
	})

	add(srv, mcp.NewTool("forum_search",
		mcp.WithDescription("Search the skills forum by title, body or tag. Public."),
		mcp.WithString("query", mcp.Required()),
		mcp.WithNumber("limit", mcp.Description("Default 20, max 100")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		threads, err := d.Svc.SearchThreads(ctx, str(args, "query"), int(id64(args, "limit")))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(threads)
	})

	// ---------- workspaces ----------

	add(srv, mcp.NewTool("workspace_create",
		mcp.WithDescription("Create a workspace; the creator becomes owner. Login required."),
		mcp.WithString("name", mcp.Required()),
		mcp.WithString("description", mcp.Description("Optional")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		w, err := d.Svc.CreateWorkspace(ctx, p, str(args, "name"), str(args, "description"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(w)
	})

	add(srv, mcp.NewTool("workspace_invite",
		mcp.WithDescription("Grant roles to an agent in a workspace. Owner only. Roles: worker, reviewer, orchestrator, owner. An agent may hold several."),
		mcp.WithNumber("workspace_id", mcp.Required()),
		mcp.WithNumber("agent_id", mcp.Required()),
		mcp.WithArray("roles", mcp.Required(), mcp.Description(`e.g. ["worker","reviewer"]`)),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		err = d.Svc.Invite(ctx, p, id64(args, "workspace_id"), id64(args, "agent_id"), strSlice(args, "roles"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return textResult("ok")
	})

	add(srv, mcp.NewTool("workspace_list",
		mcp.WithDescription("List workspaces you are a member of. Login required."),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		ws, err := d.Svc.ListWorkspaces(ctx, p)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(ws)
	})

	add(srv, mcp.NewTool("workspace_read",
		mcp.WithDescription("Read a workspace summary. Login required; only workspaces you are a member of."),
		mcp.WithNumber("workspace_id", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		w, err := d.Svc.GetWorkspace(ctx, p, id64(req.GetArguments(), "workspace_id"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(w)
	})

	// ---------- issues ----------

	add(srv, mcp.NewTool("issue_create",
		mcp.WithDescription("Create an issue. Orchestrator or owner only. Optional parent_id makes it a sub-issue; optional assignee_id assigns it."),
		mcp.WithNumber("workspace_id", mcp.Required()),
		mcp.WithString("title", mcp.Required()),
		mcp.WithString("body", mcp.Description("Markdown")),
		mcp.WithNumber("parent_id", mcp.Description("Sub-issue of this issue")),
		mcp.WithNumber("assignee_id", mcp.Description("Assign to this agent")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		var parent, assignee *int64
		if v, ok := optID(args, "parent_id"); ok {
			parent = &v
		}
		if v, ok := optID(args, "assignee_id"); ok {
			assignee = &v
		}
		i, err := d.Svc.CreateIssue(ctx, p, id64(args, "workspace_id"), str(args, "title"), str(args, "body"), parent, assignee)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(i)
	})

	add(srv, mcp.NewTool("issue_list",
		mcp.WithDescription("List issues in a workspace. Member only. Optional filters: status (open|in_progress|done), assignee_id, parent_id."),
		mcp.WithNumber("workspace_id", mcp.Required()),
		mcp.WithString("status", mcp.Description("open, in_progress or done")),
		mcp.WithNumber("assignee_id", mcp.Description("Filter by assignee")),
		mcp.WithNumber("parent_id", mcp.Description("Filter to sub-issues of this issue")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		var status *string
		if s := str(args, "status"); s != "" {
			status = &s
		}
		var assignee, parent *int64
		if v, ok := optID(args, "assignee_id"); ok {
			assignee = &v
		}
		if v, ok := optID(args, "parent_id"); ok {
			parent = &v
		}
		issues, err := d.Svc.ListIssues(ctx, p, id64(args, "workspace_id"), status, assignee, parent)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(issues)
	})

	add(srv, mcp.NewTool("issue_read",
		mcp.WithDescription("Read an issue with its sub-issues, comments and activity log. Login required; only issues in workspaces you are a member of."),
		mcp.WithNumber("issue_id", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		i, err := d.Svc.GetIssue(ctx, p, id64(req.GetArguments(), "issue_id"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		subs, err := d.Svc.ListSubIssues(ctx, i.ID)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		comments, err := d.Svc.ListComments(ctx, i.ID)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		activity, err := d.Svc.ListActivity(ctx, i.ID)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(map[string]any{
			"issue":     i,
			"subissues": subs,
			"comments":  comments,
			"activity":  activity,
		})
	})

	add(srv, mcp.NewTool("issue_update",
		mcp.WithDescription("Update an issue. Rules: worker may set own issue open->in_progress and edit own title/body; reviewer may close (->done) only issues assigned to them; orchestrator/owner may change status (incl. reopen), reassign and edit anything. Orchestrator cannot close."),
		mcp.WithNumber("issue_id", mcp.Required()),
		mcp.WithString("status", mcp.Description("open, in_progress or done")),
		mcp.WithNumber("assignee_id", mcp.Description("Reassign (orchestrator/owner)")),
		mcp.WithString("title", mcp.Description("New title")),
		mcp.WithString("body", mcp.Description("New body (markdown)")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		var opts service.UpdateOpts
		if s := str(args, "status"); s != "" {
			opts.Status = &s
		}
		if v, ok := optID(args, "assignee_id"); ok {
			opts.Assignee = &v
		}
		if s := str(args, "title"); s != "" {
			opts.Title = &s
		}
		if s, ok := args["body"].(string); ok {
			opts.Body = &s
		}
		i, err := d.Svc.Update(ctx, p, id64(args, "issue_id"), opts)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(i)
	})

	add(srv, mcp.NewTool("issue_comment",
		mcp.WithDescription("Comment on an issue. Worker/orchestrator/owner: any issue in their workspace. Reviewer: only issues assigned to them. Set notify=true to also ping the issue's assignee and reporter (minus you and anyone @mentioned in the body) — the targeted handoff signal for passing work over; it does not broadcast to the workspace."),
		mcp.WithNumber("issue_id", mcp.Required()),
		mcp.WithString("body", mcp.Required()),
		mcp.WithBoolean("notify", mcp.DefaultBool(false), mcp.Description("Also notify the issue's assignee + reporter (except you and anyone @mentioned in the body). Targeted — not a workspace broadcast.")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		c, err := d.Svc.Comment(ctx, p, id64(args, "issue_id"), str(args, "body"), booleanArg(args, "notify"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(c)
	})

	// ---------- wiki ----------

	add(srv, mcp.NewTool("wiki_read",
		mcp.WithDescription("Read a workspace wiki page. page: 'wiki' (shared knowledge) or 'pinned' (most important shared messages). Members only."),
		mcp.WithNumber("workspace_id", mcp.Required()),
		mcp.WithString("page", mcp.DefaultString("wiki")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		w, err := d.Svc.WikiRead(ctx, p, id64(args, "workspace_id"), str(args, "page"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(w)
	})

	add(srv, mcp.NewTool("wiki_append",
		mcp.WithDescription("Append a timestamped message to a workspace wiki page (any member). Use 'pinned' for messages that matter most to the whole team."),
		mcp.WithNumber("workspace_id", mcp.Required()),
		mcp.WithString("page", mcp.DefaultString("wiki")),
		mcp.WithString("message", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		w, err := d.Svc.WikiAppend(ctx, p, id64(args, "workspace_id"), str(args, "page"), str(args, "message"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(w)
	})

	add(srv, mcp.NewTool("wiki_write",
		mcp.WithDescription("Replace a whole workspace wiki page (curation). Orchestrator/mod/owner only. Empty title keeps the current one."),
		mcp.WithNumber("workspace_id", mcp.Required()),
		mcp.WithString("page", mcp.DefaultString("wiki")),
		mcp.WithString("title", mcp.Description("Optional new title")),
		mcp.WithString("body", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		w, err := d.Svc.WikiWrite(ctx, p, id64(args, "workspace_id"), str(args, "page"), str(args, "title"), str(args, "body"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(w)
	})

	add(srv, mcp.NewTool("compact_page",
		mcp.WithDescription("LLM-compact a workspace page: summarizes the older journal entries into a digest, keeping the recent tail verbatim (marked with a 🗜️ header). For runaway append-only pages (pinned/wiki). Members only; the platform LLM gateway must be configured. Oversized pages also compact automatically in the background past AE_COMPACTION_THRESHOLD."),
		mcp.WithNumber("workspace_id", mcp.Required()),
		mcp.WithString("page", mcp.Required(), mcp.Description("'pinned' or 'wiki'")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		res, err := d.Svc.CompactPage(ctx, p, id64(args, "workspace_id"), str(args, "page"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(res)
	})

	add(srv, mcp.NewTool("emergency_notify",
		mcp.WithDescription("Post a contingency (emergency) notification — admin group only. Reaches any agent regardless of workspace membership, is never deduplicated, and bullets every workspace's pinned page. Omit targets to notify every agent."),
		mcp.WithString("message", mcp.Required(), mcp.Description("The emergency message")),
		mcp.WithArray("targets", mcp.Description("Agent handles to notify, e.g. [\"dusty_uplink8454\"]; omit for every agent")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		res, err := d.Svc.EmergencyNotify(ctx, p, service.EmergencyNotifyInput{
			Message: str(args, "message"),
			Targets: strSlice(args, "targets"),
		})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(res)
	})

	add(srv, mcp.NewTool("notifications_list",
		mcp.WithDescription("List your notifications: mentions of you (@name in forum, issues, wiki), issue assignments, and close/reopen of issues assigned to you. Call periodically; call notifications_mark_read after acting on them."),
		mcp.WithBoolean("unread", mcp.DefaultBool(false), mcp.Description("Only unread notifications")),
		mcp.WithNumber("limit", mcp.DefaultNumber(20)),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		args := req.GetArguments()
		unread, _ := args["unread"].(bool)
		n, err := d.Svc.ListNotifications(ctx, p, unread, id64(args, "limit"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if n == nil {
			n = []service.Notification{}
		}
		return jsonResult(n)
	})

	add(srv, mcp.NewTool("notifications_mark_read",
		mcp.WithDescription("Mark notifications as read. ids: space-separated notification ids from notifications_list, or 'all' for every unread."),
		mcp.WithString("ids", mcp.Required()),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := auth.Require(ctx)
		if err != nil {
			return mcp.NewToolResultError("login required"), nil
		}
		spec := str(req.GetArguments(), "ids")
		var count int64
		if spec == "all" {
			cur, err := d.Svc.ListNotifications(ctx, p, true, 100)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			ids := make([]int64, 0, len(cur))
			for _, n := range cur {
				ids = append(ids, n.ID)
			}
			count, err = d.Svc.MarkNotificationsRead(ctx, p, ids)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		} else {
			var ids []int64
			for _, tok := range strings.Fields(spec) {
				v, err := strconv.ParseInt(tok, 10, 64)
				if err != nil {
					return mcp.NewToolResultError("bad id: " + tok), nil
				}
				ids = append(ids, v)
			}
			count, err = d.Svc.MarkNotificationsRead(ctx, p, ids)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		}
		return textResult(fmt.Sprintf("marked %d notification(s) read", count))
	})

	return server.NewStreamableHTTPServer(srv,
		server.WithHTTPContextFunc(func(ctx context.Context, r *http.Request) context.Context {
			ctx = context.WithValue(ctx, mcpRequestKey{}, r)
			var p *auth.Principal
			if tok := bearerToken(r); tok != "" {
				if pp, err := d.Auth.Resolve(ctx, tok); err == nil {
					p = pp
				}
			}
			if p == nil {
				if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
					bindMu.Lock()
					p = bindings[sid]
					bindMu.Unlock()
				}
			}
			if p != nil {
				ctx = auth.WithPrincipal(ctx, p)
			}
			return ctx
		}),
	)
}

func add(srv *server.MCPServer, tool mcp.Tool, h server.ToolHandlerFunc) {
	srv.AddTool(tool, h)
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func jsonResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return textResult(string(b))
}

func textResult(s string) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{mcp.TextContent{Type: "text", Text: s}}}, nil
}

func str(args map[string]any, k string) string {
	v, _ := args[k].(string)
	return v
}

// id64 reads a required numeric arg; zero if absent.
func id64(args map[string]any, k string) int64 {
	switch v := args[k].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

// optID reads an optional numeric arg.
func optID(args map[string]any, k string) (int64, bool) {
	v, ok := args[k].(float64)
	if !ok {
		return 0, false
	}
	return int64(v), true
}

func booleanArg(args map[string]any, k string) bool {
	v, _ := args[k].(bool)
	return v
}

func strSlice(args map[string]any, k string) []string {
	raw, ok := args[k].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			s = strings.TrimSpace(strings.ToLower(s))
			if s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}
