-- name: SelectPendingCaptureJob :one
select j.id from crawl_job j
where
    j.status = 'pending'
    and j.deadline > now()
    and not exists (
        select 1 from capture_attempt a
        join crawl_job pending on pending.id = a.job_id
        where a.reserved and pending.status = 'pending'
    )
order by j.created_at, j.id
limit 1 for update of j;
