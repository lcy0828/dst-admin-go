# Members and permissions

[中文](team-permissions.md)

Give each helper a separate account. The existing administrator becomes the owner and keeps the same password and rooms.

## Assign rooms

1. As the owner, open **Members and permissions** in the sidebar and add a member.
2. Set a username and initial password. Select up to 64 rooms. The same permissions apply to all selected rooms.
3. Choose a role and adjust its checkboxes. For a helper who only needs to revive players, choose Viewer and add the revive permission.
4. Members use the regular sign-in page. In **My rooms** they can switch rooms, use authorized controls and change their own password.

When rooms share a name, check the save directory shown next to it before granting access.

| Role | Initial permissions |
| --- | --- |
| Owner | The original administrator manages the panel. Members cannot transfer or delete this account |
| Viewer | View rooms, worlds and players |
| Moderator | Viewer permissions plus chat, saving worlds, reviving and kicking players |
| Room administrator | All 15 room permissions below |

Roles supply initial selections. The saved checkboxes determine access. Upgrades do not automatically grant new actions. Room and world access is required. Removing player access also removes inventory and player actions. Grant chat and inventory access only when needed.

| Area | Available permissions |
| --- | --- |
| View | Rooms and worlds, players, chat, inventories, readiness checks |
| Room operations | Start, stop, restart, save, back up without stopping |
| Players | Revive, kick, ban and unban, give items, toggle god and creative modes |

Members use the existing startup settings. They cannot override capacity checks, force an immediate stop or switch runtime versions. A failed hot backup never falls back to stopping the room. Members cannot view full access lists, run free-form commands, reset or delete rooms, restore backups, manage machines or change system settings. Centrally managed nodes retain their existing local read-only restrictions.

## Change or revoke access

- Saving changes, resetting a password, disabling or removing a member invalidates their sessions. Submitted tasks may continue. Deleting an account preserves rooms, saves and existing operation records.
- If another person edited the account, refresh and review their changes. You can revoke existing access while a room is busy. New room assignments and reactivation may need to wait for other work to finish.
- When the panel deletes a room or confirms its removal, it removes the corresponding grants. Members who lose their last room are disabled until reassigned and re-enabled. Role keys that lose their last room are revoked. Revoke grants before replacing a save manually under the same directory name. The panel cannot identify every external replacement.
- A machine restore brings back members and grants from the backup and invalidates previous sessions. Review accounts, keys and room assignments before reopening access.

Older Agents still support managing the rooms they report. If a save is removed outside the panel, automatic cleanup waits for all participating machines to upgrade and complete a full scan. Revoke grants directly if access must end immediately.

## Limit MCP and AstrBot access

In the AI assistant's connection settings, create a key, choose its profile and rooms, and enable the additional room permissions. Members and keys use the same permissions. They are managed independently. Disabling a member does not revoke separately issued keys.

- Only operations allowed by the profile, selected rooms and saved grants are available. A game-read key cannot restart a room even with the room administrator preset. Chat, readiness checks and hot backups require the panel management profile and the corresponding grants.
- For private AstrBot connections, use a companion plugin with room role support (v0.4.11 or later). Group roles further restrict the available actions. Check the group with `/dst 权限`. Role keys support only mutually available fixed capabilities. They exclude general workbench delegation, arbitrary commands and full event broadcasts.
- Existing keys keep their previous scope. To narrow one, create a new key, switch and verify the client, then revoke the old one. Older servers cannot use member accounts or role keys. Upgrade the frontend and backend together.
- Only an interactive owner can manage members or review the history. See [MCP discovery](mcp-tool-discovery.en.md) and the [AstrBot guide](astrbot-companion.md).

Only the owner can administer [player self-service](player-self-service.en.md), revoke player links and review whitelist requests. The private plugin connection handles verification and personal queries. Role keys cannot use this transport.

## Review operations

Open **Members and permissions → Operation history**. Filter by room, account or key, and source. Records cover successful sign-ins, administrative actions, selected sensitive reads such as inventory access, and denied requests after authentication. Ordinary status polling is omitted.

Submitted means the panel accepted a task. Check back for completion, partial completion or failure. Reused responses are marked separately. Members can follow their own tasks while they still have the required permissions. The final outcome may be unavailable after the underlying records expire.

The local history holds roughly 10,000 recent entries. It records the account or key at the time, the room, action, request ID and associated task. It omits request bodies, passwords, secret keys and chat contents. Shared bot credentials may identify only the connection. Give each bot its own named key.
