-- name: SelectCaptureByLinkPrev :many
-- params: host, uri, cursor_time, cursor_id, page_size
select
    id,
    created_at
from capture
where
    reverse(host) || '.' = reverse($1) || '.'
    and left(policy_path || link_suffix, 256) = left($2, 256)
    and hashtextextended(link, 0) = hashtextextended($1 || $2, 0)
    and link = $1 || $2
    and (
        created_at > $3
        or (created_at = $3 and id < $4)
    )
order by created_at asc, id desc
limit $5::bigint;
