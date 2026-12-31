-- name: SelectCaptureByLinkFirst :many
-- params: host, uri, page_size
select
    id,
    created_at
from capture
where
    reverse(host) || '.' = reverse($1) || '.'
    and left(policy_path || link_suffix, 256) = left($2, 256)
    and hashtextextended(link, 0) = hashtextextended($1 || $2, 0)
    and link = $1 || $2
order by created_at desc, id asc
limit $3::bigint;
