---
title: Migration from Dendrite
description: Upgrade an existing Dendrite installation to Zendrite
---

Zendrite is a fork of [Dendrite](https://github.com/element-hq/dendrite).
Follow these steps to move an existing Dendrite installation to Zendrite.

## Back up first

Stop Dendrite cleanly, then back up everything listed in [Backups](/administration/backups/).
Zendrite changes the database on first startup, and Dendrite may not start on it afterwards.
To go back to Dendrite, you need to restore the backup.

## Binary name

The binary is now `zendrite` instead of `dendrite`.
Update systemd unit files, scripts, and process managers that use the old name.

## Config file

The default config file is now `zendrite.yaml` instead of `dendrite.yaml`.
If Zendrite can't find `zendrite.yaml`, it falls back to `dendrite.yaml` and logs a warning.
You can also pass the path explicitly:

```sh
zendrite --config dendrite.yaml
```

Rename the file to `zendrite.yaml` to silence the warning.

The sample config file is now `zendrite-sample.yaml`.

If Zendrite reports `missing config key "relay_api.database.connection_string"`, your config sets a database per component and predates the relay API.
Add a database for it, for example with SQLite:

```yaml
relay_api:
  database:
    connection_string: file:dendrite_relayapi.db
```

## Admin API endpoints

All admin API endpoints moved from the `/_dendrite/` prefix to `/_zendrite/`.
Update scripts, monitoring, and tools that call them.

For example:

- `/_dendrite/admin/evacuateRoom/{roomID}` → `/_zendrite/admin/evacuateRoom/{roomID}`
- `/_dendrite/admin/registrationTokens` → `/_zendrite/admin/registrationTokens`

## JetStream topic prefix

The default JetStream `topic_prefix` is now `Zendrite` instead of `Dendrite`.
Keep the old prefix, so that Zendrite continues to use the existing streams:

```yaml
global:
  jetstream:
    topic_prefix: Dendrite
```

Configs based on the Dendrite sample already set it.

With a new prefix, Zendrite ignores the old streams.
Messages that Dendrite had accepted but not finished processing, for example because it crashed, then never reach clients.

## Docker

The Docker image changed its paths and no longer runs as root:

- Container user: `root` → `1000:1000`
- Config volume: `/etc/dendrite` → `/etc/zendrite`
- Binary path: `/usr/bin/dendrite` → `/usr/bin/zendrite`

Dendrite's files belong to `root`, so Zendrite can't read them without one of these changes.

### Keep the existing setup

Keep the volumes and the config as they are, and run Zendrite as `root` in the old config directory:

```yaml
services:
  zendrite:
    image: pats22/zendrite:latest
    user: '0:0'
    working_dir: /etc/dendrite
```

### Run without root

1. Stop the container, and change the owner of the config, media, JetStream, and search index files to `1000:1000`.
2. Mount the config at `/etc/zendrite` instead of `/etc/dendrite`.
3. Replace `/etc/dendrite` with `/etc/zendrite` in the config, for example in `global.private_key`.
4. Log to standard output, because user `1000` can't create the log directory that generated Dendrite configs use:

   ```yaml
   logging:
     - type: std
       level: info
   ```

## Environment variables

`DENDRITE_TRACE_HTTP` is now `ZENDRITE_TRACE_HTTP`.
Zendrite still accepts the old name for backwards compatibility.

## Database

Put the database user, password, and database name you used for Dendrite into `zendrite.yaml`.
Zendrite migrates the database schema on first startup.
It renames the internal `dendrite_version` column in the `db_migrations` table to `zendrite_version`, with no manual steps.

## Automatic purging of empty rooms

Zendrite purges a room once no local user has a non-forgotten membership row.
The `room_server.auto_purge_empty_rooms` setting controls this and defaults to `on_all_forgotten`.

On the first restart after the upgrade, Zendrite purges every room where each local user has left and forgotten it, or never had a membership row.

- To review these rooms before the restart, call [`GET /_zendrite/admin/emptyRooms`](/administration/adminapi/#get-_zendriteadminemptyrooms).
- To opt out, set `room_server.auto_purge_empty_rooms: never` (or the legacy `false`) in your config.

See [Purge empty rooms automatically](/administration/auto-purge-empty-rooms/) for details, including the more aggressive `on_empty` mode.
