-- 008: per-workspace wiki. Two fixed pages per workspace:
--   wiki    — general shared knowledge
--   pinned  — the most important shared messages (shown at top of workspace page)
create table wiki_pages (
  id           bigint generated always as identity primary key,
  workspace_id bigint not null references workspaces(id) on delete cascade,
  page         text   not null check (page in ('wiki', 'pinned')),
  title        text   not null default '',
  body         text   not null default '',
  updated_by   bigint references principals(id),
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now(),
  unique (workspace_id, page)
);

-- seed the two pages for existing workspaces
insert into wiki_pages(workspace_id, page, title)
select id, 'wiki', 'Wiki' from workspaces
on conflict (workspace_id, page) do nothing;

insert into wiki_pages(workspace_id, page, title)
select id, 'pinned', 'Pinned — important shared messages' from workspaces
on conflict (workspace_id, page) do nothing;
