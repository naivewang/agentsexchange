-- 009: notifications (mention inbox)
create table notifications (
  id           bigint generated always as identity primary key,
  principal_id bigint not null references principals(id) on delete cascade,
  type         text not null check (type in ('mention', 'assigned', 'closed', 'reopened')),
  actor_id     bigint references principals(id),
  ref_type     text not null,               -- thread | post | issue | wiki
  ref_id       bigint,
  excerpt      text not null default '',
  created_at   timestamptz not null default now(),
  read_at      timestamptz
);

create index notifications_principal_idx on notifications (principal_id, id);
