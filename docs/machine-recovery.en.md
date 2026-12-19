# Moving and recovering a controller

A machine backup carries the panel, permissions, scheduled tasks and previous room backups. **Create and verify a backup for each room before creating the machine backup.** Exporting the machine never stops the game, forces a save or copies live save directories. Each room can return to its latest included backup. A panel with no room backups can still be exported.

## Prepare on the original host

1. Configure the backup destination and recovery passphrase in backup management. Prefer independent storage and keep the passphrase separately. Use 12 to 128 UTF-8 bytes without leading or trailing whitespace, line breaks or NUL characters. Resetting the panel password cannot recover a lost passphrase.
2. Create a machine backup. Wait for the destination copy to be read back and verified. Record its filename and panel version. Test an extraction in a separate directory. Avoid changing credentials, moving storage or deleting backups during export.
3. Save deployment environment variables, remote Agent identity and configuration files, custom Mods and installers separately. Exports omit environment overrides, external services, remote node files, live saves, the game installation and installed Mods.

Wait for imports, backups, restores, room transfers, Mod updates and related restarts to finish. If the original panel shows an unfinished room or Mod operation, follow its recovery instructions before exporting. This prevents the replacement controller from continuing unfinished operations on startup.

Sign in again with the original administrator account on the new machine. The package excludes the current export job, waiting replication jobs, browser sessions and temporary import files and records. The source continues processing its queue. Completed and failed copy records remain in the backup. Queued emails and webhooks are marked canceled in the snapshot to prevent duplicate delivery.

The backup volume temporarily holds a private SQLite snapshot, including committed changes in the write-ahead log. Space is needed for both the snapshot and the encrypted file. The temporary snapshot is removed after encryption. Only verified legacy ZIPs and distributed backups registered in the database are included. Export and restore check the panel configuration, database, world inventories and file checksums. Inconsistent room or world records, missing required keys and damaged files stop the operation. Unregistered files, caches and prior machine exports are excluded.

## Extract offline on the new host

Use the matching panel release. Copy the machine `.age` file to local storage. Put the single-line passphrase in a private file with mode `0600` or `0400`. The parent directory must exist and the output directory must be new. The following paths are examples.

```sh
dst-admin restore-machine \
  -input /mnt/recovery/machine.age \
  -output /mnt/recovery/restored \
  -password-file /mnt/private/recovery-password
```

A password manager can supply the passphrase over a pipe with `-password-file -`. Keep secrets out of command arguments. For Docker deployments use an isolated temporary container with `/usr/local/bin/dst-admin` as its entrypoint. Mount the backup, passphrase file and scratch directory only. Leave live panel volumes unmounted.

The command validates the passphrase, encrypted stream, database and backup inventory in a private staging directory. It publishes the output only after successful verification. A wrong password, truncation, verification failure or existing destination stops the command. It never starts services, connects to the game, overwrites a directory or runs scheduled tasks. Restrict access to the extracted keys and player data. Remove unneeded copies after migration.

## Check before switching over

| Extracted files | Destination or use |
| --- | --- |
| `manifest.json` | Panel version, creation time, inventory and checksums |
| `control/app.conf` | Original configuration. Review paths and environment overrides |
| `control/go-dont.db` | Accounts, permissions, rooms, schedules and records |
| `control/ai`, `control/notifications`, `control/steam-auth` | Local keys and login profiles where present. Keep alongside the config file |
| `backups/` | Configured backup directory. Preserve hidden `.vault/key`, room ZIPs and all manifests and parts under `sets/` |
| `backups/.dst-admin-fleet/` | Local managed member identity and operation state, if present. Place under `[fleet] STATE_PATH` |

1. Stop the old controller before enabling the replacement to avoid competing writers or duplicate scheduled operations. Check paths, ownership and file permissions. Use fresh data directories and retain the old installation for rollback. Never mix stale `-wal` or `-shm` files with this database. Point `[database] PATH` at the restored database. The `DST_ADMIN_DATABASE_PATH` environment variable takes precedence when set. If the panel asks for a first administrator despite an existing account, stop it and check the database path and `TABLE_PREFIX`.
2. Check network configuration, management scope and automation before starting the new panel. Isolate external connections during checks if necessary. Verify game installations and remote nodes, then open **Backups → Offsite backups** and choose the machine recovery list to import each room. The list works without any existing rooms or a configured storage destination. Continue the search if prompted. The panel checks older backup sets in batches of up to eight. Import legacy standalone ZIP files from `backups/<room directory>/` through the save import wizard. Recheck room bindings, Mods and ports if importing into a new room.
3. Verify Master, Caves, game day, cluster credentials, schedules and notifications before reopening access. Offline extraction does not contact external providers. Check offsite storage, notification and AI service access. Steam credentials are tied to the resolved SteamCMD executable path. Changing that path or relying on the original host's login cache may require a fresh sign-in. See the [startup guide](startup-guide.en.md).
