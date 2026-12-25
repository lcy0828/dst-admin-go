"""QQ self-service. The authenticated adapter supplies all four identity fields."""

import asyncio
import re
import time
from dataclasses import dataclass

from . import formatters as fmt
from .configuration import fingerprint
from .display import BINDING_CODE, room_heading, time_text
from .gateway import QueryError
from .inventory_sources import sources
from .player_reminders import Reminders
from .routing import QUANTITY, is_cancel_reply, quantity
from .sessions import group_origin

COMMANDS = {
    "玩家自助": "help", "绑定游戏": "challenge", "确认绑定": "verify",
    "绑定状态": "status", "取消绑定": "cancel", "解绑游戏": "preview",
    "确认解绑": "unlink", "我的档案": "profile", "我的信息": "profile",
    "白名单进度": "application", "我的订阅": "subscriptions",
    "订阅开服提醒": "start_on", "订阅维护提醒": "maintenance_on",
    "取消开服提醒": "start_off", "取消维护提醒": "maintenance_off",
}
HELP = (
    "🙋 玩家自助 · 在本群 @机器人 或使用 /dst\n"
    "绑定游戏 → 按私信提示在游戏发验证码 → 确认绑定\n"
    "绑定状态 · 取消绑定 · 解绑游戏\n"
    "我的档案 · 我的背包 · 我的死亡记录 · 我最近两天做了什么\n"
    "申请白名单 [KU ID] [理由] · 白名单进度\n"
    "订阅开服提醒 · 订阅维护提醒 · 我的订阅 · 取消开服提醒 · 取消维护提醒\n"
    "多房间时请在指令前加房间名。个人结果只发 QQ 私信。"
)
ERRORS = {
    "SELF_DISABLED": "本房间尚未开启玩家自助，请联系房主。",
    "SELF_UNBOUND": "请先发送“绑定游戏”，再按私信提示完成绑定。",
    "SELF_CONFLICT": "已有绑定或申请，请先查看“绑定状态”或“白名单进度”。",
    "SELF_NOT_FOUND": "尚未找到对应记录，请核对房间和绑定状态。",
    "SELF_BUSY": "正在处理，请稍后查看状态。",
    "SELF_RATE_LIMITED": "请求过于频繁，请稍后再试。",
    "SELF_NO_EVIDENCE": "还没有找到验证消息。请在有效期内用本人角色将私信验证码发到该房间公屏，再回复“确认绑定”。",
    "SELF_AMBIGUOUS": "无法唯一确认游戏身份，请重新发送“绑定游戏”获取新验证码。",
    "SELF_BLOCKED": "该操作受限，请联系房主。",
    "SELF_INVALID": "请核对参数。发送“玩家自助”查看用法。",
    "SELF_UNAVAILABLE": "玩家自助暂不可用，请稍后查看状态。",
    "SELF_UNCERTAIN": "处理结果待确认，请稍后查询状态，未自动重试。",
    "SAVE_INVALID": "本次未能读取背包存档，请稍后再试。",
    "SOURCE_AMBIGUOUS": "无法确认唯一的背包存档，请重新查询。",
    "PARAMETER_INVALID": "请按提示输入，活动和死亡记录支持最近 1 到 30 天。",
    "SELF_EXPIRED": "本次选择已失效，请重新发起。",
    "PLAYER_SNAPSHOT_NOT_FOUND": "尚未找到背包存档，离线玩家也可以查询已有存档。",
    "SAVE_CHANGED": "存档已更新，请重新查询背包。",
    "INVENTORY_BUSY": "背包读取繁忙，请稍后再试。",
    "INVENTORY_TIMEOUT": "本次背包读取超时，请稍后再试。",
    "PLAYER_LOCATION_UNCERTAIN": "暂时无法确认角色所在世界，请稍后再试。",
}
STATUS = {"pending": "等待审核", "processing": "处理中", "approved": "已通过",
          "rejected": "未通过", "uncertain": "处理结果待确认"}
