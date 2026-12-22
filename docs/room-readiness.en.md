# Room checks and invitations

[简体中文](room-readiness.md)

## When friends cannot find or join a room

Select the room on the dashboard and open **Room check**. You can also start a check in room diagnostics, room settings and the setup wizard. After a save import, the shortcut appears when the panel can identify the destination room.

Checks run on demand. They read the assigned machines, room settings, mod records and recent logs, and try to compare the installed game with the official release. They never start or stop worlds, change settings, download mods or send commands to the game. Run the check again after making corrections.

| Finding | What to do |
| --- | --- |
| Missing or outdated game server | Review the installed game and schedule installation or an update. |
| Token configured, registration unverified | Check the primary world's log for a successful registration during this start. |
| Room missing from search | Review offline mode, LAN access and Steam group restrictions. Search using the in-game name. |
| Joining times out | Check the game UDP port, router forwarding, host firewall and cloud security group. Keep the panel management port private. |
| Surface works but caves disconnect | Check the connection between worlds and the cave log. Verify the applied route and port mapping if worlds run on different machines. |
| Missing mod files or dependencies | Open the room's mods or [game and mod analysis](mod-diagnostics.en.md). |

The port check detects duplicate settings on one machine within this room and known startup failures. Other processes, firewall rules and public routing still require verification. A check covers up to 16 worlds. Offline machines, older Agents and rotated logs can leave findings unverified.

## Verify a join

In the room check, create a verification code. Send the instructions privately to a friend using a separate network. Ask them to join and send just the code in public game chat. Run the check again within ten minutes. Only the current code in recent player chat counts. Whispers and announcements are ignored.

Rooms with up to 16 worlds can have one active code each. Checking again clears an old code if another tab replaced it. Issuing another code, restarting the panel or reaching the expiry invalidates it. Missing chat evidence leaves the result unverified. Confirm the network with your friend. Receipt in game cannot establish where the player connected from or guarantee access for other players.

## Share an invitation

Open **Invite friends** on the dashboard. Add an announcement, rules or maintenance plans, then create a link. The default lifetime is seven days. Other choices are one hour, one day and 30 days. Edits can keep the original expiry. Replacing or revoking a link invalidates it immediately for subsequent requests. Deleting the room also invalidates the link. Create a fresh link after creating, importing, cloning or recovering a room under a reused directory name. Replacing the save of an existing room retains its link. Revoke links before manually swapping same-name directories or changing the save root. The panel may not detect these changes. Anyone who already viewed the card can keep a copy.

Anyone with the link can see the public card without signing in. Keep passwords, tokens and personal details out of shared text. Visitors see the room name, password requirement, status and verified player count, day and season when available. The primary world supplies the name, player limit and password requirement. Missing settings and uncertain counts remain unknown. The card excludes identities, chat logs, passwords and administration controls.

Direct connection details are off by default. To share them, enter the game address and port your friends can reach. A private address only works for people with access to that network. Copy the entire invitation including its URL fragment from a reachable HTTPS panel address. Web access alone cannot establish that the separate game port is reachable.

## Deployment and permissions

After joining a central controller, create invitations and run friend tests from that controller. The original panel can still display and revoke its own existing links.

A reverse proxy must serve `/share`, its static assets and `POST /api/v2/public/room-share`. Keep login and management IP restrictions on other API routes. Avoid logging request bodies. With trusted proxies configured, the limit is 60 requests per client IP and 600 total per minute. State can be reused for up to 15 seconds. Every visit validates the link.

The first invitation creates `room-shares/link.key` under the panel configuration directory. Restrict access to the service account. Keep it with the database in a secure backup. Losing this file invalidates previously issued invitations.

See [OpenAPI](openapi-v2.yaml). An AI with panel management access to a room can call the read-only `api_checkRoomReadiness` using `path.roomId` from the room list. Results exclude codes and links. Creating a verification code and viewing or changing private share settings require a panel session. The visitor API is excluded from MCP.
