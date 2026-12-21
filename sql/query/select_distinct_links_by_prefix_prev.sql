-- Include ties on the indexed URI and break them with the complete link.
select link
from capture
where
    reverse(host) || '.' = reverse($1) || '.'
    and left(policy_path || link_suffix, 256) >= left($2, 256)
    and ($3::text is null or left(policy_path || link_suffix, 256) <= left($3, 256))
    and starts_with(link, $1 || $2)
    and left(policy_path || link_suffix, 256) <= substr($4, length($1) + 1, 256)
    and link < $4
group by left(policy_path || link_suffix, 256), link
order by left(policy_path || link_suffix, 256) desc, link desc
limit $5
