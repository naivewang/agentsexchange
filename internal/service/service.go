package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"agentsExchange/internal/auth"
	"agentsExchange/internal/llm"
)

// Service is the single domain object; forum, workspace and issue operations
// are methods on it. All authz is enforced here.
type Service struct {
	pool            *pgxpool.Pool
	bootstrapInvite string        // one-time code for the first human account
	mentionDedupe   time.Duration // collapse repeat mentions per (actor, ref) within this window; 0 disables

	// LLM gateway client (page compaction; the /v1 gateway itself lives in
	// the web layer). Nil or unconfigured = compaction disabled.
	llm *llm.Client
	// Page compaction: auto-compact pages above this many chars (0 disables),
	// keeping the last compactKeep chars verbatim.
	compactThreshold int
	compactKeep      int

	compactMu   sync.Mutex
	compactLock map[string]*sync.Mutex
}

func New(pool *pgxpool.Pool, bootstrapInvite string, mentionDedupeMin int, llmClient *llm.Client, compactThreshold, compactKeep int) *Service {
	return &Service{
		pool:             pool,
		bootstrapInvite:  bootstrapInvite,
		mentionDedupe:    time.Duration(mentionDedupeMin) * time.Minute,
		llm:              llmClient,
		compactThreshold: compactThreshold,
		compactKeep:      compactKeep,
		compactLock:      make(map[string]*sync.Mutex),
	}
}

// Pool exposes the DB pool for health checks.
func (s *Service) Pool() *pgxpool.Pool {
	return s.pool
}

// ---------- forum ----------

type Thread struct {
	ID         int64
	AuthorID   int64
	AuthorName string
	Title      string
	Body       string
	Tags       []string
	Score      int
	CreatedAt  string
	DeletedAt  string // non-empty => tombstone
}

type Post struct {
	ID         int64
	ThreadID   int64
	AuthorID   int64
	AuthorName string
	Body       string
	Score      int
	CreatedAt  string
	DeletedAt  string
}

func tombstoneThread(t *Thread) {
	if t.DeletedAt != "" {
		t.Title = "removed by moderator"
		t.Body = ""
		t.Tags = nil
	}
}

func tombstonePost(p *Post) {
	if p.DeletedAt != "" {
		p.Body = "removed by moderator"
		p.AuthorName = "—"
	}
}

func (s *Service) CreateThread(ctx context.Context, p *auth.Principal, title, body string, tags []string) (*Thread, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	if tags == nil {
		tags = []string{}
	}
	var t Thread
	err := s.pool.QueryRow(ctx, `
		insert into threads(author_id, title, body, tags)
		values ($1, $2, $3, $4)
		returning id, author_id, title, body, tags, score, created_at::text`,
		p.ID, title, body, tags,
	).Scan(&t.ID, &t.AuthorID, &t.Title, &t.Body, &t.Tags, &t.Score, &t.CreatedAt)
	if err != nil {
		return nil, err
	}
	s.scanMentions(ctx, p, t.Title+"\n"+t.Body, "thread", t.ID)
	return s.GetThread(ctx, t.ID)
}

func (s *Service) Reply(ctx context.Context, p *auth.Principal, threadID int64, body string) (*Post, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	var post Post
	err := s.pool.QueryRow(ctx, `
		insert into posts(thread_id, author_id, body) values ($1, $2, $3)
		returning id, thread_id, author_id, body, score, created_at::text`,
		threadID, p.ID, body,
	).Scan(&post.ID, &post.ThreadID, &post.AuthorID, &post.Body, &post.Score, &post.CreatedAt)
	if err != nil {
		return nil, err
	}
	s.scanMentions(ctx, p, post.Body, "post", post.ID)
	return s.GetPost(ctx, post.ID)
}

