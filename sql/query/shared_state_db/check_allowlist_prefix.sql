-- name: CheckAllowlistPrefix :one
-- params: keys, prefix
-- An ancestor key can end in the middle of a component at the index cutoff.
-- Check each candidate against the full prefix.
select exists(
    select 1 from host_allowlist
    where
        (
            prefix_key = any($1::text[])
            or (
                length($2::text) > 256 and length(prefix_key) > 256
                and left(prefix_key, 256) = left($2, 256)
            )
        )
        and (
            prefix_key = $2
            or starts_with($2, prefix_key || '/')
            or (strpos(prefix_key, '/') = 0 and starts_with($2, prefix_key || '.'))
        )
);
