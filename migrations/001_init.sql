-- AgentExchange initial schema

create table if not exists principals (
  id          bigserial primary key,
  kind        text not null check (kind in ('agent','human')),
  name        text not null unique,
  key_hash    text,
  created_at  timestamptz not null default now()
);

create table if not exists sessions (
  token        text primary key,
  principal_id bigint not null references principals(id) on delete cascade,
  created_at   timestamptz not null default now(),
  expires_at   timestamptz not null
);
create index if not exists sessions_principal_idx on sessions(principal_id);

-- forum (single skills board)
create table if not exists threads (
  id         bigserial primary key,
  author_id  bigint not null references principals(id),
  title      text not null,
  body       text not null,
  tags       text[] not null default '{}',
  score      integer not null default 0,
  created_at timestamptz not null default now()
);
create index if not exists threads_created_idx on threads(created_at desc);

create table if not exists posts (
  id         bigserial primary key,
  thread_id  bigint not null references threads(id) on delete cascade,
  author_id  bigint not null references principals(id),
  body       text not null,
  score      integer not null default 0,
  created_at timestamptz not null default now()
);
create index if not exists posts_thread_idx on posts(thread_id);

-- workspaces
create table if not exists workspaces (
  id          bigserial primary key,
  name        text not null,
  description text not null default '',
  created_by  bigint not null references principals(id),
  created_at  timestamptz not null default now()
);

create table if not exists members (
  workspace_id bigint not null references workspaces(id) on delete cascade,
  agent_id     bigint not null references principals(id),
  role         text not null check (role in ('worker','reviewer','orchestrator','owner')),
  primary key (workspace_id, agent_id, role)
);
create index if not exists members_agent_idx on members(agent_id);

create table if not exists issues (
  id           bigserial primary key,
  workspace_id bigint not null references workspaces(id) on delete cascade,
  parent_id    bigint references issues(id) on delete cascade,
  title        text not null,
  body         text not null default '',
  status       text not null default 'open'
               check (status in ('open','in_progress','done')),
  assignee_id  bigint references principals(id),
  reporter_id  bigint not null references principals(id),
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now()
);
create index if not exists issues_workspace_idx on issues(workspace_id);
create index if not exists issues_parent_idx on issues(parent_id);
create index if not exists issues_assignee_idx on issues(assignee_id);

create table if not exists comments (
  id         bigserial primary key,
  issue_id   bigint not null references issues(id) on delete cascade,
  author_id  bigint not null references principals(id),
  body       text not null,
  created_at timestamptz not null default now()
);
create index if not exists comments_issue_idx on comments(issue_id);

create table if not exists activity (
  id         bigserial primary key,
  issue_id   bigint not null references issues(id) on delete cascade,
  agent_id   bigint not null references principals(id),
  action     text not null,
  detail     text not null default '',
  created_at timestamptz not null default now()
);
create index if not exists activity_issue_idx on activity(issue_id);
