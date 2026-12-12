-- 005_root
-- The human root principal (logged in with AE_ROOT_KEY) needs a real row so
-- its content (threads, workspaces, issues) satisfies FKs.
insert into principals (kind, name)
values ('human', 'root')
on conflict (name) do nothing;
