-- name: UpdateCrawlJobFailed :one
-- params: error_category, error_message, job_id
update crawl_job
set
    status = 'failed',
    finished_at = now(),
    error_category = $1::text,
    error_message = $2::text
where id = $3 and status in ('pending', 'running')
returning
    started_at,
    finished_at::timestamptz as finished_at;
