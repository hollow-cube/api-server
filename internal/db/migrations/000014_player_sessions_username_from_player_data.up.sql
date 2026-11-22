-- Schema-only, for sqlc: player_data lives in playerdb, but session reads take the username from it.
create table if not exists player_data
(
    id       uuid not null primary key,
    username text not null
);

alter table player_sessions
    add constraint player_sessions_player_id_fkey foreign key (player_id) references player_data (id) on delete cascade;
