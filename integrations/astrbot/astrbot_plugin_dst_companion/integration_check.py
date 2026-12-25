"""Explicit, bounded QQ group diagnostics. No background work or test messages."""

import asyncio
import time
import uuid

from .commands import COMMANDS
from .configuration import fingerprint
from .gateway import QueryError
from .group_permissions import enabled, grants, read_scope, simple_access
from .notice_settings import notices_enabled
from .private_connection import DELIVERY_STATES
from .sessions import group_origin
from .version import VERSION

CHECK_COMMANDS = {"接入检查", "自检", "自助检查", "机器人自检", "配置预览"}
OUTCOMES = {
    "none": "无记录",
    "sending": "等待平台回复",
    "sent": "QQ 已接收",
    "not_sent": "未发送",
    "unknown": "结果未确认",
    "expired": "已过期，未发送",
}
PROBLEMS = {
    "PANEL_ADDRESS_INVALID": "请检查插件设置中的面板地址。",
    "PANEL_CREDENTIAL_REQUIRED": "请在插件设置中填写面板接入密钥。",
    "PANEL_CREDENTIAL_REJECTED": "面板拒绝了当前密钥，请在插件设置中核对。",
    "MCP_SELECTION_REQUIRED": "检测到多个面板，请先用 /dst 使用连接 连接名 指定一个。",
    "ROOM_CATALOG_INCOMPLETE": "房间列表不完整，未同步检查结果。请检查面板授权。",
    "CAPABILITY_INCOMPATIBLE": "面板与插件版本不兼容，请检查更新。",
    "CONFIG_CHANGED": "本群授权或连接已变化，请重新检查。",
    "AI_SCOPE_DENIED": "当前密钥无权查看房间，请检查面板授权。",
}


def member_queries(p, settings, record, rooms):
    """Report the member policy, never the maintainer's own permission set."""
    rule = grants(p.config, record, "member")[0] if enabled(p.config) else None
    panel = p.private_panel
    tools = {t.name for t in panel.tools} if p.directory.scoped() else None
    result = {}
    for room in rooms:
        reader = read_scope(
            settings,
            rule,
            simple=simple_access(p.config),
            scoped_tools=tools,
            self_enabled=panel.configured and room in (panel.self_enabled_rooms or ()),
            self_only=panel.configured and room in panel.self_only_rooms,
        )
        result[room] = record.get("query") is True and bool(
            reader.self_queries
            or reader.visibility.intersection({"performance", "world"})
            or any(
                c.available(reader)
                for c in COMMANDS
                if not c.management and c.kind not in {"cancel", "help"}
            )
        )
    return result


def recent_delivery(hub, session, source, engine):
    saved = hub.saved.get(session, {})
    state = (
        engine.state if engine else saved.get("state", {}) if saved.get("source") == source else {}
    )
    now = time.time()
    for entry in reversed(state.get("deliveries", [])[-100:]):
        status = entry.get("status")
        at = entry.get("at")
        if status == "suppressed":
            continue
        if type(at) not in (float, int) or not 0 <= now - at <= 86400:
            continue
        if status == "sending" and not engine:
            return "unknown"
        return status if status in DELIVERY_STATES else "unknown"
    return "none"


def self_service(panel, rooms):
    if not panel.configured:
        return "玩家自助需要在插件设置中填写面板地址和专用密钥。"
    if not panel.full_access:
        return "玩家自助需要不限房间的面板管理密钥，现有查询仍按授权使用。"
    if "player-self-v1" not in panel.features:
        return "当前连接未提供玩家自助，请检查面板版本和密钥的房间限制。"
    count = len(set(rooms).intersection(panel.self_enabled_rooms or ()))
    protected = len(set(rooms).intersection(panel.self_only_rooms))
    if not count:
        return "玩家自助未开启，可在面板的“玩家管理 → 玩家自助”中开启。"
    privacy = f"其中 {protected} 个房间限制普通成员仅查本人。" if protected else ""
    return f"玩家自助已开启 {count}/{len(rooms)} 个房间。{privacy}自助查询结果只发私信。"


