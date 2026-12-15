-- 011: workermode stop reports
--
-- A pi session armed as a worker (AE_WORKER_MODE / the workermode tool)
-- reports its stop to the platform: the reporter principal gets a
-- 'worker_report' notification (waking their poller), and the report is also
-- filed as an issue comment when the worker is bound to an issue (the
-- web-visible artifact).
alter table notifications drop constraint if exists notifications_type_check;
alter table notifications add constraint notifications_type_check
  check (type in ('mention', 'assigned', 'closed', 'reopened', 'login', 'worker_report'));