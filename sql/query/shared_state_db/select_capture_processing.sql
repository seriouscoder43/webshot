-- name: SelectCaptureProcessing :one
-- params: job_id
select
    j.traceparent,
    a.result_submitted_at,
    statement_timestamp()::timestamptz as processing_at
from crawl_job j join capture_attempt a on a.job_id = j.id
where j.id = $1;