LEGACY = {"inventory", "profile", "activity", "deaths"}
GENERIC_ERROR = "未能确认本次结果，请稍后查看状态。不会自动重试。"
DM_ERROR = "未能确认私信送达。请允许机器人发送私信后查看状态，个人结果不会转发到群。"


def parse(text):
    if text in COMMANDS:
        return COMMANDS[text], {}
    text = re.sub(r"^(?:请)?(?:帮我)?(?:查询|查看|查一下|看下|查|看)\s*(?=我|自己)", "", text)
    text = re.sub(r"^自己(?:的)?", "我的", text)
    if text in {"我的档案", "我的信息", "我的资料"}:
        return "profile", {}
    match = re.fullmatch(r"我的背包(?:\s+([0-9]{1,3}))?", text)
    if match:
        return "inventory", {"choice": int(match[1])} if match[1] else {}
    match = re.fullmatch(
        rf"我(?:的)?(?:(?:最近|过去|近)\s*({QUANTITY})\s*天(?:内)?(?:的)?)?"
        r"(活动(?:记录)?|死亡记录|做了什么)[？?]?", text,
    )
    if match:
        return ("deaths" if match[2] == "死亡记录" else "activity"), {
            "days": quantity(match[1]) if match[1] else 7,
        }
    match = re.fullmatch(r"申请白名单(?:\s+(.+))?", text)
    if match:
        parameters = {}
        reason = (match[1] or "").strip()
        if reason.startswith("KU_"):
            player, *rest = reason.split(maxsplit=1)
            parameters["playerId"] = player
            reason = rest[0] if rest else ""
        if reason:
            parameters["reason"] = reason
        return "apply", parameters
    return None


def resolve(text, aliases):
    command = parse(text)
    if command:
        return "", command
    for alias in sorted(aliases, key=len, reverse=True):
        if text.startswith(alias):
            command = parse(text[len(alias):].strip())
            if command:
                return aliases[alias], command
    return None


def display(action, data, room_prefix=""):
    if action == "challenge":
        code = data.get("code")
        if not isinstance(code, str) or not BINDING_CODE.fullmatch(code):
            raise QueryError("MCP_RESPONSE_INVALID")
        return (f"请用本人角色在这个房间的游戏公屏原样发送下一行，再回原群 @机器人 发送“{room_prefix}确认绑定”。"
                f"\n{code}\n有效至 {time_text(data.get('expiresAt'))}（北京时间）。"
                "\n公屏中的玩家也能看到验证码，请勿代发或转发。")
    if action == "verify":
        if not data.get("id") or not data.get("playerId"):
            raise QueryError("MCP_RESPONSE_INVALID")
        return "已绑定 " + fmt.safe(data.get("playerName") or data["playerId"])
    if action in {"cancel", "unlink"}:
        if data.get("deleted") is not True:
            raise QueryError("SELF_UNCERTAIN")
        return "已取消本次绑定验证。" if action == "cancel" else "已解除游戏绑定。"
    if action in {"status", "application", "apply"}:
        if action == "status":
            item = data.get("binding") or {}
            text = ("已绑定 " + fmt.safe(item.get("playerName") or item["playerId"])
                    if item.get("playerId") else "尚未绑定。")
            if data.get("challengeExpiresAt"):
                text += "\n验证码有效至 " + time_text(data["challengeExpiresAt"]) + "（北京时间）。"
            if not (data.get("settings") or {}).get("enabled"):
                text += "\n本房间暂未开启玩家自助。"
            return text
        item = data if action == "apply" else data.get("application")
        if not item:
            return "本房间暂无你的白名单申请记录。"
        return "白名单申请 · " + STATUS.get(item.get("status"), "状态待确认")
    if action == "profile":
        player = data.get("player")
        if not player:
            return "已绑定，面板尚未采集到角色档案。"
        return fmt.personal_profile(player)
    if action == "inventory":
        if not data.get("source"):
            raise QueryError("MCP_RESPONSE_INVALID")
        return fmt.inventory(data)
    if action in {"activity", "deaths"}:
        if data.get("enabled") is False and not data.get("items"):
            return "本房间当前未开启活动采集，所选范围内没有已保存的记录。"
        rows = [{"kind": row["kind"], "occurredAt": row.get("at"), "worldName": row.get("worldName"),
                 "fields": {"targetPrefab": row.get("prefab"), "count": row.get("count")}}
                for row in data["items"][:21]]
        result = fmt.activity({
            "items": rows, "coverage": [{"complete": not data.get("partial")}],
            "hasMore": data.get("hasMore") or len(data["items"]) > len(rows),
        }, "", data["days"] * 24, view=action, personal=True)
        if data.get("enabled") is False:
            result = "当前未开启活动采集，仅展示以前保存的记录。\n" + result
        return result
    raise QueryError("SELF_INVALID")


