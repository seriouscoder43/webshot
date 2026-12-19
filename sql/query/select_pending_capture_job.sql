select j.id from crawl_job j
where
    j.status = 'pending'
    and j.deadline > now()
    and not exists (
        select 1 from capture_attempt a
        where a.job_id = j.id
    )
order by j.created_at, j.id
limit 10 for update of j skip locked;
