-- 007_mod
-- New "mod" role: strict subset of owner.
--   gets: orchestrator powers + close any issue + forum delete (via service)
--   never gets: membership management (invite/assign roles) — owner only,
--   so a mod can never promote itself or grant owner.
alter table members drop constraint members_role_check;
alter table members add constraint members_role_check
  check (role in ('worker','reviewer','orchestrator','mod','owner'));
