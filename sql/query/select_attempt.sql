select
    a.attempt_id,
    j.status,
    j.deadline,
    j.link,
    a.token,
    a.deadline,
    coalesce(a.pod_uid, ''),
    a.revoked,
    a.reserved,
    case when $2::boolean then a.result end as result,
    a.downloaded,
    a.terminated,
    a.creation_requested,
    a.replacing
from capture_attempt a join crawl_job j on j.id = a.job_id
where a.job_id = $1;