class IntegrationCheck:
    def __init__(self, plugin):
        self.plugin = plugin
        self.lock = asyncio.Lock()

    async def run(self, event, key, argument, *, sync):
        p = self.plugin
        session = group_origin(event.unified_msg_origin)
        if not event.is_admin():
            return "接入检查仅允许 AstrBot 管理员操作。"
        if not p.player_self.identity(event):
            return "请在需要检查的 QQ 群里发送 /dst 接入检查。"
        if not p.alive or p.updating or not p.config.get("enabled", False):
            return "插件未运行，请先在 AstrBot 中启用饥荒助手。"
        if not p.session_native_allowed(session):
            return "本群未通过 AstrBot 会话白名单，请先在 AstrBot 中允许本群。"
        record = p.enrollment.records.get(session, {})
        if not record.get("enabled"):
            return "本群尚未启用，请先发送 /dst 启用本群。"
        if self.lock.locked():
            return "接入检查正在进行，请稍后再试。"
        try:
            async with self.lock, asyncio.timeout(18):
                source = p.connections.source()
                if record.get("source") != source:
                    return "本群连接的面板已变化，请核对连接后重新发送 /dst 启用本群。"
                if not p.allowed(session):
                    return "本群尚未开启查询，请先发送 /dst 启用本群。"
                return await self.inspect(event, key, session, record, source, argument, sync)
        except QueryError as error:
            if error.code in PROBLEMS:
                return PROBLEMS[error.code]
        except Exception:
            pass  # A transport failure can contain addresses, credentials or response data.
        return "暂时无法确认面板连接，请检查面板地址、网络和密钥后重试。"

    async def inspect(self, event, key, session, record, source, argument, sync):
        p = self.plugin
        panel, hub = p.private_panel, p.notifications
        message = str(event.message_obj.message_id or "")
        revision = fingerprint([record, p.config])

        def current(room=None):
            if (
                not p.alive
                or p.updating
                or not event.is_admin()
                or not p.state.current_request(key, message)
                or not p.allowed(session)
                or p.connections.source() != source
                or revision != fingerprint([p.enrollment.records.get(session), p.config])
                or not p.catalog.valid()
                or (room is not None and room not in p.effective(session)["rooms"])
            ):
                raise QueryError("CONFIG_CHANGED")

        if panel.configured:
            # An administrator may have just changed room privacy or rotated
            # the key. Do not reuse the interactive protocol cache here.
            await panel.refresh(force=True)
        # A runtime object or a cached room list does not prove connectivity.
        rows = await p.catalog.refresh(force=True)
        current()
        effective = p.effective(session)
        rooms = set(effective["rooms"])
        assigned = record.get("assignedRooms", "all")
        if assigned != "all":
            rooms.intersection_update(assigned)
        if argument:
            alias = effective["roomAliases"].get(argument)
            rooms.intersection_update(
                r["id"] for r in rows if r["name"] == argument or r["id"] == alias
            )
            if len(rooms) != 1:
                return "本群未找到唯一的对应房间，请使用完整房间名或已设置的别名。"
        if not rooms:
            return "面板已连接，本群没有可用房间。请检查房间授权和 /dst 订阅房间 设置。"
        if len(rooms) > hub.MAX_ROOMS:
            return f"本群超过 {hub.MAX_ROOMS} 个房间，请使用 /dst 接入检查 房间名 单独检查。"

        queries = member_queries(p, effective, record, rooms)
        query_line = (
            "普通成员可按群权限查询。"
            if all(queries.values())
            else "普通成员查询未开放，请检查群权限。"
        )
        if 0 < sum(queries.values()) < len(rooms):
            query_line = f"普通成员可查询 {sum(queries.values())}/{len(rooms)} 个房间。"
        engine = hub.engines.get(session) if hub.source == p.connection_identity() else None
        delivery = recent_delivery(hub, session, source, engine)
        private = p.player_self.reminders.recent_private(key[1], session)
        sources = hub.available_sources() if session in hub.subscriptions() else {}
        active = {
            name
            for name, available in sources.items()
            if available and record.get("notices", {}).get(name)
        }
        subscriptions = {
            room: {
                name
                for name in active
                if engine and room in engine.rooms and engine.options.get(name)
            }
            for room in rooms
        }
        if not notices_enabled(record):
            notice = "本群播报已关闭，发送 /dst 播报 开 可恢复。"
        elif not active:
            notice = "本群播报暂不可用，请检查播报权限和旧插件设置。"
        else:
            listening = bool(
                engine
                and all(subscriptions.values())
                and hub.loop_task
                and not hub.loop_task.done()
                and all(room in hub.tasks and not hub.tasks[room].done() for room in rooms)
            )
            notice = "本群播报已启动" if listening else "本群播报已配置，尚未确认启动"
            for name, label in (("maintenance", "维护"), ("chat", "聊天")):
                count = sum(name in channels for channels in subscriptions.values())
                if name in active:
                    state = "开" if count == len(rooms) else f"已订阅 {count}/{len(rooms)} 个房间"
                elif record.get("notices", {}).get(name):
                    state = "缺少读取权限"
                else:
                    state = "关"
                notice += f" · {label}{state}"
            if session in hub.session_errors or any(
                flag and not sources.get(name) for name, flag in record.get("notices", {}).items()
            ):
                notice += "。部分播报暂不可用，请检查面板采集设置和密钥权限。"
        lines = [
            f"🔎 本群接入检查 · 助手 v{VERSION}",
            f"面板已连接 · 本次检查 {len(rooms)} 个房间",
            query_line,
            self_service(panel, rooms),
            notice,
            f"本群近 24 小时记录\n播报 · {OUTCOMES[delivery]}　私信 · {OUTCOMES[private]}",
            "平台接收不代表已读。私信记录在插件重启后清空。",
        ]
        if not sync:
            return "\n".join(lines)
        if not (
            panel.configured and panel.full_access and "player-self-check-v1" in panel.features
        ):
            lines.append("仅在群内显示。同步检查结果需要新版面板及不限房间的专用管理连接。")
        elif not message:
            lines.append("本次消息无法核实，未同步检查结果。")
        else:
            limit = asyncio.Semaphore(2)

            async def upload(room):
                async with limit:
                    try:
                        current(room)
                        channels = subscriptions[room]
                        if channels and (
                            hub.engines.get(session) is not engine or room not in engine.rooms
                        ):
                            return False
                        await panel.report_check(
                            room,
                            uuid.uuid4().hex,
                            queries=queries[room],
                            broadcast=bool(channels),
                            maintenance="maintenance" in channels,
                            chat="chat" in channels,
                            delivery=delivery,
                            private=private,
                        )
                    except Exception:
                        return False  # Never retry or display a raw reply.
                    return True

            results = await asyncio.gather(*(upload(room) for room in sorted(rooms)))
            current()
            lines.append(
                f"面板已收到检查结果 · {len(rooms)} 个房间"
                if all(results)
                else f"检查结果同步 · 已确认 {sum(results)}/{len(rooms)} 个房间，其余未确认，未重发。"
            )
        return "\n".join(lines)
