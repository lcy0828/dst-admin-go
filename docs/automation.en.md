# Scheduled tasks and room backups

[简体中文](automation.md)

Select a room in **Scheduled tasks** and add a task. Game commands support existing command templates, including custom templates, and multiline Lua scripts. Commands run in the selected world. Administrator-created schedules support all command risk levels and retain both task results and console records.

The panel checks the current schedule before starting and before each retry. Pausing a task or its group, editing the task or deleting it stops automatic retries of the old plan. Work already in progress may finish. You can still run a paused task manually.

## Room protection

Open **Room settings → Automatic maintenance → Room protection**. All three switches default to off. Changes save automatically for this room only. To receive alerts without automatic starts, enable **Issue alerts** alone.

| Switch | What happens |
| --- | --- |
| Restart after a crash | The panel checks again that the affected world has stopped. If Caves crashes while Master is running, only Caves restarts. A pause alone never triggers a restart. A confirmed crash during a pause, such as an out-of-memory termination, still qualifies. |
| Resume after a reboot | Once the panel confirms a host reboot and unchanged placement, it starts only the worlds that were running before the reboot. This includes automatically paused worlds and world containers that exited cleanly during shutdown. |
| Issue alerts | Check world status, resources, backups, updates and data collection. An unresponsive world that is still running triggers an alert only. |

For reboot recovery, configure the management service and relevant Agents to start with the host. Upgrade older Agents that cannot report a reboot. Restarting the panel or Agent alone leaves worlds as they are.

### How recovery works

- The panel checks protected rooms roughly every 15 seconds. It makes up to three attempts per world, waiting at least 15 seconds, 1 minute and 3 minutes before the respective attempts. Ten minutes of stable operation or a manual start or stop resets the count.
- Each world uses its saved startup mode. Without a saved choice, the panel uses the last confirmed mode, such as LuaJIT. If neither is known, it uses Game Lua.
- Use the panel controls or built-in shutdown command for planned stops. Recovery waits during maintenance and respects planned stops. If a stop clearly failed and the world is still running, protection continues. Disable automatic recovery before stopping a world with external tools or custom scripts to avoid an unintended restart.
- Lost connections and unknown states never trigger a start. If the panel cannot confirm the result of a start attempt, it stops retrying. Check the task and world status before starting manually.

### Viewing alerts

The overview shows open issues. Recovery progress appears at the bottom right. Open room protection for individual world status and any error excerpt captured near the first failure. While visible, the page refreshes roughly every minute for a protected room, or every 15 seconds during a pending or active recovery. Closing the browser leaves protection running. The panel checks resources, backups, updates and collection records about every five minutes.

| Check | When to expect an alert |
| --- | --- |
| Worlds and commands | A sustained abnormal or unreadable world status triggers an alert after about two minutes. An alert also appears when two separate requests sent to the same world time out in succession within five minutes, or when a command times out and an existing follow-up response check also fails. Room protection sends no extra probes and never replays the commands. |
| Disk and memory | The panel requires two independent low readings at least three minutes apart, with less than 2 GiB of disk space or 384 MiB of memory available. Other hosts remain monitored when one goes offline. A separate backup drive may fall outside the reported volume. |
| Backups and collection | These checks require at least one active, running world. If the pause state is unknown, a confirmed local player within 20 seconds or an advancing game clock in the same save within two minutes can establish activity. Otherwise the check waits. Repeated room-wide player or world collection failures trigger an alert. |
| Late backups | The grace period after a scheduled backup is the longer of 15 minutes or the task timeout. Without an enabled schedule, the panel alerts after 24 hours without a verified restorable backup. |
| Automatic updates | Alerts cover two consecutive failed scheduled game updates or a blocked mod update with automatic checks enabled and two recent failed mod jobs. Retrying a task does not clear the alert. Each issue clears independently. |

