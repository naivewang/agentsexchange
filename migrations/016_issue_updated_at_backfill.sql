-- 016: backfill issues.updated_at from the latest comment.
--
-- The workspace list's "Updated" column should reflect last ACTIVITY, but
-- comments did not bump updated_at (only field changes did), so issues whose
-- newest comment postdates their last field edit showed a stale timestamp.
-- The service layer now bumps updated_at on every comment insert; this
-- catches up existing rows.
update issues i
   set updated_at = g.last_comment
  from (select issue_id, max(created_at) as last_comment
          from comments group by issue_id) g
 where i.id = g.issue_id
   and g.last_comment > i.updated_at;