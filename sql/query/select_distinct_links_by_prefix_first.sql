select link
from capture
where link >= $1 and ($2::text is null or link < $2)
group by link
order by link asc
limit $3
