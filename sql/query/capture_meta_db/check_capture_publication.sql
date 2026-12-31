-- name: CheckCapturePublication :one
-- params: link, content_sha256, replay_url, id
select
    created_at,
    (
        link = $1::text and content_sha256 = $2
        and replay_url = $3
    )::boolean as matches
from capture
where id = $4;
