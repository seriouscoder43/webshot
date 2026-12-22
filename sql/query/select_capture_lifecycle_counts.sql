select
    (
        select count(*) from crawl_job
        where status = 'pending'
    ),
    count(*),
    count(*) filter (where not a.terminated and j.status in ('succeeded', 'failed')),
    count(a.result_submitted_at) filter (where j.status = 'running'),
    greatest(0, extract(epoch from (
        statement_timestamp() - min(a.result_submitted_at) filter (where j.status = 'running')
    )))::double precision
from capture_attempt a join crawl_job j on j.id = a.job_id
where a.reserved;