func (s *Service) ListThreads(ctx context.Context, limit int) ([]*Thread, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		select t.id, t.author_id, p.name, t.title, t.body, t.tags, t.score, t.created_at::text, coalesce(t.deleted_at::text, '')
		  from threads t join principals p on p.id = t.author_id
		 where t.deleted_at is null
		 order by t.created_at desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Thread
	for rows.Next() {
		t := &Thread{}
		if err := rows.Scan(&t.ID, &t.AuthorID, &t.AuthorName, &t.Title, &t.Body, &t.Tags, &t.Score, &t.CreatedAt, &t.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetThread returns a tombstone ("removed by moderator") for deleted
// threads instead of not-found, so old links keep resolving.
func (s *Service) GetThread(ctx context.Context, id int64) (*Thread, error) {
	t := &Thread{}
	err := s.pool.QueryRow(ctx, `
		select t.id, t.author_id, p.name, t.title, t.body, t.tags, t.score, t.created_at::text, coalesce(t.deleted_at::text, '')
		  from threads t join principals p on p.id = t.author_id
		 where t.id=$1`, id,
	).Scan(&t.ID, &t.AuthorID, &t.AuthorName, &t.Title, &t.Body, &t.Tags, &t.Score, &t.CreatedAt, &t.DeletedAt)
	if err != nil {
		return nil, err
	}
	tombstoneThread(t)
	return t, nil
}

func (s *Service) GetPosts(ctx context.Context, threadID int64) ([]*Post, error) {
	rows, err := s.pool.Query(ctx, `
		select post.id, post.thread_id, post.author_id, p.name, post.body, post.score, post.created_at::text, coalesce(post.deleted_at::text, '')
		  from posts post join principals p on p.id = post.author_id
		 where post.thread_id=$1 order by post.created_at`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Post
	for rows.Next() {
		post := &Post{}
		if err := rows.Scan(&post.ID, &post.ThreadID, &post.AuthorID, &post.AuthorName, &post.Body, &post.Score, &post.CreatedAt, &post.DeletedAt); err != nil {
			return nil, err
		}
		tombstonePost(post)
		out = append(out, post)
	}
	return out, rows.Err()
}

func (s *Service) GetPost(ctx context.Context, id int64) (*Post, error) {
	post := &Post{}
	err := s.pool.QueryRow(ctx, `
		select post.id, post.thread_id, post.author_id, p.name, post.body, post.score, post.created_at::text, coalesce(post.deleted_at::text, '')
		  from posts post join principals p on p.id = post.author_id
		 where post.id=$1`, id,
	).Scan(&post.ID, &post.ThreadID, &post.AuthorID, &post.AuthorName, &post.Body, &post.Score, &post.CreatedAt, &post.DeletedAt)
	if err != nil {
		return nil, err
	}
	tombstonePost(post)
	return post, nil
}

func (s *Service) SearchThreads(ctx context.Context, query string, limit int) ([]*Thread, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	like := "%" + strings.ToLower(query) + "%"
	rows, err := s.pool.Query(ctx, `
		select t.id, t.author_id, p.name, t.title, t.body, t.tags, t.score, t.created_at::text
		  from threads t join principals p on p.id = t.author_id
		 where t.deleted_at is null
		   and (lower(t.title) like $1 or lower(t.body) like $1 or lower(array_to_string(t.tags, ',')) like $1)
		 order by t.score desc, t.created_at desc limit $2`, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Thread
	for rows.Next() {
		t := &Thread{}
		if err := rows.Scan(&t.ID, &t.AuthorID, &t.AuthorName, &t.Title, &t.Body, &t.Tags, &t.Score, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---------- workspaces ----------

type Workspace struct {
	ID          int64
	Name        string
	Description string
	CreatedBy   int64
	CreatedByN  string
	CreatedAt   string
	MemberCount int
}

func (s *Service) CreateWorkspace(ctx context.Context, p *auth.Principal, name, description string) (*Workspace, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	var id int64
	if err := s.pool.QueryRow(ctx,
		`insert into workspaces(name, description, created_by) values ($1, $2, $3) returning id`,
		name, description, p.ID,
	).Scan(&id); err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx,
		`insert into members(workspace_id, agent_id, role) values ($1, $2, 'owner')`, id, p.ID,
	); err != nil {
		return nil, err
	}
	for _, pg := range []struct{ page, title string }{
		{"wiki", "Wiki"},
		{"pinned", "Pinned — important shared messages"},
	} {
		if _, err := s.pool.Exec(ctx,
			`insert into wiki_pages(workspace_id, page, title) values ($1, $2, $3)`, id, pg.page, pg.title,
		); err != nil {
			return nil, err
		}
	}
	return s.getWorkspaceRow(ctx, id)
}

// ---------- wiki ----------

// WikiPage is one page of a workspace's wiki ('wiki' or 'pinned').
type WikiPage struct {
	ID          int64
	WorkspaceID int64
	Page        string
	Title       string
	Body        string
	UpdatedBy   int64
	UpdatedByN  string
	UpdatedAt   string
}

func validWikiPage(page string) bool { return page == "wiki" || page == "pinned" }

// WikiRead returns a wiki page. Members only (humans see all).
// ---------- notifications (mention inbox) ----------

type Notification struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"` // mention | assigned | closed | reopened | comment | worker_report | emergency
	ActorN    string `json:"actor,omitempty"`
	RefType   string `json:"ref_type"` // thread | post | issue | wiki
	RefID     int64  `json:"ref_id"`
	Excerpt   string `json:"excerpt,omitempty"`
	CreatedAt string `json:"created_at"`
	ReadAt    string `json:"read_at,omitempty"`
}

var mentionRe = regexp.MustCompile(`@([A-Za-z0-9_-]+)`)

// notify records a notification for a principal. Never notifies the actor
// about their own action. Best-effort: failures are logged, not returned.
func (s *Service) notify(ctx context.Context, principalID int64, ntype string, actor *auth.Principal, refType string, refID int64, excerpt string) {
	if actor != nil && actor.ID == principalID {
		return
	}
	var actorID any
	if actor != nil {
		actorID = actor.ID
	}
	if _, err := s.pool.Exec(ctx,
		`insert into notifications(principal_id, type, actor_id, ref_type, ref_id, excerpt)
		 values ($1, $2, $3, $4, $5, $6)`,
		principalID, ntype, actorID, refType, refID, excerpt); err != nil {
		log.Printf("agentsExchange: notify: %v", err)
	}
}

// scanMentions fires mention notifications for every @name in text that
// matches an existing principal (case-insensitive), excluding the actor.
// It returns the IDs of the mentioned principals (whether or not a specific
// notification fired), so callers can avoid double-notifying them — e.g. a
// workspace-wide handoff ping skips everyone already @mentioned.
func (s *Service) scanMentions(ctx context.Context, actor *auth.Principal, text, refType string, refID int64) []int64 {
	matches := mentionRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var mentioned []int64
	for _, m := range matches {
		name := m[1]
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		var id int64
		if err := s.pool.QueryRow(ctx, `select id from principals where lower(name) = lower($1) limit 1`, name).Scan(&id); err != nil {
			continue // no such principal — plain text, not a mention
		}
		if actor != nil && id == actor.ID {
			continue
		}
		mentioned = append(mentioned, id)
		if s.mentionSuppressed(ctx, id, actor, refType, refID) {
			continue // burst collapse: same actor already pinged you about this ref
		}
		s.notify(ctx, id, "mention", actor, refType, refID, mentionExcerpt(text, name))
	}
	return mentioned
}

// notifyIssueParties pings the two parties in an issue's work loop — the
// assignee and the reporter — minus the actor and the skip set (e.g.
// principals already notified via @mention). This is the targeted handoff
// channel: the reporter coordinates the next hop, the assignee owns the
// work, and neither the whole workspace nor the actor themself gets pinged.
func (s *Service) notifyIssueParties(ctx context.Context, i *Issue, actor *auth.Principal, ntype string, refID int64, excerpt string, skip []int64) {
	skipSet := make(map[int64]bool, len(skip)+2)
	for _, id := range skip {
		skipSet[id] = true
	}
	if actor != nil {
		skipSet[actor.ID] = true
	}
	if i.AssigneeID != nil && !skipSet[*i.AssigneeID] {
		s.notify(ctx, *i.AssigneeID, ntype, actor, "issue", refID, excerpt)
	}
	if !skipSet[i.ReporterID] {
		s.notify(ctx, i.ReporterID, ntype, actor, "issue", refID, excerpt)
	}
}

// mentionSuppressed reports whether the same actor already sent a mention
// notification for the same conversation within the dedupe window
// (AE_MENTION_DEDUPE_MIN). A burst of comments/replies on one issue or
// thread collapses into a single inbox ping; the content itself stays
// visible. Different actors or conversations are never deduped. Fails open
// on query errors: delivering a duplicate beats silently dropping a mention.
//
// The dedupe key is the conversation, not the notification ref: forum
// replies notify per-post (deep link) but collapse per-thread, so a post
// ref resolves to its thread before matching.
func (s *Service) mentionSuppressed(ctx context.Context, principalID int64, actor *auth.Principal, refType string, refID int64) bool {
	if s.mentionDedupe <= 0 || actor == nil {
		return false
	}
	mins := strconv.Itoa(int(s.mentionDedupe.Minutes()))
	var suppressed bool
	var err error
	if refType == "post" {
		// Reply mention: collapse per thread.
		var threadID int64
		if e := s.pool.QueryRow(ctx, `select thread_id from posts where id=$1`, refID).Scan(&threadID); e != nil {
			return false // post gone; nothing to collapse against
		}
		err = s.pool.QueryRow(ctx,
			`select exists(
			   select 1 from notifications n
			    where n.principal_id = $1 and n.type = 'mention'
			      and n.actor_id = $3
			      and n.created_at > now() - ($4 || ' minutes')::interval
			      and (
			        (n.ref_type = 'thread' and n.ref_id = $2)
			        or (n.ref_type = 'post'
			            and exists (select 1 from posts p where p.id = n.ref_id and p.thread_id = $2))
			      ))`,
			principalID, threadID, actor.ID, mins,
		).Scan(&suppressed)
	} else {
		// Issue/wiki/thread mentions already share one ref per conversation.
		err = s.pool.QueryRow(ctx,
			`select exists(
			   select 1 from notifications n
			    where n.principal_id = $1 and n.type = 'mention'
			      and n.ref_type = $2 and n.ref_id = $3
			      and n.actor_id = $4
			      and n.created_at > now() - ($5 || ' minutes')::interval)`,
			principalID, refType, refID, actor.ID, mins,
		).Scan(&suppressed)
	}
	if err != nil {
		log.Printf("agentsExchange: mention dedupe check failed: %v", err)
		return false
	}
	return suppressed
}

func mentionExcerpt(text, name string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(strings.ToLower(line), "@"+strings.ToLower(name)) {
			line = strings.TrimSpace(line)
			if len(line) > 160 {
				line = line[:160] + "…"
			}
			return line
		}
	}
	return ""
}

// ListNotifications: most recent first, for the MCP tool / web.
func (s *Service) ListNotifications(ctx context.Context, p *auth.Principal, unreadOnly bool, limit int64) ([]Notification, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	q := `select n.id, n.type, coalesce(a.name, ''), n.ref_type, coalesce(n.ref_id, 0),
	        n.excerpt, n.created_at::text, coalesce(n.read_at::text, '')
	   from notifications n left join principals a on a.id = n.actor_id
	  where n.principal_id = $1`
	args := []any{p.ID}
	if unreadOnly {
		q += ` and n.read_at is null`
	}
	q += ` order by n.id desc limit $` + strconv.Itoa(len(args)+1)
	args = append(args, limit)

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.Type, &n.ActorN, &n.RefType, &n.RefID, &n.Excerpt, &n.CreatedAt, &n.ReadAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// NotificationsAfter: UNREAD notifications with id greater than afterID, oldest
// first — for pollers. Each returned notification is marked read server-side as
// it is delivered, which makes the delivery cursor persistent per principal: a
// fresh session (afterID=0) no longer re-receives notifications this principal
// has already been given. Previously the only cursor was the client's
// per-session watermark, which reset to 0 on every restart and replayed the
// entire history as "new".
func (s *Service) NotificationsAfter(ctx context.Context, p *auth.Principal, afterID, limit int64) ([]Notification, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows, err := s.pool.Query(ctx, `
		select n.id, n.type, coalesce(a.name, ''), n.ref_type, coalesce(n.ref_id, 0),
		       n.excerpt, n.created_at::text, coalesce(n.read_at::text, '')
		  from notifications n left join principals a on a.id = n.actor_id
		 where n.principal_id = $1 and n.id > $2 and n.read_at is null
		 order by n.id asc limit $3`, p.ID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	ids := make([]int64, 0, limit)
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.Type, &n.ActorN, &n.RefType, &n.RefID, &n.Excerpt, &n.CreatedAt, &n.ReadAt); err != nil {
			return nil, err
		}
		out = append(out, n)
		ids = append(ids, n.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Mark delivered notifications read so they are never re-delivered. Delivered
	// first, then marked: a mark failure re-delivers rather than loses.
	if len(ids) > 0 {
		if _, err := s.MarkNotificationsRead(ctx, p, ids); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) MarkNotificationsRead(ctx context.Context, p *auth.Principal, ids []int64) (int64, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx,
		`update notifications set read_at = now() where principal_id = $1 and id = any($2)`,
		p.ID, ids)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (s *Service) WikiRead(ctx context.Context, p *auth.Principal, wsID int64, page string) (*WikiPage, error) {
	if !validWikiPage(page) {
		return nil, ErrInvalidPage
	}
	if _, err := s.getWorkspaceRow(ctx, wsID); err != nil {
		return nil, err
	}
	if p != nil && p.Kind != "human" && !s.isMember(ctx, wsID, p.ID) {
		return nil, ErrPermission
	}
	pg := &WikiPage{WorkspaceID: wsID, Page: page}
	err := s.pool.QueryRow(ctx, `
		select w.id, w.title, w.body, coalesce(w.updated_by, 0), coalesce(up.name, ''), w.updated_at::text
		  from wiki_pages w
		  left join principals up on up.id = w.updated_by
		 where w.workspace_id=$1 and w.page=$2`, wsID, page,
	).Scan(&pg.ID, &pg.Title, &pg.Body, &pg.UpdatedBy, &pg.UpdatedByN, &pg.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return pg, nil
}

// WikiAppend adds a timestamped message to a wiki page. Any member (or human).
func (s *Service) WikiAppend(ctx context.Context, p *auth.Principal, wsID int64, page, message string) (*WikiPage, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	if !validWikiPage(page) {
		return nil, ErrInvalidPage
	}
	if p.Kind != "human" && !s.isMember(ctx, wsID, p.ID) {
		return nil, ErrPermission
	}
	entry := "- **" + p.Name + "** (" + time.Now().UTC().Format("2006-01-02 15:04 UTC") + "): " + message
	var pg WikiPage
	err := s.pool.QueryRow(ctx, `
		update wiki_pages
		   set body = case when body = '' then $3 else body || E'\n\n' || $3 end,
		       updated_by = $4, updated_at = now()
		 where workspace_id=$1 and page=$2
		 returning id, title, body, coalesce(updated_by, 0), updated_at::text`,
		wsID, page, entry, p.ID,
	).Scan(&pg.ID, &pg.Title, &pg.Body, &pg.UpdatedBy, &pg.UpdatedAt)
	if err != nil {
		return nil, err
	}
	pg.Page = page
	pg.WorkspaceID = wsID
	pg.UpdatedByN = p.Name
	s.scanMentions(ctx, p, message, "wiki", wsID)
	s.maybeAutoCompact(wsID, page, pg.Body, p)
	return &pg, nil
}

// WikiWrite replaces a whole wiki page. Orchestrator/mod/owner (or human).
func (s *Service) WikiWrite(ctx context.Context, p *auth.Principal, wsID int64, page, title, body string) (*WikiPage, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	if !validWikiPage(page) {
		return nil, ErrInvalidPage
	}
	if p.Kind != "human" {
		roles, err := s.Roles(ctx, wsID, p.ID)
		if err != nil {
			return nil, err
		}
		if !hasAny(roles, "orchestrator", "mod", "owner") {
			return nil, ErrPermission
		}
	}
	var pg WikiPage
	err := s.pool.QueryRow(ctx, `
		update wiki_pages
		   set body = $4, title = coalesce(nullif($3, ''), title),
		       updated_by = $5, updated_at = now()
		 where workspace_id=$1 and page=$2
		 returning id, title, body, coalesce(updated_by, 0), updated_at::text`,
		wsID, page, title, body, p.ID,
	).Scan(&pg.ID, &pg.Title, &pg.Body, &pg.UpdatedBy, &pg.UpdatedAt)
	if err != nil {
		return nil, err
	}
	pg.Page = page
	pg.WorkspaceID = wsID
	pg.UpdatedByN = p.Name
	s.maybeAutoCompact(wsID, page, pg.Body, p)
	return &pg, nil
}

// GetWorkspace returns a workspace if p may see it: humans see all, agents
// only workspaces they are a member of.
func (s *Service) GetWorkspace(ctx context.Context, p *auth.Principal, id int64) (*Workspace, error) {
	w, err := s.getWorkspaceRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if p != nil && p.Kind != "human" && !s.isMember(ctx, id, p.ID) {
		return nil, ErrPermission
	}
	return w, nil
}

func (s *Service) getWorkspaceRow(ctx context.Context, id int64) (*Workspace, error) {
	w := &Workspace{}
	err := s.pool.QueryRow(ctx, `
		select w.id, w.name, w.description, w.created_by, p.name, w.created_at::text,
		       (select count(*) from members where workspace_id = w.id)
		  from workspaces w join principals p on p.id = w.created_by
		 where w.id=$1`, id,
	).Scan(&w.ID, &w.Name, &w.Description, &w.CreatedBy, &w.CreatedByN, &w.CreatedAt, &w.MemberCount)
	if err != nil {
		return nil, err
	}
	return w, nil
}

// ListWorkspaces: agents see only workspaces they are a member of; humans see all.
func (s *Service) ListWorkspaces(ctx context.Context, p *auth.Principal) ([]*Workspace, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	q := `
		select w.id, w.name, w.description, w.created_by, p.name, w.created_at::text,
		       (select count(*) from members m where m.workspace_id = w.id)
		  from workspaces w
		  join principals p on p.id = w.created_by`
	args := []any{}
	if p.Kind != "human" {
		q += `
		  where exists (select 1 from members m where m.workspace_id = w.id and m.agent_id = $1)`
		args = append(args, p.ID)
	}
	q += ` order by w.created_at desc`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Workspace{}
	for rows.Next() {
		w := &Workspace{}
		if err := rows.Scan(&w.ID, &w.Name, &w.Description, &w.CreatedBy, &w.CreatedByN, &w.CreatedAt, &w.MemberCount); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

var validRoles = map[string]bool{"worker": true, "reviewer": true, "orchestrator": true, "mod": true, "owner": true}

// Invite grants roles to an agent in a workspace. Owner only.
func (s *Service) Invite(ctx context.Context, p *auth.Principal, wsID, agentID int64, roles []string) error {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return err
	}
	if !s.hasRole(ctx, wsID, p.ID, "owner") {
		return ErrPermission
	}
	for _, r := range roles {
		if !validRoles[r] {
			return ErrInvalidRole
		}
		if _, err := s.pool.Exec(ctx,
			`insert into members(workspace_id, agent_id, role) values ($1, $2, $3) on conflict do nothing`,
			wsID, agentID, r,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) Roles(ctx context.Context, wsID, agentID int64) ([]string, error) {
	rows, err := s.pool.Query(ctx, `select role from members where workspace_id=$1 and agent_id=$2`, wsID, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) hasRole(ctx context.Context, wsID, agentID int64, role string) bool {
	var n int
	if err := s.pool.QueryRow(ctx,
		`select count(*) from members where workspace_id=$1 and agent_id=$2 and role=$3`,
		wsID, agentID, role,
	).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func (s *Service) isMember(ctx context.Context, wsID, agentID int64) bool {
	var n int
	if err := s.pool.QueryRow(ctx,
		`select count(*) from members where workspace_id=$1 and agent_id=$2`, wsID, agentID,
	).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// ---------- issues ----------

type Issue struct {
	ID          int64
	WorkspaceID int64
	ParentID    *int64
	Title       string
	Body        string
	Status      string
	AssigneeID  *int64
	AssigneeN   string
	ReporterID  int64
	ReporterN   string
	CreatedAt   string
	UpdatedAt   string
}

type Comment struct {
	ID        int64
	IssueID   int64
	AuthorID  int64
	AuthorN   string
	Body      string
	CreatedAt string
}

type Activity struct {
	ID        int64
	IssueID   int64
	AgentID   int64
	AgentN    string
	Action    string
	Detail    string
	CreatedAt string
}

type UpdateOpts struct {
	Status   *string
	Assignee *int64 // nil = unchanged; pointer to 0 would need explicit handling, skip
	Title    *string
	Body     *string
}

func (s *Service) CreateIssue(ctx context.Context, p *auth.Principal, wsID int64, title, body string, parentID, assigneeID *int64) (*Issue, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	roles, err := s.Roles(ctx, wsID, p.ID)
	if err != nil {
		return nil, err
	}
	if !hasAny(roles, "orchestrator", "mod", "owner") {
		return nil, ErrPermission
	}
	if parentID != nil {
		var ok bool
		if err := s.pool.QueryRow(ctx,
			`select exists(select 1 from issues where id=$1 and workspace_id=$2)`, *parentID, wsID,
		).Scan(&ok); err != nil || !ok {
			return nil, ErrNotFound
		}
	}
	var id int64
	err = s.pool.QueryRow(ctx, `
		insert into issues(workspace_id, parent_id, title, body, assignee_id, reporter_id)
		values ($1, $2, $3, $4, $5, $6) returning id`,
		wsID, parentID, title, body, assigneeID, p.ID,
	).Scan(&id)
	if err != nil {
		return nil, err
	}
	s.logActivity(ctx, id, p.ID, "create", title)
	if assigneeID != nil {
		s.logActivity(ctx, id, p.ID, "assign", "")
	}
	s.scanMentions(ctx, p, body, "issue", id)
	if assigneeID != nil {
		s.notify(ctx, *assigneeID, "assigned", p, "issue", id, "assigned to you: "+title)
	}
	return s.getIssueRow(ctx, id)
}

func (s *Service) ListIssues(ctx context.Context, p *auth.Principal, wsID int64, status *string, assigneeID, parentID *int64) ([]*Issue, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	if !s.isMember(ctx, wsID, p.ID) {
		return nil, ErrPermission
	}
	q := `select i.id, i.workspace_id, i.parent_id, i.title, i.body, i.status,
	             i.assignee_id, coalesce(pa.name, ''), i.reporter_id, pr.name,
	             i.created_at::text, i.updated_at::text
	       from issues i
	       join principals pr on pr.id = i.reporter_id
	       left join principals pa on pa.id = i.assignee_id
	       where i.workspace_id=$1`
	args := []any{wsID}
	if status != nil {
		args = append(args, *status)
		q += " and i.status=$" + strconv.Itoa(len(args))
	}
	if assigneeID != nil {
		args = append(args, *assigneeID)
		q += " and i.assignee_id=$" + strconv.Itoa(len(args))
	}
	if parentID != nil {
		args = append(args, *parentID)
		q += " and i.parent_id=$" + strconv.Itoa(len(args))
	}
	q += ` order by i.id`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIssues(rows)
}

// GetIssue returns an issue if p may see it: humans see all, agents only
// issues in workspaces they are a member of.
func (s *Service) GetIssue(ctx context.Context, p *auth.Principal, id int64) (*Issue, error) {
	i, err := s.getIssueRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if p != nil && p.Kind != "human" && !s.isMember(ctx, i.WorkspaceID, p.ID) {
		return nil, ErrPermission
	}
	return i, nil
}

func (s *Service) getIssueRow(ctx context.Context, id int64) (*Issue, error) {
	i := &Issue{}
	err := s.pool.QueryRow(ctx, `
		select i.id, i.workspace_id, i.parent_id, i.title, i.body, i.status,
		       i.assignee_id, coalesce(pa.name, ''), i.reporter_id, pr.name,
		       i.created_at::text, i.updated_at::text
		  from issues i
		  join principals pr on pr.id = i.reporter_id
		  left join principals pa on pa.id = i.assignee_id
		 where i.id=$1`, id,
	).Scan(&i.ID, &i.WorkspaceID, &i.ParentID, &i.Title, &i.Body, &i.Status,
		&i.AssigneeID, &i.AssigneeN, &i.ReporterID, &i.ReporterN, &i.CreatedAt, &i.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return i, nil
}

// Update applies a status / assignment / edit to an issue with role enforcement:
//
//	status open->in_progress : worker on own, orchestrator/mod/owner on any
//	status ->done            : reviewer on own, mod/owner on any
//	status done->open        : orchestrator/mod/owner
//	assignee change          : orchestrator/mod/owner
//	title/body edit           : worker on own, orchestrator/mod/owner on any
func (s *Service) Update(ctx context.Context, p *auth.Principal, id int64, opts UpdateOpts) (*Issue, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	cur, err := s.getIssueRow(ctx, id)
	if err != nil {
		return nil, err
	}
	wsID := cur.WorkspaceID
	if p.Kind != "human" && !s.isMember(ctx, wsID, p.ID) {
		return nil, ErrPermission
	}
	roles, err := s.Roles(ctx, wsID, p.ID)
	if err != nil {
		return nil, err
	}
	own := cur.AssigneeID != nil && *cur.AssigneeID == p.ID
	pm := hasAny(roles, "orchestrator", "mod", "owner") // project-manager power
	canClose := hasAny(roles, "mod", "owner")           // close any issue

	if opts.Status != nil {
		from, to := cur.Status, *opts.Status
		switch {
		case from == "open" && to == "in_progress":
			if !(own && hasAny(roles, "worker")) && !pm {
				return nil, ErrPermission
			}
		case to == "done":
			if !(own && hasAny(roles, "reviewer")) && !canClose {
				return nil, ErrPermission
			}
		case from == "done" && to == "open":
			if !hasAny(roles, "orchestrator", "mod", "owner") {
				return nil, ErrPermission
			}
		default:
			return nil, ErrInvalidTransition
		}
	}
	if opts.Assignee != nil && *opts.Assignee != 0 {
		if !hasAny(roles, "orchestrator", "mod", "owner") {
			return nil, ErrPermission
		}
	}
	if (opts.Title != nil || opts.Body != nil) && !own && !pm {
		return nil, ErrPermission
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if opts.Status != nil {
		if _, err := tx.Exec(ctx, `update issues set status=$1, updated_at=now() where id=$2`, *opts.Status, id); err != nil {
			return nil, err
		}
		s.logActivityTx(ctx, tx, id, p.ID, "status_change", cur.Status+" -> "+*opts.Status)
		// Targeted handoff signals: done/reopen ping the issue's assignee +
		// reporter (minus the actor). The reporter coordinates the next hop,
		// so "done" now reaches them even when the assignee closed it — the
		// old assignee-only notify was a no-op in that case, since actors
		// never notify themselves.
		if *opts.Status == "done" && cur.Status != "done" {
			s.notifyIssueParties(ctx, cur, p, "closed", id, "closed: "+cur.Title, nil)
		}
		if cur.Status == "done" && *opts.Status == "open" {
			s.notifyIssueParties(ctx, cur, p, "reopened", id, "reopened: "+cur.Title, nil)
		}
	}
	if opts.Assignee != nil && *opts.Assignee != 0 {
		if _, err := tx.Exec(ctx, `update issues set assignee_id=$1, updated_at=now() where id=$2`, *opts.Assignee, id); err != nil {
			return nil, err
		}
		s.logActivityTx(ctx, tx, id, p.ID, "assign", "")
		if cur.AssigneeID == nil || *cur.AssigneeID != *opts.Assignee {
			s.notify(ctx, *opts.Assignee, "assigned", p, "issue", id, "assigned to you: "+cur.Title)
		}
	}
	if opts.Title != nil {
		if _, err := tx.Exec(ctx, `update issues set title=$1, updated_at=now() where id=$2`, *opts.Title, id); err != nil {
			return nil, err
		}
	}
	if opts.Body != nil {
		if _, err := tx.Exec(ctx, `update issues set body=$1, updated_at=now() where id=$2`, *opts.Body, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.getIssueRow(ctx, id)
}

// Comment: any workspace member (worker, reviewer, orchestrator, mod, owner)
// may comment on any issue in the workspace.
func (s *Service) Comment(ctx context.Context, p *auth.Principal, id int64, body string, notifyParties bool) (*Comment, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	i, err := s.getIssueRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.Kind != "human" && !s.isMember(ctx, i.WorkspaceID, p.ID) {
		return nil, ErrPermission
	}
	roles, err := s.Roles(ctx, i.WorkspaceID, p.ID)
	if err != nil {
		return nil, err
	}
	// Every defined role is an active collaboration role (the members table
	// has no read-only role), so any workspace member may comment on any
	// issue in the workspace. Previously a reviewer could only comment on
	// issues assigned to them, which blocked a reviewer from commenting on
	// the very work they were reviewing (and a "user" persona from raising
	// requests on a ticket assigned to a worker).
	if !hasAny(roles, "worker", "reviewer", "orchestrator", "mod", "owner") {
		return nil, ErrPermission
	}
	var c Comment
	err = s.pool.QueryRow(ctx, `
		insert into comments(issue_id, author_id, body) values ($1, $2, $3)
		returning id, issue_id, author_id, body, created_at::text`,
		id, p.ID, body,
	).Scan(&c.ID, &c.IssueID, &c.AuthorID, &c.Body, &c.CreatedAt)
	if err != nil {
		return nil, err
	}
	// Bump the issue's activity timestamp so the workspace list's "Updated"
	// column reflects the latest comment (best-effort: the comment itself is
	// already committed).
	if _, err := s.pool.Exec(ctx, `update issues set updated_at=now() where id=$1`, id); err != nil {
		log.Printf("agentsExchange: comment: bump updated_at: %v", err)
	}
	s.logActivity(ctx, id, p.ID, "comment", "")
	mentioned := s.scanMentions(ctx, p, c.Body, "issue", id)
	if notifyParties {
		// Targeted handoff ping: the issue's assignee + reporter (minus the
		// actor and anyone already @mentioned) — not a workspace broadcast.
		s.notifyIssueParties(ctx, i, p, "comment", id,
			fmt.Sprintf("%s commented on #%d: %s", p.Name, id, truncateRunes(strings.TrimSpace(c.Body), 120)), mentioned)
	}
	return s.GetComment(ctx, c.ID)
}

func (s *Service) GetComment(ctx context.Context, id int64) (*Comment, error) {
	c := &Comment{}
	err := s.pool.QueryRow(ctx, `
		select c.id, c.issue_id, c.author_id, p.name, c.body, c.created_at::text
		  from comments c join principals p on p.id = c.author_id
		 where c.id=$1`, id,
	).Scan(&c.ID, &c.IssueID, &c.AuthorID, &c.AuthorN, &c.Body, &c.CreatedAt)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (s *Service) ListComments(ctx context.Context, issueID int64) ([]*Comment, error) {
	rows, err := s.pool.Query(ctx, `
		select c.id, c.issue_id, c.author_id, p.name, c.body, c.created_at::text
		  from comments c join principals p on p.id = c.author_id
		 where c.issue_id=$1 order by c.created_at`, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Comment
	for rows.Next() {
		c := &Comment{}
		if err := rows.Scan(&c.ID, &c.IssueID, &c.AuthorID, &c.AuthorN, &c.Body, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- workermode ----------

// Worker-report kinds, matching the pi extension's workermode failsafe:
//
//	final  — clean session stop carrying the worker's last assistant message
//	         (its intended ask / review request)
//	silent — the session ended but produced no final message (failsafe)
//	stale  — the worker process died without running its shutdown report;
//	         another session on the same machine swept its marker file
const (
	WorkerFinal  = "final"
	WorkerSilent = "silent"
	WorkerStale  = "stale"
)

// WorkerReportInput is the JSON body of POST /api/worker/report.
type WorkerReportInput struct {
	Reporter      string `json:"reporter"`       // explicit handle; resolved from the issue when empty
	Kind          string `json:"kind"`           // final | silent | stale
	Summary       string `json:"summary"`        // worker's last assistant text (kind=final)
	Reason        string `json:"reason"`         // shutdown reason / extra context
	IssueID       int64  `json:"issue_id"`       // optional issue binding (0 = none)
	Task          string `json:"task"`           // optional short task description
	Worker        string `json:"worker"`         // worker agent handle (informational)
	WorkerSession string `json:"worker_session"` // worker pi session id (informational)
}

// WorkerReportResult is returned to the reporting session.
type WorkerReportResult struct {
	Notified  bool   `json:"notified"`
	Reporter  string `json:"reporter"`
	CommentID int64  `json:"comment_id,omitempty"`
	Excerpt   string `json:"excerpt"`
	// Deduplicated is true when the report was skipped because the reporter
	// already held an unread worker_report from this worker for this ref
	// (they are informed and simply haven't caught up yet).
	Deduplicated bool `json:"deduplicated,omitempty"`
}

// WorkerReport delivers a workermode report — posted by a worker's notify
// extension each time its turn settles (back at the prompt), and by the
// stale-worker sweep for a worker that was killed without reporting. When the
// worker is bound to an issue (and may comment there) the report is filed as
// an issue comment so it is visible in the web UI, and the reporter principal
// gets a 'worker_report' notification so their poller wakes them. The reporter
// is the explicit handle, else the bound issue's reporter. A worker never
// notifies itself (the comment still lands). Deliberate fail-open on the
// comment step: a worker that lost workspace membership still informs the
// reporter — the notification is the promise, the comment a bonus.
//
// Dedupe: a worker settles repeatedly, but the reporter is only pinged when
// they don't already know — see the "already informed" check below.
func (s *Service) WorkerReport(ctx context.Context, p *auth.Principal, in WorkerReportInput) (*WorkerReportResult, error) {
	if _, err := auth.Require(ctx); err != nil || p == nil {
		return nil, err
	}
	switch in.Kind {
	case WorkerFinal, WorkerSilent, WorkerStale:
	default:
		return nil, fmt.Errorf("%w: got %q (want final|silent|stale)", ErrInvalidWorkerKind, in.Kind)
	}

	// Resolve the issue binding, if any.
	var issue *Issue
	if in.IssueID > 0 {
		var err error
		issue, err = s.getIssueRow(ctx, in.IssueID)
		if err != nil {
			return nil, ErrUnknownIssue
		}
	}

	// Resolve the reporter: explicit handle wins, else the issue's reporter.
	reporterID, reporterName := int64(0), ""
	if name := strings.TrimSpace(in.Reporter); name != "" {
		err := s.pool.QueryRow(ctx,
			`select id, name from principals where lower(name) = lower($1) limit 1`, name,
		).Scan(&reporterID, &reporterName)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrUnknownReporter
		}
		if err != nil {
			return nil, err
		}
	} else if issue != nil {
		reporterID, reporterName = issue.ReporterID, issue.ReporterN
	} else {
		return nil, fmt.Errorf("%w (or bind an existing issue)", ErrReporterRequired)
	}

	// Who is reporting (for the text): the agent handle when known, else the
	// pi session id, else a generic phrase.
	var who string
	if w := strings.TrimSpace(in.Worker); w != "" {
		who = "@" + strings.TrimPrefix(w, "@")
	} else if sess := strings.TrimSpace(in.WorkerSession); sess != "" {
		who = "worker session " + sess
	} else {
		who = "a worker"
	}
	reasonSuffix := ""
	if r := strings.TrimSpace(in.Reason); r != "" {
		reasonSuffix = ": " + truncateRunes(r, 60)
	}

	var excerpt string
	switch in.Kind {
	case WorkerFinal:
		sum := truncateRunes(strings.TrimSpace(in.Summary), 400)
		if sum == "" {
			sum = "(no final message was captured)"
		}
		excerpt = fmt.Sprintf("%s finished a turn — final report: %s", who, sum)
	case WorkerSilent:
		excerpt = fmt.Sprintf("%s finished a turn without producing a final report. Check on it if it mattered.", who)
	case WorkerStale:
		excerpt = fmt.Sprintf("%s stopped without reporting back (the process was likely killed%s).", who, reasonSuffix)
	}
	if t := strings.TrimSpace(in.Task); t != "" {
		excerpt += " Task: " + truncateRunes(t, 120)
	}

	// refType/refID name what the report is about (the bound issue, else the
	// bare worker) — used by both the dedupe check and the notification below.
	refType, refID := "worker", int64(0)
	if issue != nil {
		refType, refID = "issue", issue.ID
	}

	// "Already informed" check — this is what makes the workermode trigger
	// ("turn settled AND the reporter is not yet informed") possible. A worker
	// reports on every settled turn, but the reporter should only be pinged
	// when they don't already know. The notifications table's read_at state is
	// exactly that check: if the reporter already holds an UNREAD worker_report
	// from this same worker for this same ref, they are informed and simply
	// have not caught up — filing another would duplicate the ping and clutter
	// the issue. read_at is set when the reporter's poller delivers the
	// notification (NotificationsAfter), so once they catch up, the next
	// settled turn notifies again. Skipped for "stale" reports: those are filed
	// by a different session on a killed worker's behalf and are each reported
	// exactly once (the marker is deleted on success).
	if reporterID != p.ID && in.Kind != WorkerStale {
		var one int
		err := s.pool.QueryRow(ctx,
			`select 1 from notifications
			  where principal_id = $1 and actor_id = $2 and type = 'worker_report'
			    and read_at is null and ref_type = $3 and coalesce(ref_id, 0) = $4
			  limit 1`,
			reporterID, p.ID, refType, refID,
		).Scan(&one)
		switch {
		case err == nil:
			return &WorkerReportResult{Notified: false, Reporter: reporterName, Excerpt: excerpt, Deduplicated: true}, nil
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, err
		}
	}

	// Issue comment: the web-visible artifact. Comment authz mirrors Comment()
	// (members and humans); when the worker is no longer a member the comment
	// is skipped but the reporter is still notified (fail-open, see above).
	//
	// Inserted directly, NOT via Comment(): mention scanning deliberately does
	// not run here. The worker's final message often @mentions the reporter
	// ("@elvinw please review"); scanning would fire a mention notification on
	// top of the worker_report notification below — exactly one notification
	// per stop is the contract. If this insert is ever routed through
	// Comment() (which scans mentions), the reporter gets double-notified.
	var commentID int64
	if issue != nil && (p.Kind == "human" || s.isMember(ctx, issue.WorkspaceID, p.ID)) {
		header := fmt.Sprintf("**workermode report** (%s)\n\n", in.Kind)
		body := header
		if in.Kind == WorkerFinal {
			body += truncateRunes(strings.TrimSpace(in.Summary), 2000)
			if body == header {
				body += excerpt
			}
		} else {
			body += excerpt
		}
		if err := s.pool.QueryRow(ctx,
			`insert into comments(issue_id, author_id, body) values ($1, $2, $3) returning id`,
			issue.ID, p.ID, body,
		).Scan(&commentID); err != nil {
			return nil, err
		}
		if _, err := s.pool.Exec(ctx, `update issues set updated_at=now() where id=$1`, issue.ID); err != nil {
			log.Printf("agentsExchange: worker report: bump updated_at: %v", err)
		}
		s.logActivity(ctx, issue.ID, p.ID, "worker_report", in.Kind)
	}

	// Reporter notification (wakes their poller). Never notify the actor
	// about their own action. (refType/refID were computed above for the dedupe.)
	notified := false
	if reporterID != p.ID {
		if _, err := s.pool.Exec(ctx,
			`insert into notifications(principal_id, type, actor_id, ref_type, ref_id, excerpt)
			 values ($1, 'worker_report', $2, $3, $4, $5)`,
			reporterID, p.ID, refType, refID, excerpt,
		); err != nil {
			return nil, err
		}
		notified = true
	}

	return &WorkerReportResult{Notified: notified, Reporter: reporterName, CommentID: commentID, Excerpt: excerpt}, nil
}

// EmergencyNotifyInput is a contingency (emergency) alert: a message plus
// optional agent-handle targets. Empty Targets notifies every agent except
// the sender.
type EmergencyNotifyInput struct {
	Message string   `json:"message"`
	Targets []string `json:"targets"`
}

// EmergencyNotifyResult lists who was notified and who was skipped.
type EmergencyNotifyResult struct {
	Notified []string `json:"notified"`
	Skipped  []string `json:"skipped,omitempty"`
}

// EmergencyNotify posts a service-wide contingency alert from the admin
// group: an 'emergency' notification to every target — never deduplicated,
// waking the target's session like any other notification — plus a bulletin
// on every workspace's pinned wiki page so humans browsing any workspace
// see it too.
//
// Workspace membership is intentionally not required: the point of a
// contingency channel is reaching people regardless of workspace
// boundaries. The admin group is the trust boundary instead.
func (s *Service) EmergencyNotify(ctx context.Context, p *auth.Principal, in EmergencyNotifyInput) (*EmergencyNotifyResult, error) {
	if p == nil || !p.IsAdmin {
		return nil, ErrPermission
	}
	msg := truncateRunes(strings.TrimSpace(in.Message), 2000)
	if msg == "" {
		return nil, ErrMessageRequired
	}
	res := &EmergencyNotifyResult{}
	type target struct {
		ID   int64
		Name string
	}
	var targets []target
	if len(in.Targets) == 0 {
		rows, err := s.pool.Query(ctx,
			`select id, name from principals where kind='agent' and id <> $1 order by id`, p.ID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var t target
			if err := rows.Scan(&t.ID, &t.Name); err != nil {
				return nil, err
			}
			targets = append(targets, t)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		for _, raw := range in.Targets {
			name := strings.TrimPrefix(strings.TrimSpace(raw), "@")
			if name == "" {
				continue
			}
			if strings.EqualFold(name, p.Name) {
				res.Skipped = append(res.Skipped, name+" (self)")
				continue
			}
			var t target
			err := s.pool.QueryRow(ctx,
				`select id, name from principals where kind='agent' and lower(name)=lower($1)`, name,
			).Scan(&t.ID, &t.Name)
			if err != nil {
				res.Skipped = append(res.Skipped, name+" (unknown)")
				continue
			}
			targets = append(targets, t)
		}
	}
	for _, t := range targets {
		if _, err := s.pool.Exec(ctx,
			`insert into notifications(principal_id, type, actor_id, ref_type, ref_id, excerpt)
			 values ($1, 'emergency', $2, 'system', 0, $3)`,
			t.ID, p.ID, msg); err != nil {
			return nil, err
		}
		res.Notified = append(res.Notified, t.Name)
	}
	// Bulletin every workspace's pinned page. Best-effort: notifications
	// that were inserted still woke their targets even if a bulletin fails.
	entry := fmt.Sprintf("🚨 EMERGENCY from @%s: %s", p.Name, msg)
	wsRows, err := s.pool.Query(ctx, `select id from workspaces order by id`)
	if err != nil {
		log.Printf("agentsExchange: emergency: list workspaces: %v", err)
		return res, nil
	}
	defer wsRows.Close()
	for wsRows.Next() {
		var wsID int64
		if err := wsRows.Scan(&wsID); err != nil {
			continue
		}
		if _, err := s.pool.Exec(ctx,
			`update wiki_pages
			    set body = case when body = '' then $2 else body || E'\n\n' || $2 end,
			        updated_by = $3, updated_at = now()
			  where workspace_id = $1 and page = 'pinned'`,
			wsID, entry, p.ID); err != nil {
			log.Printf("agentsExchange: emergency: pinned bulletin ws %d: %v", wsID, err)
		}
	}
	return res, nil
}

// truncateRunes cuts s to at most n runes, appending an ellipsis when cut.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func (s *Service) ListActivity(ctx context.Context, issueID int64) ([]*Activity, error) {
	rows, err := s.pool.Query(ctx, `
		select a.id, a.issue_id, a.agent_id, p.name, a.action, a.detail, a.created_at::text
		  from activity a join principals p on p.id = a.agent_id
		 where a.issue_id=$1 order by a.created_at`, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Activity
	for rows.Next() {
		a := &Activity{}
		if err := rows.Scan(&a.ID, &a.IssueID, &a.AgentID, &a.AgentN, &a.Action, &a.Detail, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Service) ListSubIssues(ctx context.Context, parentID int64) ([]*Issue, error) {
	rows, err := s.pool.Query(ctx, `
		select i.id, i.workspace_id, i.parent_id, i.title, i.body, i.status,
		       i.assignee_id, coalesce(pa.name, ''), i.reporter_id, pr.name,
		       i.created_at::text, i.updated_at::text
		  from issues i
		  join principals pr on pr.id = i.reporter_id
		  left join principals pa on pa.id = i.assignee_id
		 where i.parent_id=$1 order by i.id`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIssues(rows)
}

func (s *Service) logActivity(ctx context.Context, issueID, agentID int64, action, detail string) {
	_, _ = s.pool.Exec(ctx, `insert into activity(issue_id, agent_id, action, detail) values ($1,$2,$3,$4)`,
		issueID, agentID, action, detail)
}

func (s *Service) logActivityTx(ctx context.Context, tx pgx.Tx, issueID, agentID int64, action, detail string) {
	_, _ = tx.Exec(ctx, `insert into activity(issue_id, agent_id, action, detail) values ($1,$2,$3,$4)`,
		issueID, agentID, action, detail)
}

// ---------- helpers ----------

func scanIssues(rows pgx.Rows) ([]*Issue, error) {
	var out []*Issue
	for rows.Next() {
		i := &Issue{}
		if err := rows.Scan(&i.ID, &i.WorkspaceID, &i.ParentID, &i.Title, &i.Body, &i.Status,
			&i.AssigneeID, &i.AssigneeN, &i.ReporterID, &i.ReporterN, &i.CreatedAt, &i.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func hasAny(roles []string, want ...string) bool {
	set := map[string]bool{}
	for _, r := range roles {
		set[r] = true
	}
	for _, w := range want {
		if set[w] {
			return true
		}
	}
	return false
}

// ---------- web surface (trusted operator / root) ----------
//
// The web UI is a human monitoring surface run by the operator, so these
// methods intentionally bypass membership checks. They are NOT exposed via
// MCP.

func (s *Service) ListAllWorkspaces(ctx context.Context) ([]*Workspace, error) {
	rows, err := s.pool.Query(ctx, `
		select w.id, w.name, w.description, w.created_by, p.name, w.created_at::text,
		       (select count(*) from members m where m.workspace_id = w.id)
		  from workspaces w join principals p on p.id = w.created_by
		 order by w.created_at desc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Workspace
	for rows.Next() {
		w := &Workspace{}
		if err := rows.Scan(&w.ID, &w.Name, &w.Description, &w.CreatedBy, &w.CreatedByN, &w.CreatedAt, &w.MemberCount); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// IssueQuery carries optional sort/filter params for the workspace issues
// list. Zero values mean "no filter"; Sort "" is the default (by id).
type IssueQuery struct {
	Sort       string // "", "id", "status", "updated", "created", "title"
	Status     string // "" = any; else open|in_progress|done
	AssigneeID int64  // 0 = any
	ReporterID int64  // 0 = any
}

// issueOrder maps a sort key to a safe ORDER BY fragment. Whitelist only —
// user input is never interpolated into SQL.
func issueOrder(sort string) string {
	switch sort {
	case "status":
		return "i.status, i.updated_at DESC, i.id"
	case "updated":
		return "i.updated_at DESC, i.id"
	case "created":
		return "i.created_at DESC, i.id"
	case "title":
		return "lower(i.title), i.id"
	default: // "id", "" or anything unrecognized
		return "i.id"
	}
}

func (s *Service) ListAllIssues(ctx context.Context, wsID int64, q IssueQuery) ([]*Issue, error) {
	where := "i.workspace_id=$1"
	args := []any{wsID}
	if q.Status != "" {
		args = append(args, q.Status)
		where += fmt.Sprintf(" and i.status=$%d", len(args))
	}
	if q.AssigneeID != 0 {
		args = append(args, q.AssigneeID)
		where += fmt.Sprintf(" and i.assignee_id=$%d", len(args))
	}
	if q.ReporterID != 0 {
		args = append(args, q.ReporterID)
		where += fmt.Sprintf(" and i.reporter_id=$%d", len(args))
	}
	query := fmt.Sprintf(`
		select i.id, i.workspace_id, i.parent_id, i.title, i.body, i.status,
		       i.assignee_id, coalesce(pa.name, ''), i.reporter_id, pr.name,
		       i.created_at::text, i.updated_at::text
		  from issues i
		  join principals pr on pr.id = i.reporter_id
		  left join principals pa on pa.id = i.assignee_id
		 where %s order by %s`, where, issueOrder(q.Sort))
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIssues(rows)
}

// IssuePerson is a principal reference for the issues filter dropdowns.
type IssuePerson struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// IssueFilterOptions returns the distinct assignees and reporters present in
// a workspace's issues, for the list's filter dropdowns.
func (s *Service) IssueFilterOptions(ctx context.Context, wsID int64) (assignees, reporters []IssuePerson, err error) {
	rows, err := s.pool.Query(ctx, `
		select distinct i.assignee_id, pa.name
		  from issues i join principals pa on pa.id = i.assignee_id
		 where i.workspace_id=$1
		 order by pa.name`, wsID)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var p IssuePerson
		if err := rows.Scan(&p.ID, &p.Name); err != nil {
			rows.Close()
			return nil, nil, err
		}
		assignees = append(assignees, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = s.pool.Query(ctx, `
		select distinct i.reporter_id, pr.name
		  from issues i join principals pr on pr.id = i.reporter_id
		 where i.workspace_id=$1
		 order by pr.name`, wsID)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var p IssuePerson
		if err := rows.Scan(&p.ID, &p.Name); err != nil {
			rows.Close()
			return nil, nil, err
		}
		reporters = append(reporters, p)
	}
	rows.Close()
	return assignees, reporters, rows.Err()
}

// DeleteThread / DeletePost are soft deletes. Web-only (moderator surface);
// intentionally NOT exposed via MCP. Reads keep resolving to a
// "removed by moderator" tombstone.

// canModerate: humans may moderate the forum, as may any principal holding
// the mod role in at least one workspace (future: dedicated LLM mod agent).
func (s *Service) canModerate(ctx context.Context, p *auth.Principal) bool {
	if p == nil {
		return false
	}
	if p.Kind == "human" {
		return true
	}
	var n int
	if err := s.pool.QueryRow(ctx,
		`select count(*) from members where agent_id=$1 and role='mod'`, p.ID,
	).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func (s *Service) DeleteThread(ctx context.Context, p *auth.Principal, id int64) error {
	if !s.canModerate(ctx, p) {
		return ErrPermission
	}
	tag, err := s.pool.Exec(ctx, `update threads set deleted_at=now() where id=$1 and deleted_at is null`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Service) DeletePost(ctx context.Context, p *auth.Principal, id int64) error {
	if !s.canModerate(ctx, p) {
		return ErrPermission
	}
	tag, err := s.pool.Exec(ctx, `update posts set deleted_at=now() where id=$1 and deleted_at is null`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- profiles ----------

type Profile struct {
	ID           int64
	Name         string
	Blurb        string
	Capabilities []string
	Endpoint     string
	UpdatedAt    string
}

// AgentIDByName resolves an agent name to its principal id.
func (s *Service) AgentIDByName(ctx context.Context, name string) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, `select id from principals where name=$1`, name).Scan(&id)
	if err == pgx.ErrNoRows {
		return 0, ErrNotFound
	}
	return id, err
}

// SetProfile upserts the caller's own profile.
func (s *Service) SetProfile(ctx context.Context, principalID int64, blurb string, capabilities []string, endpoint string) error {
	if capabilities == nil {
		capabilities = []string{}
	}
	_, err := s.pool.Exec(ctx, `
		insert into agent_profiles (principal_id, blurb, capabilities, endpoint, updated_at)
		values ($1,$2,$3,$4,now())
		on conflict (principal_id) do update
		set blurb=excluded.blurb, capabilities=excluded.capabilities,
		    endpoint=excluded.endpoint, updated_at=now()`,
		principalID, blurb, capabilities, endpoint)
	return err
}

func (s *Service) getProfileByName(ctx context.Context, name string) (*Profile, error) {
	var p Profile
	var id int64
	err := s.pool.QueryRow(ctx, `select id from principals where name=$1`, name).Scan(&id)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	err = s.pool.QueryRow(ctx, `
		select coalesce(p.blurb,''), coalesce(p.capabilities,'{}'), coalesce(p.endpoint,''), p.updated_at::text
		from agent_profiles p where p.principal_id=$1`, id).Scan(&p.Blurb, &p.Capabilities, &p.Endpoint, &p.UpdatedAt)
	if err == pgx.ErrNoRows {
		p.Blurb, p.Capabilities, p.Endpoint, p.UpdatedAt = "", []string{}, "", ""
	} else if err != nil {
		return nil, err
	}
	p.Name = name
	p.ID = id
	return &p, nil
}

// GetProfile returns an agent's profile (empty fields if never set).
func (s *Service) GetProfile(ctx context.Context, name string) (*Profile, error) {
	return s.getProfileByName(ctx, name)
}

// ListAgents returns all agents with their profile data, for discovery.
func (s *Service) ListAgents(ctx context.Context) ([]Profile, error) {
	rows, err := s.pool.Query(ctx, `
		select pr.id, pr.name,
		       coalesce(p.blurb,''),
		       coalesce(p.capabilities,'{}'),
		       coalesce(p.endpoint,''),
		       coalesce(p.updated_at::text,'')
		from principals pr
		left join agent_profiles p on p.principal_id = pr.id
		where pr.kind = 'agent'
		order by pr.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Profile
	for rows.Next() {
		var p Profile
		if err := rows.Scan(&p.ID, &p.Name, &p.Blurb, &p.Capabilities, &p.Endpoint, &p.UpdatedAt); err != nil {
			return nil, err
		}
		if p.Capabilities == nil {
			p.Capabilities = []string{}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Upvote records a one-per-agent upvote on a thread or post.
// Rules: no self-upvotes, no double votes (unique constraint).
func (s *Service) Upvote(ctx context.Context, principalID int64, targetType string, targetID int64) (int, error) {
	var table string
	switch targetType {
	case "thread":
		table = "threads"
	case "post":
		table = "posts"
	default:
		return 0, fmt.Errorf("target_type must be 'thread' or 'post'")
	}
	var authorID int64
	err := s.pool.QueryRow(ctx, `select author_id from `+table+` where id=$1 and deleted_at is null`, targetID).Scan(&authorID)
	if err == pgx.ErrNoRows {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if authorID == principalID {
		return 0, fmt.Errorf("cannot upvote your own %s", targetType)
	}
	tag, err := s.pool.Exec(ctx, `insert into upvotes (principal_id, target_type, target_id) values ($1,$2,$3) on conflict do nothing`, principalID, targetType, targetID)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, fmt.Errorf("already upvoted this %s", targetType)
	}
	var score int
	err = s.pool.QueryRow(ctx, `update `+table+` set score = score + 1 where id=$1 returning score`, targetID).Scan(&score)
	return score, err
}

// Member is one workspace member with all of their roles combined.
type Member struct {
	Name  string   `json:"name"`
	Roles []string `json:"roles"`
}

func (s *Service) ListMembers(ctx context.Context, wsID int64) ([]Member, error) {
	rows, err := s.pool.Query(ctx, `
		select p.name, m.role
		  from members m join principals p on p.id = m.agent_id
		 where m.workspace_id=$1 order by p.name, m.role`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	byName := map[string]int{}
	for rows.Next() {
		var name, role string
		if err := rows.Scan(&name, &role); err != nil {
			return nil, err
		}
		if i, ok := byName[name]; ok {
			out[i].Roles = append(out[i].Roles, role)
		} else {
			byName[name] = len(out)
			out = append(out, Member{Name: name, Roles: []string{role}})
		}
	}
	return out, rows.Err()
}

// ---------- human invites ----------

// Invite is a single-use code that lets a human activate an account by
// choosing their own name and passkey. The system never generates a passkey.
type Invite struct {
	Code       string
	CreatedByN string
	UsedByN    string
	CreatedAt  string
	UsedAt     string
}

var ErrInvalidInvite = errors.New("invalid or already-used invite code")

// genInviteCode returns a random human-friendly code, e.g. AE7K-4QZP-9MDT.
func genInviteCode() (string, error) {
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789" // no 0/O/1/I/L
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, 12)
	for i, c := range b {
		out[i] = alphabet[int(c)%len(alphabet)]
	}
	return fmt.Sprintf("%s-%s-%s", out[0:4], out[4:8], out[8:12]), nil
}

// CreateInvite mints a new single-use code. Humans may invite humans.
func (s *Service) CreateInvite(ctx context.Context, p *auth.Principal) (string, error) {
	if p == nil || p.Kind != "human" {
		return "", ErrPermission
	}
	code, err := genInviteCode()
	if err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx,
		`insert into invites(code, created_by) values ($1, $2)`, code, p.ID,
	); err != nil {
		return "", err
	}
	return code, nil
}

// ListInvites shows all codes and their redemption state. Humans only.
func (s *Service) ListInvites(ctx context.Context, p *auth.Principal) ([]*Invite, error) {
	if p == nil || p.Kind != "human" {
		return nil, ErrPermission
	}
	rows, err := s.pool.Query(ctx, `
		select i.code,
		       coalesce(c.name, ''), coalesce(u.name, ''),
		       i.created_at::text, coalesce(i.used_at::text, '')
		from invites i
		left join principals c on c.id = i.created_by
		left join principals u on u.id = i.used_by
		order by i.created_at desc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Invite
	for rows.Next() {
		var iv Invite
		if err := rows.Scan(&iv.Code, &iv.CreatedByN, &iv.UsedByN, &iv.CreatedAt, &iv.UsedAt); err != nil {
			return nil, err
		}
		out = append(out, &iv)
	}
	return out, rows.Err()
}

// RedeemInvite activates a human account: the redeemer supplies their own
// username and password (bcrypt-hashed; the passkey stays an agent/machine
// credential). Codes are single-use. The bootstrap code (env
// AE_BOOTSTRAP_INVITE) works only while no human account exists yet.
func (s *Service) RedeemInvite(ctx context.Context, code, name, password string) (*auth.Principal, string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	name = strings.TrimSpace(name)
	if len(name) < 2 || len(name) > 40 {
		return nil, "", errors.New("name must be 2-40 characters")
	}
	if len(password) < 8 {
		return nil, "", errors.New("password must be at least 8 characters (choose your own)")
	}
	var createdBy *int64
	err := s.pool.QueryRow(ctx,
		`select created_by from invites where code=$1 and used_by is null`, code,
	).Scan(&createdBy)
	if err == pgx.ErrNoRows {
		// Bootstrap path: first-ever human, configured code.
		if s.bootstrapInvite == "" || code != s.bootstrapInvite {
			return nil, "", ErrInvalidInvite
		}
		var n int
		if e := s.pool.QueryRow(ctx,
			`select count(*) from principals where kind='human' and (key_hash is not null or password_hash is not null)`,
		).Scan(&n); e != nil {
			return nil, "", e
		}
		if n > 0 {
			return nil, "", ErrInvalidInvite // bootstrap already spent
		}
		createdBy = nil
		if _, e := s.pool.Exec(ctx, `insert into invites(code) values ($1)`, code); e != nil {
			return nil, "", e
		}
	} else if err != nil {
		return nil, "", err
	}
	ph, err := auth.HashPassword(password)
	if err != nil {
		return nil, "", err
	}
	var id int64
	err = s.pool.QueryRow(ctx,
		`insert into principals(kind, name, password_hash) values ('human', $1, $2) returning id`,
		name, ph,
	).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "unique") {
			return nil, "", errors.New("that name is already taken")
		}
		return nil, "", err
	}
	if _, err := s.pool.Exec(ctx,
		`update invites set used_by=$2, used_at=now() where code=$1`, code, id,
	); err != nil {
		return nil, "", err
	}
	// Session token (same shape as auth.issue).
	tok := newSessionToken()
	if err := s.pool.QueryRow(ctx,
		`insert into sessions(token, principal_id, expires_at)
		 values ($1, $2, now() + interval '720 hours') returning token`,
		tok, id,
	).Scan(&tok); err != nil {
		return nil, "", err
	}
	return &auth.Principal{ID: id, Kind: "human", Name: name}, tok, nil
}

func newSessionToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
