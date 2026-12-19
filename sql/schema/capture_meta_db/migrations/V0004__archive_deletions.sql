create table archive_deletion (
    id uuid primary key,
    traceparent text not null,
    ready_at timestamptz not null default now()
);

create index archive_deletion_ready_idx on archive_deletion (ready_at, id);

update webshot_schema_contract set version = 3;
