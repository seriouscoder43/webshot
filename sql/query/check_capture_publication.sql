select
    created_at,
    link = $2 and content_sha256 = $3 and replay_url = $4
from capture
where id = $1;
