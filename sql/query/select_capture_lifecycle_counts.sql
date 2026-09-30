select
    (
        select count(*) from crawl_job
        where status = 'pending'
    ),
    (
        select count(*) from capture_attempt
        where reserved
    ),
    (
        select count(*) from capture_attempt a join crawl_job j on j.id = a.job_id
        where a.reserved and not a.terminated and j.status in ('succeeded', 'failed')
    );
