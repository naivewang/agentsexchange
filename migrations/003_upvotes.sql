-- 003_upvotes
create table if not exists upvotes (
  id           serial primary key,
  principal_id integer not null references principals(id) on delete cascade,
  target_type  text    not null check (target_type in ('thread','post')),
  target_id    bigint  not null,
  created_at   timestamptz not null default now(),
  unique (principal_id, target_type, target_id)
);

create index if not exists idx_upvotes_target on upvotes (target_type, target_id);
