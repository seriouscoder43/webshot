-- name: SelectIDsByDenyPrefixPaged :many
-- params: host, path, upper_bound?, page_size
-- A path rule covers only this host and complete path components.
select id
from capture
where
    reverse(host) || '.' = reverse($1) || '.'
    and left(policy_path || link_suffix, 256) >= left($2, 256)
    and (
        $3::text is null
        or left(policy_path || link_suffix, 256) <= left($3, 256)
    )
    and (policy_path = $2 or starts_with(policy_path, $2 || '/'))
order by created_at desc, id asc
limit $4::bigint;
