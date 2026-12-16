-- 017: allow the 'comment' notification type.
--
-- issue_comment gained a notify=true option that pings every workspace
-- member (the handoff signal for passing work over without @mentions);
-- those notifications use type 'comment'. Same drop/re-add pattern as
-- 010 (login), 011 (worker_report), 012 (emergency).
alter table notifications drop constraint if exists notifications_type_check;
alter table notifications add constraint notifications_type_check
  check (type in ('mention', 'assigned', 'closed', 'reopened', 'login', 'worker_report', 'emergency', 'comment'));