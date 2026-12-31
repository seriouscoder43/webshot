-- name: SelectLatestCrawlJobByLink :one
-- params: link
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
where
    hashtextextended(link, 0) = hashtextextended($1, 0)
    and link = $1
order by created_at desc, id desc
limit 1;
