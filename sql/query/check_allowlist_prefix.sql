-- $2 contains bounded ancestor keys. A match at the cutoff can be in
-- the middle of a component, so verify all candidates against $1.
select exists(
    select 1 from host_allowlist
    where
        (
            prefix_key = any($2::text[])
            or (
                length($1::text) > 256 and length(prefix_key) > 256
                and left(prefix_key, 256) = left($1, 256)
            )
        )
        and (
            prefix_key = $1
            or starts_with($1, prefix_key || '/')
            or (strpos(prefix_key, '/') = 0 and starts_with($1, prefix_key || '.'))
        )
)
