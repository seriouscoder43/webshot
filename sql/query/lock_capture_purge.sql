-- Wait for capture inserts holding the shared lock on this policy prefix.
with target as (select text2ltree($1) as tree)

select pg_advisory_xact_lock(735494, hashtext(subpath(tree, 0, least(nlevel(tree), $2))::text))
from target;
