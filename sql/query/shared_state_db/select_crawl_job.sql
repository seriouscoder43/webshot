-- name: SelectCrawlJob :one
select
    id,
    link,
    status,
    error_category,
    error_message,
    created_at,
    deadline,
    started_at,
    finished_at,
    result_created_at,
    result_capture_id
from crawl_job
where id = $1;
