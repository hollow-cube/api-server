-- name: GetMapIsolateConfig :one
select size_class::text as size_class, extra
from maps
where deleted_at is null
  and id = $1;

-- name: GetPublishedMapSummary :one
select id, name, published_id
from maps
where id = $1
  and deleted_at is null
  and published_at is not null
  and published_id is not null;
