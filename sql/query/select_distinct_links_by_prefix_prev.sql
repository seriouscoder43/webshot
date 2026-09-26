select link
from capture
where link >= $1 and ($2::text is null or link < $2) and link < $3
group by link
order by link desc
limit $4