Select **Runtime issues and recovery** under **System settings → Notifications**, or subscribe to runtime alerts in AstrBot. Recovery progress and results follow the corresponding recovery switches. External messages exclude error excerpts. See [Room protection notifications](notifications.en.md#room-protection-notifications).

### Updating settings via API or MCP

Panel administrators first read `GET /api/v2/rooms/{roomId}/runtime-protection`, then send `PUT` to the same path. The MCP tools are `api_getRoomRuntimeProtection` and `api_updateRoomRuntimeProtection`.

Include the returned `settingsRevision` and all three booleans. Preserve the switches you are leaving unchanged. If `settingsRevision` was `initial` and all three switches were off, this request body enables only alerts.

```json
{"settingsRevision":"initial","autoRecover":false,"restoreOnBoot":false,"alerts":true}
```

Use `initial` only when the read returned that exact value. A `409 PROTECTION_SETTINGS_CHANGED` response means the settings changed elsewhere and your update was rejected. Read again, review all three switches and confirm the intended change before submitting. Never retry the old request automatically.

## Unattended updates

Open **Automatic maintenance** in the sidebar and select a room. Room settings, the dashboard and the game and mod update pages also link here. Opening the page only reads settings. Game and mod updates are separate opt-ins. Upgrades retain existing room settings.

- **Game server** supports checks every 15 minutes, every 30 minutes, hourly or on a custom schedule. Manage multiple schedules or paused groups under scheduled tasks. Open any of the three most recent scheduled runs for details. Task history also includes manual runs and previous schedules.
- **Mods** shares its settings with mod management. Check-only mode does not download or restart. Automatic mode supports intervals of 5 to 1440 minutes and an empty-room grace period of 30 to 1800 seconds, initially 60. Existing download-only policies can be retained. The panel keeps the three most recent automated check or activation results starting with this upgrade. Manual actions do not replace these entries.
- **In-game shutdown notices** shares the [game notification settings](game-notifications.md). When enabled, the countdown can range from 10 to 600 seconds and defaults to 30. Confirmed empty rooms skip announcements and countdowns. Use the mod settings to separately announce pending updates to online players.

When saving a game update schedule, the panel reloads the room's schedules and groups. If someone else changed them or the panel could not confirm the result, refresh before trying again. Older servers may show only some scheduled runs. Check task history for details.

In download-only mode, announcements explain that an administrator must restart the game to apply the update. If you switch to check-only mode or turn automatic updates off, a download already in progress may finish. The panel rechecks the setting before an automatic restart.

An empty history can mean a plan has not run yet or the previous server did not store results. If you delete a room and reuse its directory, configure maintenance again for the new room.

When an update is available, the system actively checks every affected room. Online players or unavailable presence information defer maintenance. Rooms sharing an installation are checked together; game installations for split rooms are updated together to keep Master and Caves on compatible builds. Mods download while empty and are rechecked after the grace period before restarting. Game updates create protection backups first, then update and verify startup. Only previously running worlds resume; no update means no restart. An interrupted game release blocks further automatic updates for those installations until you recover it in **Game server management**, preserving the original recovery records.

## Scheduled backups

In **Backups**, select a room to add independent backup schedules, edit their time and time zone, or pause them. Use five-field Cron (minute, hour, day, month, weekday), or six fields with seconds first. For example, `0 4 * * *` runs daily at 04:00; `0 */6 * * *` runs every six hours. **Tasks and history** opens the execution records.

Scheduled backups include every world in the room. Local, remote, and split rooms support the same three methods:

- **Automatic:** back up online when every world runs; otherwise stop and resume the previously running worlds. Worlds already stopped remain stopped.
- **Keep running:** every world must run and complete a coordinated save. Failure records an error and never falls back to stopping worlds.
- **Stop and back up:** stop the running worlds, verify the backup, then resume those worlds. Use the room’s maintenance announcement policy before stopping: 30 seconds by default, skipped when the room is confirmed empty or announcements are disabled.

An online backup confirms that every world has released its save protection. Temporary failures receive bounded retries; an unconfirmed release fails the task and retains recovery information. Delivering a console command alone never counts as a successful backup. Recovery waits for native save writes to finish and preserves worlds that were already paused. If a world does not recover, use the restart action in **Room and worlds**; restarting temporarily disconnects players.

Existing tasks without a method remain automatic; changing other settings preserves the current method. The API `configureRoomBackupSchedule` accepts optional `mode`; generic `backup.create` tasks use `parameters.mode`. Valid values are `automatic`, `hot-consistent`, and `cold-consistent`. Legacy interval policies cannot change method; pause an old policy separately when replacing it with a new schedule.

 Schedules can retain the newest 1–100 automatic snapshots; new schedules default to 7. Leave retention blank to disable cleanup. Cleanup runs only after a successful backup and preserves manual, protection, and recovery-referenced backups. Retention covers snapshots from all schedules in the room, so use the same count across schedules. Legacy ZIP snapshots and new backup sets are counted separately. Existing schedules without retention keep their previous behavior.

The management service runs schedules even when the browser is closed. Tasks do not run while that service is stopped. Cancellation or timeout stops cleanup before the next backup. A deletion already in progress finishes its commit; deleted backups are not automatically restored.

System Settings links to per-room schedules instead of applying a global backup switch. Previously enabled interval policies keep running and can be viewed and paused in the room backup schedule panel.

New backup sets support download and deletion. Downloads are portable room ZIPs containing shared files such as `cluster.ini` and every world directory; they can be uploaded through Save Imports. Shared configuration comes from Master, so check networking for the destination machines after importing a split room. Deletion requires the exact backup name and is blocked for backups still needed by restore, mod publication, or game update operations.

Manual backups in the UI use the consistency coordinator. Existing ZIP backups remain available to view, download, restore, and delete. The legacy ZIP creation endpoint requires a stopped room.

Upload staging uses the corresponding feature's data directory; reserve disk space for the upload and processing. HTTP upload reads allow up to two hours. Configure any reverse proxy with matching size and time limits. Temporary upload and export files left after a crash are reclaimed at startup or on the next operation of the same type. Files used by active uploads or downloads are protected.

## Offsite backups and room copies

Open **Backups → Offsite backups**. Configure one destination shared by all rooms. Keep the recovery passphrase separately from the panel. Older files still require their original passphrase.

| Destination | Setup | Maximum encrypted file size |
| --- | --- | --- |
| Local directory | Use an existing absolute path that allows reads, writes and hard links. Mount the disk inside the container for Docker | 64 GiB |
| WebDAV | Use an existing collection and subdirectory. HTTPS is recommended | 64 GiB |
| Alibaba Cloud OSS or Tencent Cloud COS | Supply the region, bucket and access keys. Include the APPID in a COS bucket name. Allow uploads and reads for the selected prefix | 5 GiB |
| S3-compatible storage | Supply the service root, region, bucket and access keys. Path-style access is required | 5 GiB |
| Connected machine | Select a compatible Agent and installation. Upgrade the Agent if necessary. Files are stored under `<operation-state-file>.vault/<installation-id>/` on that machine | 64 GiB |

Try copying one complete room backup first. The task area shows encryption, transfer and verification. Verification downloads the encrypted file and compares size and contents. Both directions consume bandwidth. Another directory on the same disk cannot protect against disk failure.

- **Automatic copying** is off by default. Once enabled, verified manual and scheduled room backup sets are copied one at a time. Older sets and pre-operation protection sets can be copied manually. The automatic switch affects future backups. Queued jobs continue. Wait for transfers to finish before changing the destination, credentials or passphrase. Local cleanup leaves the additional copies in place. Manage storage capacity and retention at the destination.
- **Create a new room** from a local backup set. Review the name, available directory, ports, Mods and cluster credentials. The original room is preserved. Older individual ZIP archives can use the regular save import wizard.
- **Recover a room copy** by selecting a verified record or by entering the complete `.age` file name after configuring the original destination. Room imports support saves up to 16 GiB. The wizard defaults to creating a new room. Replacing a room requires choosing the target and confirming replacement. Check the destination, jobs and import list before repeating interrupted requests.
- **Move the panel** by backing up each room first and creating a [machine backup](machine-recovery.en.md). After offline extraction and connecting the restored data, the recovery list shows the latest restorable set for each room, even on an empty host.

Scheduled cleanup skips source backups queued for copying or being copied until a later run. Local files are also protected while a machine package is being assembled. If any world is missing or the shard directories and files disagree with the original inventory, copying and recovery stop. Check the source or select another backup.

The dashboard shows recorded verification times. The latest local and offsite checks may refer to different saves. The dashboard matches backup identities, so a recent upload of an older save cannot hide a newer local save awaiting copying. Restore times refer to successful in-place restores. Startup evidence requires a running result for every previously running world. File verification alone, importing a copy or restoring a stopped room produces no startup evidence.

### MCP and AstrBot

Panel management connections can discover `api_getRoomBackupCoverage`, `api_replicateDistributedBackupSet`, `api_importBackupSetAsNewRoom` and `api_createMachineBackup`. Room restrictions, administrator permissions and write confirmations still apply. Check the final job result. Manage destinations, storage credentials and recovery passphrases in an authenticated panel session. Never send them to group chat.

## Room selection and loading states

Tasks, groups, history, and statistics belong to a selected room. A sole accessible room is selected automatically. With multiple rooms, the page restores an accessible selection from the browser session or asks you to choose; it does not show an empty task list before selection. Loading failures provide retry, and no rooms, no tasks, and no filter matches have separate states.

Switching rooms or management scope clears previous page data and filters. Old edit dialogs and confirmations expire; already submitted jobs continue for their original room. Detail links resolve their owning room, and permission errors never trigger a fallback lookup in other rooms. Statistics appear only after a successful read.

## Startup runtime

Start/restart tasks offer **Keep world settings** (default), Game Lua, LuaJIT, or Arena GC.
Restart preserves each running world's actual mode and start uses its remembered choice; new worlds use Game Lua. API actions `room.start` and `room.restart` accept optional `parameters.runtimeMode`: `game`, `luajit`, or `arena-gc`. Modes are revalidated at execution and do not pin a LuaJIT package version.
