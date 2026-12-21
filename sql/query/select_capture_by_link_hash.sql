-- $1: normalized link including the query
-- $2: content_sha256 (sha256 bytes, 32 bytes)
select
    id,
    created_at
from capture
where
    hashtextextended(link, 0) = hashtextextended($1, 0)
    and link = $1 and content_sha256 = $2
order by created_at desc, id asc
limit 1
