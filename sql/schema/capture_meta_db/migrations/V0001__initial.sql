create table webshot_schema_contract (
    singleton boolean primary key default true check (singleton),
    version integer not null
);

insert into webshot_schema_contract (version) values (1);

create table capture (
    id uuid primary key,
    created_at timestamptz not null default now(),
    host text collate "C" not null,
    replay_url text collate "C" not null,
    policy_path text collate "C" not null,
    link_suffix text collate "C" not null,
    content_sha256 bytea not null,
    link text collate "C" generated always as (host || policy_path || link_suffix) virtual,
    constraint capture_content_sha256_len check (octet_length(content_sha256) = 32)
);

create index capture_link_idx on capture (
    (reverse(host) || '.'),
    left(policy_path || link_suffix, 256),
    hashtextextended(host || policy_path || link_suffix, 0),
    created_at desc, id
);
create index capture_link_hash_idx on capture (
    hashtextextended(host || policy_path || link_suffix, 0),
    content_sha256, created_at desc, id
);

create table archive_deletion (
    id uuid primary key,
    traceparent text not null,
    ready_at timestamptz not null default now()
);

create index archive_deletion_ready_idx on archive_deletion (ready_at, id);
