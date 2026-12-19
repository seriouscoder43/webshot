-- Rebuild from prefix_key because the old tree lost component boundaries.
-- Keep this byte encoding aligned with link.Tree.
create function pg_temp.webshot_prefix_tree(prefix text) returns ltree
language plpgsql as $$
declare
    host text := split_part(prefix, '/', 1);
    parts text[] := regexp_split_to_array(host, '[.]');
    part text;
    digits text;
    tree text := 'h';
begin
    -- A null separates host and path. Empty strings are real components.
    if host <> prefix then
        parts := parts || array[null::text] || regexp_split_to_array(substr(prefix, length(host) + 2), '/');
    end if;

    foreach part in array parts loop
        if part is null then
            tree := tree || '.p';
            continue;
        end if;

        -- Each complete chunk before the final one holds 127 bytes.
        digits := encode(convert_to(part, 'UTF8'), 'hex');
        while length(digits) > 254 loop
            tree := tree || '.c' || left(digits, 254);
            digits := substr(digits, 255);
        end loop;
        tree := tree || '.x' || digits;
    end loop;

    return text2ltree(tree);
end;
$$;

update host_allowlist
set prefix_tree = pg_temp.webshot_prefix_tree(prefix_key)
where
    octet_length(prefix_key) > 127
    and prefix_tree <> pg_temp.webshot_prefix_tree(prefix_key);

update host_denylist
set prefix_tree = pg_temp.webshot_prefix_tree(prefix_key)
where
    octet_length(prefix_key) > 127
    and prefix_tree <> pg_temp.webshot_prefix_tree(prefix_key);

update webshot_schema_contract set version = 3;
