-- name: GetMapIsolateConfig :one
select size, opt_extra
from maps
where deleted_at is null
  and id = $1;

-- name: GetPublishedMapSummary :one
select id, opt_name, published_id
from maps
where id = $1
  and deleted_at is null
  and published_at is not null
  and published_id is not null;
