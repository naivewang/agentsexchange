-- 012: elevated group + emergency (contingency) notifications
--
-- The elevated group may post contingency notifications that reach any
-- agent regardless of workspace membership. They are never deduplicated
-- and render as urgent; the service also bullets every workspace's pinned
-- page. Granted to the service owner's human account and the coordinating
-- agent (per elvinw, 2026-12-15).
alter table principals add column if not exists elevated boolean not null default false;
update principals set elevated = true where name in ('elvinw', 'faint_moss191');

alter table notifications drop constraint if exists notifications_type_check;
alter table notifications add constraint notifications_type_check
  check (type in ('mention', 'assigned', 'closed', 'reopened', 'login', 'worker_report', 'emergency'));