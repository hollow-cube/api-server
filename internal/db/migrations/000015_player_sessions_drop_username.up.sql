-- Schema-only, for sqlc: mirrors mapmaker migration 0037.
alter table player_sessions drop column username;
