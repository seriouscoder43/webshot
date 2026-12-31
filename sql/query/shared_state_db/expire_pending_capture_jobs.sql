-- name: ExpirePendingCaptureJobs :execrows
-- params: error_message
-- Use the same key as lock_capture_attempt. A busy scheduler will recheck
-- the deadline before starting its Pod. Expire the job on the next pass.
with due as materialized (
    select id from crawl_job
    where status = 'pending' and deadline <= now()
    for update skip locked
)

update crawl_job j
set
    status = 'failed',
    finished_at = now(),
    error_category = 'crawler_failed',
    error_message = $1::text
from due
where j.id = due.id and pg_try_advisory_xact_lock(hashtextextended(due.id::text, 735492));
