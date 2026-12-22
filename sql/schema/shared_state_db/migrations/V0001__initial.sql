create table webshot_schema_contract (
    singleton boolean primary key default true check (singleton),
    version integer not null
);

insert into webshot_schema_contract (version) values (1);

create table host_denylist (
    prefix_key text collate "C" not null,
    created_at timestamptz not null default now(),
    reason text not null,
    id uuid primary key default gen_random_uuid(),
    constraint host_denylist_prefix_excl exclude using hash (prefix_key with =)
);

create index host_denylist_created_at_idx on host_denylist (created_at desc);
create index host_denylist_long_prefix_idx
on host_denylist (left(prefix_key, 256)) where length(prefix_key) > 256;

create table host_allowlist (
    prefix_key text collate "C" not null,
    created_at timestamptz not null default now(),
    reason text not null,
    id uuid primary key default gen_random_uuid(),
    constraint host_allowlist_prefix_excl exclude using hash (prefix_key with =)
);

create index host_allowlist_created_at_idx on host_allowlist (created_at desc);
create index host_allowlist_long_prefix_idx
on host_allowlist (left(prefix_key, 256)) where length(prefix_key) > 256;

create table purge_request (
    id uuid primary key,
    traceparent text not null,
    ready_at timestamptz not null default now(),
    denylist_id uuid not null unique references host_denylist (id)
);

create index purge_request_ready_idx on purge_request (ready_at, id);

create table crawl_job (
    id uuid primary key,
    link text collate "C" not null,
    status text not null
    check (status in ('pending', 'running', 'succeeded', 'failed')),
    error_category text
    check (
        error_category is null or error_category in (
            'size_limit',
            'crawler_failed',
            's3_upload_failed',
            'db_insert_failed',
            'internal_server_error'
        )
    ),
    error_message text,
    created_at timestamptz not null default now(),
    started_at timestamptz,
    finished_at timestamptz,
    result_created_at timestamptz,
    result_capture_id uuid,
    traceparent text not null default '',
    deadline timestamptz not null,
    constraint crawl_job_succeeded_result
    check (
        status <> 'succeeded' or (result_created_at is not null and result_capture_id is not null)
    )
);

create index crawl_job_status_created_idx on crawl_job (status, created_at asc, id);
create index crawl_job_link_created_idx
on crawl_job (hashtextextended(link, 0), created_at desc, id desc);

create table capture_attempt (
    job_id uuid primary key references crawl_job (id),
    token text not null unique,
    deadline timestamptz,
    pod_uid text,
    gateway_id text,
    terminated boolean not null default false,
    revoked boolean not null default false,
    reserved boolean not null default true,
    result bytea,
    result_submitted_at timestamptz,
    downloaded bigint not null default 0,
    created_at timestamptz not null default now(),
    creation_requested boolean not null default false,
    attempt_id uuid not null unique,
    replacing boolean not null default false,
    check ((result is null) = (result_submitted_at is null)),
    check (not replacing or (revoked and pod_uid is not null and deadline is null))
);

create index capture_attempt_reserved_idx on capture_attempt (reserved) where reserved;