@dataclass
class Prompt:
    until: float
    value: object
    needs_room: bool = False


class PlayerSelf:
    def __init__(self, plugin):
        self.plugin = plugin
        self.reminders = Reminders(plugin)
        self.prompts = {}
        self.limit = asyncio.Semaphore(3)

    def scope(self, actor):
        return actor.key, self.plugin.private_panel.identity, actor.config_revision

    def pending(self, actor, action):
        scope = self.scope(actor)
        now = time.monotonic()
        for key, prompt in list(self.prompts.items()):
            owner, _, _ = key
            if prompt.until <= now or (owner[0] == actor.key and owner != scope):
                del self.prompts[key]
        return {room: prompt for (owner, kind, room), prompt in self.prompts.items()
                if owner == scope and kind == action}

    def remember(self, actor, room, action, value):
        pending = self.pending(actor, action)
        # Once two rooms have prompts, consuming or expiring one must not
        # redirect a delayed, unqualified confirmation to the other room.
        explicit = bool(pending.keys() - {room})
        if explicit:
            for prompt in pending.values():
                prompt.needs_room = True
        key = (self.scope(actor), action, room)
        self.prompts.pop(key, None)
        if len(self.prompts) >= 128:
            self.prompts.pop(next(iter(self.prompts)))
        ttl = 300 if action == "verify" else 90
        self.prompts[key] = Prompt(time.monotonic() + ttl, value, explicit)

    def followup_room(self, actor, action):
        matches = self.pending(actor, "verify" if action == "cancel" else action)
        if not matches:
            return (actor.rooms[0] if len(actor.rooms) == 1 else ""), False
        room, prompt = next(iter(matches.items()))
        if len(matches) > 1 or prompt.needs_room:
            return "", True
        return room, False

    @staticmethod
    def identity(event):
        group = str(event.get_group_id() or "")
        bot, user = str(event.message_obj.self_id), str(event.get_sender_id())
        return (not event.is_private_chat() and event.get_platform_name() == "aiocqhttp"
                and all(re.fullmatch("[1-9][0-9]{0,19}", part) for part in (group, bot, user))
                and group_origin(event.unified_msg_origin) == f"{event.get_platform_id()}:GroupMessage:{group}"
                and bool(getattr(event, "bot", None)) and user != bot)

    async def handle(self, event, parsed):
        p, session = self.plugin, str(event.unified_msg_origin)
        if (not parsed or parsed[3] or len(parsed[0]) > 512
                or not parsed[1] and not (self.prompts and is_cancel_reply(parsed[0]))
                or not self.identity(event) or group_origin(session) not in p.enrollment.records
                or not p.allowed(session)):
            return False
        panel = p.private_panel
        text = parsed[0]
        key = (str(event.get_platform_id()), str(event.message_obj.self_id), session, str(event.get_sender_id()))
        message = str(event.message_obj.message_id or "")
        if self.prompts and is_cancel_reply(text):
            # The panel owns verification codes. Only “取消绑定” revokes one.
            choices = [k for k, v in self.prompts.items()
                       if k[0][0] == key and k[1] != "verify" and v.until > time.monotonic()]
            if choices and (parsed[1] or not parsed[2]):
                if not message or p.state.duplicate(key, message):
                    event.stop_event()
                    return True
                for k in choices:
                    del self.prompts[k]
                if not p.state.handles(key, text, parsed[2], parsed[1]):
                    event.stop_event()
                    p.claim_request(None, event)
                    await p.send_reply(event, "已取消本次选择，已提交的操作仍需查看原结果。")
                    return True
        if not parsed[1]:
            return False
        try:
            match = resolve(text, p.effective(session)["roomAliases"])
        except (KeyError, TypeError, ValueError):
            return False
        # Refresh expired dynamic aliases only for probable self-service commands.
        if (not match and panel.configured and not p.catalog.valid()
                and (text.endswith(tuple(COMMANDS)) or "申请白名单" in text or "我" in text)):
            if await p.prepare(event):
                match = resolve(text, p.effective(session)["roomAliases"])
        if not match:
            return False
        room, (action, params) = match
        if not panel.configured and action in LEGACY:
            return False
        if not message or p.state.duplicate(key, message):
            event.stop_event()
            return True
        p.claim_request(None, event)
        available = False
        try:
            if panel.configured:
                await panel.refresh()
                available = panel.full_access and "player-self-v1" in panel.features
            ready = await p.prepare(event)
        except Exception:
            ready = False  # Never downgrade a failed private request to a public one.
        actor = p.actor(event) if ready else None
        if not actor or actor.key != key or not p.state.current_request(key, message):
            event.stop_event()
            if p.state.current_request(key, message) and p.allowed(session):
                await p.send_reply(event, "房间信息暂不可用，请稍后再试。")
            return True
        effective = p.effective(session)
        followup = action in {"unlink", "verify", "cancel"} or "choice" in params
        if followup and not room:
            name, ambiguous = self.followup_room(actor, action)
        else:
            name = room or effective["defaultRoom"] or (actor.rooms[0] if len(actor.rooms) == 1 else "")
            ambiguous = False
        if action in LEGACY and not followup and (not available or (
                name and name not in actor.self_enabled_rooms or not actor.self_enabled_rooms)):
            return False  # Existing manual QQ bindings remain available on older/disabled rooms.
        event.stop_event()
        p.state.begin(key)
        if action == "help":
            answer = HELP
        elif not available:
            answer = "本群暂未接入玩家自助，请房主检查面板版本和专用连接。"
        elif ambiguous:
            answer = "你在多个房间发起过请求，请按私信提示在指令前加上房间名。"
        elif not name and (action == "unlink" or "choice" in params):
            answer = ERRORS["SELF_EXPIRED"]
        elif name not in actor.rooms or resolve(text, effective["roomAliases"]) != match:
            examples = list(effective["roomAliases"])[:3]
            sample = text if followup and not room else "绑定游戏"
            answer = "请先指定房间，例如“" + (examples[0] if examples else "房间名") + " " + sample + "”。"
            if examples:
                answer += " 可选房间：" + "、".join(examples)
        else:
            try:
                async with asyncio.timeout(25), self.limit:
                    answer = await self.run(actor, message, name, action, params)
            except QueryError as error:
                answer = ERRORS.get(error.code, GENERIC_ERROR)
            except Exception:
                answer = GENERIC_ERROR
        try:
            await p.send_reply(event, answer, request_actor=actor)
        except Exception:
            pass  # A lost QQ send receipt is not permission to repeat delivery.
        return True

    async def run(self, actor, message, room, action, params):
        p, event = self.plugin, actor.event
        panel, identity = p.private_panel, p.private_panel.identity
        scope = self.scope(actor)
        aliases = p.effective(str(event.unified_msg_origin))["roomAliases"]
        prefix = ""
        if len(actor.rooms) > 1:
            prefix = next((a + " " for a, r in aliases.items() if r == room
                           and fmt.safe(a) == a and not BINDING_CODE.search(a)), "")

        def current():
            latest = p.actor(event)
            if (not latest or latest.projection != actor.projection
                    or not p.state.current_request(actor.key, message)
                    or panel.identity != identity or not self.identity(event)):
                raise QueryError("CONFIG_CHANGED")

        async def request(operation, values=None):
            current()
            body = {"identity": list(actor.key), "action": operation, **(values or {})}
            request_id = fingerprint([identity, actor.key, message, room, operation])
            data = await panel.player_self(room, body, request_id)
            current()
            return data

        next_prompt = None
        current()
        if "days" in params and not 1 <= params["days"] <= 30:
            raise QueryError("PARAMETER_INVALID")
        if (len(params.get("reason", "")) > 160
                or re.search(r"[\x00-\x1f\x7f]", params.get("reason", ""))
                or "playerId" in params and not re.fullmatch("KU_[a-zA-Z0-9_-]{3,64}", params["playerId"])):
            return "请核对 KU ID，理由最多 160 字。例如“申请白名单 KU_example 与朋友一起玩”。"
        if action in LEGACY and action not in actor.self_queries:
            return "本群尚未开放这项个人查询，请联系管理员。"
        if action == "preview":
            self.prompts.pop((scope, "unlink", room), None)
        elif action == "inventory" and "choice" not in params:
            self.prompts.pop((scope, "inventory", room), None)
        if action == "unlink" or "choice" in params:
            pending = self.prompts.pop((scope, action, room), None)
            if not pending or pending.until <= time.monotonic():
                raise QueryError("SELF_EXPIRED")
            if action == "unlink":
                params = {"bindingId": pending.value}
            else:
                if room not in actor.self_enabled_rooms or not 1 <= params["choice"] <= len(pending.value):
                    raise QueryError("SELF_INVALID")
                params = pending.value[params["choice"] - 1]
        try:
            if action == "preview":
                binding = (await request("status")).get("binding") or {}
                if not binding.get("id"):
                    raise QueryError("SELF_UNBOUND")
                next_prompt = "unlink", binding["id"]
                result = ("即将解除 " + fmt.safe(binding.get("playerName") or binding.get("playerId"))
                          + f" 的绑定。请在 90 秒内回原群 @机器人 发送“{prefix}确认解绑”。")
            elif action == "subscriptions" or action.endswith(("_on", "_off")):
                result = await self.reminders.edit(actor, room, action, request, current)
            else:
                operation = "status" if action == "application" else action
                result = display(action, await request(operation, params), prefix)
                if action == "challenge":
                    next_prompt = "verify", None  # Never store the private code.
                if action in {"verify", "cancel"}:
                    self.prompts.pop((scope, "verify", room), None)
                if action == "unlink":
                    try:
                        await self.reminders.forget(params["bindingId"])
                    except Exception:
                        # Delivery also checks the current binding, even if
                        # local cleanup failed after the panel confirmed unlink.
                        result += " 原订阅会在下次投递前检查绑定并停止。"
        except QueryError as error:
            if error.code == "SOURCE_AMBIGUOUS" and action == "inventory":
                rows, _ = sources(error.details)
                if not rows:
                    raise
                next_prompt = "inventory", [
                    {"sourceId": row["id"], "worldId": row["worldId"]} for row in rows
                ]
                result = (f"请选择背包存档，90 秒内回原群 @机器人 发送“{prefix}我的背包 序号”。\n"
                          + "\n".join(f"{i}. {row['name']}" for i, row in enumerate(rows, 1)))
            else:
                # No raw platform message or application/binding state in the group.
                result = ERRORS.get(error.code, GENERIC_ERROR)
                if action == "apply" and error.code == "SELF_UNBOUND":
                    result += " 尚未进服时，可发送“申请白名单 KU_ID 理由”让房主人工审核。"
        rows = [r for r in p.catalog.rows if r["id"] in actor.rooms]
        title = room_heading(next(r for r in rows if r["id"] == room), rows)[0]
        current()
        try:
            await self.reminders.send_private(event.bot, actor.key, f"{title}\n{result}")
        except Exception:
            return DM_ERROR
        if next_prompt:
            # A failed or superseded prompt cannot authorize a later confirmation.
            current()
            self.remember(actor, room, *next_prompt)
        return "已发送 QQ 私信，请查收。"
