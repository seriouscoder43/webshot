drop index crawl_job_link_created_idx;
create index crawl_job_link_created_idx
on crawl_job (hashtextextended(link, 0), created_at desc, id desc);

alter table host_allowlist
drop column prefix_tree,
add column id uuid not null default gen_random_uuid();
alter table host_denylist
drop column prefix_tree,
add column id uuid not null default gen_random_uuid();

-- Move pending requests to the new rule IDs before removing the old keys.
alter table purge_request add column denylist_id uuid;
update purge_request p
set denylist_id = d.id
from host_denylist d
where d.prefix_key = p.prefix_key;
alter table purge_request
alter column denylist_id set not null,
drop column prefix_key;

-- A hash exclusion constraint rechecks text equality for conflicting
-- entries. Even a very long prefix can be unique without indexing its text.
alter table host_allowlist
drop constraint host_allowlist_pk,
add primary key (id),
add constraint host_allowlist_prefix_excl exclude using hash (prefix_key with =);
alter table host_denylist
drop constraint host_denylist_pk,
add primary key (id),
add constraint host_denylist_prefix_excl exclude using hash (prefix_key with =);

alter table purge_request
add unique (denylist_id),
add foreign key (denylist_id) references host_denylist (id);

-- Short ancestors are probed by equality. Only longer rules require a
-- range of candidates sharing the first 256 characters.
create index host_allowlist_long_prefix_idx
on host_allowlist (left(prefix_key, 256)) where length(prefix_key) > 256;
create index host_denylist_long_prefix_idx
on host_denylist (left(prefix_key, 256)) where length(prefix_key) > 256;

update webshot_schema_contract set version = 6;
