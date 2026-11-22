create type map_size as enum ('normal', 'large', 'massive', 'colossal', 'unlimited');
alter table maps
    add column name       text     not null default '',
    add column size_class map_size not null default 'normal',
    add column extra      jsonb;
