-- The username is player_data's; player_sessions.username is no longer written.

-- name: ListPlayerSessions :many
select s.player_id,
       s.created_at,
       s.proxy_id,
       s.server_id,
       s.hidden,
       pd.username,
       s.skin_texture,
       s.skin_signature,
       s.p_type,
       s.p_state,
       s.p_instance_id,
       s.p_map_id,
       s.p_start_time,
       s.last_seen,
       s.protocol_version
from player_sessions s
         join player_data pd on pd.id = s.player_id;

-- name: GetPlayerSession :one
select s.player_id,
       s.created_at,
       s.proxy_id,
       s.server_id,
       s.hidden,
       pd.username,
       s.skin_texture,
       s.skin_signature,
       s.p_type,
       s.p_state,
       s.p_instance_id,
       s.p_map_id,
       s.p_start_time,
       s.last_seen,
       s.protocol_version
from player_sessions s
         join player_data pd on pd.id = s.player_id
where s.player_id = $1;

-- name: UpsertPlayerSession :one
with s as (
    insert into player_sessions (player_id, proxy_id, server_id, hidden, skin_texture, skin_signature,
                                 protocol_version,
                                 p_type, p_state, p_instance_id, p_map_id, p_start_time)
        values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
        on conflict (player_id) do update
            set proxy_id = excluded.proxy_id,
                server_id = excluded.server_id,
                hidden = excluded.hidden,
                skin_texture = excluded.skin_texture,
                skin_signature = excluded.skin_signature,
                protocol_version = excluded.protocol_version,
                p_type = excluded.p_type,
                p_state = excluded.p_state,
                p_instance_id = excluded.p_instance_id,
                p_map_id = excluded.p_map_id,
                p_start_time = excluded.p_start_time
        returning *)
select s.player_id,
       s.created_at,
       s.proxy_id,
       s.server_id,
       s.hidden,
       pd.username,
       s.skin_texture,
       s.skin_signature,
       s.p_type,
       s.p_state,
       s.p_instance_id,
       s.p_map_id,
       s.p_start_time,
       s.last_seen,
       s.protocol_version
from s
         join player_data pd on pd.id = s.player_id;

-- name: ListTimedOutPlayers :many
select player_id
from player_sessions
where last_seen < now() - interval '30 seconds'
  and proxy_id != 'devserver-integrated';

-- name: UpdatePlayerLastSeenByServer :exec
update player_sessions
set last_seen = now()
where server_id = $1::text
  and player_id = any (@players::uuid[]);

-- name: DeletePlayerSession :one
-- proxy_id is a fence: when set, the delete only lands if the session is still held by that proxy,
-- so a proxy the player has already left cannot delete the session they made somewhere else.
delete
from player_sessions
where player_id = $1
  and (sqlc.narg('proxy_id')::text is null or proxy_id = sqlc.narg('proxy_id')::text)
returning created_at;
