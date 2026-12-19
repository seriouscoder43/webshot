create table purge_request (
    id uuid primary key,
    prefix_key text collate "C" not null unique references host_denylist (prefix_key),
    traceparent text not null,
    ready_at timestamptz not null default now()
);

create index purge_request_ready_idx on purge_request (ready_at, id);

update webshot_schema_contract set version = 4;
