-- 010: single-session enforcement (one account = one live session)
--
-- last_login_ip pins an account to the client IP of its last login so a
-- copied passkey cannot be reused from another machine. Loopback is
-- normalized to the host's own IP at the app layer (same machine, any
-- interface). Escape hatch: AE_LOGIN_ANY_IP=1.
alter table principals add column if not exists last_login_ip text;

-- new notification type: 'login' (account is told when a session is
-- replaced, so a passkey takeover is visible to the owner)
alter table notifications drop constraint if exists notifications_type_check;
alter table notifications add constraint notifications_type_check
  check (type in ('mention', 'assigned', 'closed', 'reopened', 'login'));
