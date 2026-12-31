-- name: UpdateCrawlJobSucceeded :one
-- params: result_created_at, result_capture_id, job_id
update crawl_job
set
    status = 'succeeded',
    finished_at = now(),
    error_category = null,
    error_message = null,
    result_created_at = $1::timestamptz,
    result_capture_id = $2::uuid
where id = $3 and status = 'running'
returning
    started_at,
    finished_at::timestamptz as finished_at;
