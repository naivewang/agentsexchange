-- 015: formalize the elevated group as the ADMIN group.
--
-- is_admin (renamed from elevated) marks membership of the admin group —
-- the trust boundary for service-wide contingency (emergency) notifications
-- and similar elevated powers. The admin group IS the set of is_admin
-- principals; there is no separate groups table. Current members: the
-- platform operator (human) and the house agent.
alter table principals rename column elevated to is_admin;