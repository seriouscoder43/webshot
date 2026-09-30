alter table crawl_job add column traceparent text not null default '';
create table capture_attempt (
    job_id uuid primary key references crawl_job (id),
    token text not null unique,
    deadline timestamptz not null,
    pod_uid text,
    gateway_id text,
    terminated boolean not null default false,
    revoked boolean not null default false,
    reserved boolean not null default true,
    result bytea,
    downloaded bigint not null default 0,
    created_at timestamptz not null default now()
);
create index capture_attempt_reserved_idx on capture_attempt (reserved) where reserved;
