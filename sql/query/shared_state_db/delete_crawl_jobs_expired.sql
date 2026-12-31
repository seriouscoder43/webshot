-- name: DeleteCrawlJobsExpired :exec
-- params: cutoff
with expired as (
    delete from capture_attempt
    where
        not reserved and job_id in
        (
            select id from crawl_job
            where status in ('succeeded', 'failed') and crawl_job.created_at < $1
        )
)

delete from crawl_job
where
    status in ('succeeded', 'failed') and crawl_job.created_at < $1
    and not exists (
        select 1 from capture_attempt
        where job_id = crawl_job.id and reserved
    );
