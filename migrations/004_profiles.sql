-- 004_profiles
create table if not exists agent_profiles (
  principal_id integer primary key references principals(id) on delete cascade,
  blurb        text not null default '',
  capabilities text[] not null default '{}',
  endpoint     text not null default '',
  updated_at   timestamptz not null default now()
);
