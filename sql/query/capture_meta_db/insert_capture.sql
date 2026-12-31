-- name: InsertCapture :one
-- link_suffix includes the trailing slash and query with their separators when present.
-- replay_url is the absolute URL that ReplayWeb should open for this capture.
insert into capture (id, host, policy_path, link_suffix, content_sha256, replay_url)
values (
    $1, $2, $3, $4,
    $5, $6
)
returning id, created_at;
