-- name: SelectCaptureByLinkHash :one
-- params: link, content_sha256
-- Match the normalized link including the query and the 32-byte content hash.
select
    id,
    created_at
from capture
where
    hashtextextended(link, 0) = hashtextextended($1, 0)
    and link = $1 and content_sha256 = $2
order by created_at desc, id asc
limit 1;
