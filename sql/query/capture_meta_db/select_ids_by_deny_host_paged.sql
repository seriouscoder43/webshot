-- name: SelectIDsByDenyHostPaged :many
-- params: host, page_size
-- In C collation '/' immediately follows '.'. The final dot includes
-- subdomains and excludes siblings such as badexample.com.
select id
from capture
where
    reverse(host) || '.' >= reverse($1) || '.'
    and reverse(host) || '.' < reverse($1) || '/'
order by created_at desc, id asc
limit $2::bigint;
