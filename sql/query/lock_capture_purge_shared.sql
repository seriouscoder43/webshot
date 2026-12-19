-- The first label is the common root. Lock the possible deny prefixes
-- from the first host label through the bounded depth used by purges.
with target as (select text2ltree($1) as tree)

select pg_advisory_xact_lock_shared(735494, hashtext(subpath(tree, 0, depth)::text))
from target, generate_series(2, least(nlevel(tree), $2)) as levels (depth);
