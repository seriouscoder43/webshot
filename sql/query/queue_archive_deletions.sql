-- Delete capture metadata and queue the capture UUIDs for WACZ deletion in one commit.
with removed as (
    delete from capture
    where id = any($1::uuid[])
    returning id
)

insert into archive_deletion (id, traceparent)
select
    id,
    $2
from removed;
