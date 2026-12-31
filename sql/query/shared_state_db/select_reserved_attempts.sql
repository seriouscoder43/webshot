-- name: SelectReservedAttempts :many
select
    a.job_id,
    a.attempt_id,
    j.status,
    a.deadline,
    coalesce(a.pod_uid, '') as pod_uid,
    a.creation_requested,
    a.replacing,
    (a.result is not null)::boolean as has_result
from capture_attempt a join crawl_job j on j.id = a.job_id
where a.reserved
order by j.created_at, a.job_id;
