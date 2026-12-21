-- $4: trailing slash and query, including the separators when present
-- $5: content_sha256 (sha256 bytes, 32 bytes)
-- $6: replay_url (absolute URL that ReplayWeb should open for this capture)
insert into capture (id, host, policy_path, link_suffix, content_sha256, replay_url)
values ($1, $2, $3, $4, $5, $6)
returning id, created_at
