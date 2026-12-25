# QQ player self-service

[中文](player-self-service.md)

Players send commands in an authorized QQ group. The bot sends verification codes and personal results by direct message. Players can view their own profile, inventory, deaths and activity, request whitelist access and subscribe to alerts without using a language model.

## Owner setup

1. Update the controlling panel and install version 0.4.12 or later of the official AstrBot companion plugin. Use the `aiocqhttp` QQ adapter with direct messaging enabled. For centralized deployments, use the controller.
2. Enable integration in **AI assistant → Connection settings**. No model is required. Create a dedicated panel management key for all rooms with no additional role restrictions. Enter the panel homepage or MCP URL and key in the private plugin connection. This key has full management access. Keep it out of group messages and public model tools.
3. A group administrator sends `/dst 启用本群`. Check group access and room selection with `/dst 设置`. Make sure AstrBot allows this group.
4. As the owner, open **Player management → Player self-service**, choose a room, enable the feature and save. It starts off. On first activation the option to limit regular members to their own player details is selected. The plugin normally picks up changes on its next request after about 15 seconds.
5. Send `/dst 玩家自助` in the group for help. Prefix the command with a room name when needed, as in `/dst Demo 绑定游戏`. Mentioning the bot also works. Commands use the literal Chinese phrases below.

## Check the bot connection

1. Open **Player management → Player self-service**, choose a room and expand **Bot connection check**. Check integration access, the availability of an unrestricted panel management key and player activity recording. Leave the room filter empty and role restrictions off for the dedicated private key.
2. With companion v0.4.13 or later, an **AstrBot administrator** sends `/dst 接入检查` in an enabled QQ group. Check up to eight rooms at once or use an exact room name or alias, such as `/dst 接入检查 Demo`. Use `/dst 配置预览` to view the group result without reporting it.
3. After the bot confirms receipt, refresh the page. Review access for regular members, room broadcasts, maintenance notifications and game chat relay. Reporting requires a compatible panel and the unrestricted private connection. Older panels and scoped connections retain their existing features.

The most recent group check replaces the previous one for that room. Results are visible for up to 24 hours. Check again after a panel restart or key replacement. An existing key alone does not establish that a bot is online.

The last broadcast and private self-service receipts cover the reporting group over the 24 hours before the check. They can refer to another room or player. Platform acceptance does not prove delivery or read status. Restarting the plugin clears its private receipt history. The check never calls a model, sends test messages, retries messages or grants permissions. Reports omit group, account and player identifiers, verification codes and message content.

## Verify and query an account

1. Send `/dst 绑定游戏` in the group and check your private messages.
2. Within five minutes, use your own character in the selected room to send the exact code in public game chat. **Only send a code that you personally requested.** Other players can see it. The game and panel chat logs may retain it. The companion filters verification codes from chat broadcasts.
3. Return to the original group and send `/dst 确认绑定`. Verification uses the game account behind the public message. Whispers, announcements, nicknames and typed IDs cannot establish account ownership. Request a new code if multiple players used the same code, the controller restarted, the room settings changed or the code expired.

| Group command | Purpose |
| --- | --- |
| `/dst 绑定状态`, `/dst 取消绑定` | Check status or cancel a pending verification |
| `/dst 我的档案`, `/dst 我的背包` | View the latest profile or inventory. Saved inventories work offline when available. If multiple saves match, follow the private prompt within 90 seconds. For example, `/dst 我的背包 2` picks the second save |
| `/dst 我的死亡记录`, `/dst 我最近两天做了什么` | Death history or activity. The default period is 7 days, the range is 1 to 30 days and results include up to 20 recent events, excluding position samples |
| `/dst 解绑游戏`, `/dst 确认解绑` | Request unlinking and confirm within 90 seconds. Pending requests are declined. Existing game whitelist entries remain |

For link confirmation, unlink confirmation and inventory selection, you can follow the prompt without naming a room if only one room is waiting for that reply. If several rooms are waiting, include the room name or alias, for example `/dst 二服 确认解绑` or `/dst 一服 我的背包 2`. Use `/dst 取消` to clear pending unlink and inventory selections in this group. Use `/dst 取消绑定` to invalidate a verification code.

Personal reads still require the relevant group permissions. Missing data or gaps do not imply inactivity. Check [activity collection](player-activity.en.md) before relying on historical data.

## Whitelist applications

Linked players can send `/dst 申请白名单`. If the whitelist prevents a first visit, send `/dst 申请白名单 KU_EXAMPLE Joining friends` with your game ID and an optional reason of up to 160 characters. **The request itself is visible to the group.** Leave out private information.

The owner reviews applications under **Player self-service**. Check manually typed IDs before approving. Approval adds the ID to the room whitelist, preserves existing administrators and blocked players, and cannot override a ban. Approval does not verify identity or unlock personal data.

For an uncertain publication, check the access lists and use the matching verification action. Verification only reads the current state. It does not add or remove players. An incomplete cross-machine check cannot confirm success. Players can check the outcome with `/dst 白名单进度`. A room supports up to 512 links and 100 open requests, plus the latest 100 completed decisions.

## Direct alerts

Enable group broadcasts and room maintenance with `/dst 播报 开` and `/dst 通知 房间维护 开`. Linked players can send `/dst 订阅开服提醒` for startup alerts or `/dst 订阅维护提醒` for maintenance. Check subscriptions with `/dst 我的订阅`. Cancel with `/dst 取消开服提醒` or `/dst 取消维护提醒`.

The plugin reuses the [room event feed](robot-event-notifications.md). Successful restarts can match both subscriptions and are sent once per event. Maintenance also covers reported stops and world changes. Earlier events are not replayed. Each room in a group supports 16 subscribers, with 128 subscriptions per plugin instance. The bot checks membership and the current link before delivery. Alerts are best effort and stop when group notifications are disabled or the link is no longer valid.

Subscribe again after switching panels. The first subscription change clears the bot's old panel subscriptions for this group. When the plugin is full, a new subscription can replace the oldest entry from a previous panel. Rotating the key for the same panel preserves subscriptions.

## Scope and compatibility

- Links are specific to a room, platform, bot and user. Authorized groups sharing the same bot and room can use the same link. Linking grants no management privileges.
- With the privacy option enabled, regular group members retain a basic online roster. The companion's shortcuts and AI gateway restrict personal details, inventories and activity. Independent MCP clients, panel members, administrators and group event broadcasts keep their own permissions. Review them separately.
- Older panels, role keys and regular MCP connections retain their existing scope. Upgrade the companion before relying on player privacy. Disabling self-service preserves records and restores ordinary group query rules. Unlinking, declining applications and verifying previous results remain available.
- The panel stores a digest of the messaging identity. The operation log omits codes and request bodies. The plugin needs the recipient and group identifiers for alerts. Protect AstrBot's data directory. Removing a room clears its self-service data on the panel. Check links and permissions after restoring a machine backup.
