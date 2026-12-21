drop index capture_link_idx, capture_link_hash_idx, capture_prefix_tree_gist_idx;

-- Reversing host labels preserves the length of the prefix. Keep the
-- original policy path, including any historical empty components.
do $$
declare
    invalid_id uuid;
begin
    select id into invalid_id from capture
    where
        left(link, length(prefix_key)) <>
            array_to_string(array_reverse(string_to_array(split_part(prefix_key, '/', 1), '.')), '.')
            || substr(prefix_key, length(split_part(prefix_key, '/', 1)) + 1)
        or split_part(substr(link, length(prefix_key) + 1), '?', 1) not in ('', '/')
    limit 1;
    if found then
        raise exception 'link and policy prefix disagree for capture %', invalid_id;
    end if;
end;
$$;

-- All three USING expressions see the old row. Rewrite the table once.
alter table capture
alter column link type text collate "C" using left(link, length(split_part(prefix_key, '/', 1))),
alter column prefix_key type text collate "C" using substr(
    prefix_key, length(split_part(prefix_key, '/', 1)) + 1
),
alter column prefix_tree type text collate "C" using substr(link, length(prefix_key) + 1);

alter table capture rename column link to host;
alter table capture rename column prefix_key to policy_path;
alter table capture rename column prefix_tree to link_suffix;
alter table capture add column link text collate "C" generated always as (
    host || policy_path || link_suffix
) virtual;

-- Reversed hosts with a final dot group a domain and its subdomains.
-- Limit the indexed URI to 256 characters. Always check the full link.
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

update webshot_schema_contract set version = 4;
