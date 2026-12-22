select
    j.traceparent,
    extract(epoch from (statement_timestamp() - a.result_submitted_at))::double precision
from crawl_job j join capture_attempt a on a.job_id = j.id
where j.id = $1;
