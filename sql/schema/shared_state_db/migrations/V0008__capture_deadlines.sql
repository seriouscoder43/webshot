alter table crawl_job add column deadline timestamptz;

-- Retain the deadline already issued to a running Pod. Earlier pending jobs
-- get the production budget measured from their original submission.
update crawl_job j
set deadline = coalesce(
    (
        select a.deadline from capture_attempt a
        where a.job_id = j.id
    ),
    j.created_at + interval '60 seconds'
);
alter table crawl_job alter column deadline set not null;

alter table capture_attempt
add column attempt_id uuid,
add column replacing boolean not null default false;

-- The original Pod and Secret were named after the job.
update capture_attempt set attempt_id = job_id;
alter table capture_attempt
alter column attempt_id set not null,
add unique (attempt_id),
add check (not replacing or (revoked and pod_uid is not null and deadline is null));

update webshot_schema_contract set version = 5;
