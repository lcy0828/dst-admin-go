"""Opt-in QQ reminders piggyback on the existing, authorized room event feed."""

import asyncio
import time

from .configuration import fingerprint
from .gateway import QueryError
from .sessions import group_origin

STORE = "player_reminders_v1"
LABELS = {"start": "开服", "maintenance": "维护"}


async def private_message(client, key, text):
    # OneBot text segments cannot be interpreted as CQ commands. Never fall
    # back to a group message when the user cannot receive private messages.
    async with asyncio.timeout(6):
        sent = await client.call_action(
            "send_private_msg", user_id=int(key[-1]), self_id=key[1],
            message=[{"type": "text", "data": {"text": text[:3500]}}],
        )
    receipt = sent.get("message_id") if isinstance(sent, dict) else None
    if isinstance(receipt, bool) or not isinstance(receipt, (int, str)) or not str(receipt):
        raise QueryError("NOTICE_RESULT_UNCERTAIN")


def topics(event):
    if (event.get("kind") != "maintenance" or not event.get("eventId")
            or not -30 <= time.time() - event.get("occurred", 0) <= 120):
        return set()
    kind, status, action = event.get("eventKind"), event.get("status"), event.get("action")
    if kind in {"world.change", "backup.result"}:
        return {"maintenance"}
    if kind != "room.operation" or action == "save":
        return set()
    if not action and status == "running" or action == "start" and status == "succeeded":
        return {"start"}
    if action == "restart" and status == "succeeded":
        return {"start", "maintenance"}
    return {"maintenance"} if action != "start" else set()


class Reminders:
    def __init__(self, plugin):
        self.plugin = plugin
        self.lock = asyncio.Lock()
        self.worker = asyncio.Semaphore(1)
        self.rows = None
        self.pending = 0
        self.private_receipts = {}

    def receipt_scope(self, bot, session):
        return fingerprint([self.plugin.connections.source(), str(bot), group_origin(session)])

    def recent_private(self, bot, session):
        at, state = self.private_receipts.get(self.receipt_scope(bot, session), (0, "none"))
        return state if 0 <= time.monotonic() - at <= 86400 else "none"

    async def send_private(self, client, key, text):
        # Only the most recent attempt per group. No recipient, message, or
        # platform receipt is retained. A late reply cannot replace a newer one.
        scope = self.receipt_scope(key[1], key[2])
        self.private_receipts.pop(scope, None)
        if len(self.private_receipts) >= 64:
            self.private_receipts.pop(next(iter(self.private_receipts)))
        attempt = (time.monotonic(), "sending")
        self.private_receipts[scope] = attempt
        outcome = "unknown"
        try:
            await private_message(client, key, text)
            outcome = "sent"
        finally:
            if self.private_receipts.get(scope) is attempt:
                self.private_receipts[scope] = (attempt[0], outcome)

    async def load(self):
        if self.rows is None:
            rows = await self.plugin.get_kv_data(STORE, {})
            if not isinstance(rows, dict) or len(rows) > 128:
                raise QueryError("SELF_UNAVAILABLE")
            self.rows = rows

    async def store(self, key, value, *, keep=None):
        rows = dict(self.rows if keep is None else keep)
        if value:
            rows[key] = value
        else:
            rows.pop(key, None)
        if await self.plugin.put_kv_data(STORE, rows) is False:
            raise QueryError("SELF_UNAVAILABLE")
        self.rows = rows

    async def forget(self, binding):
        source = fingerprint(self.plugin.connections.source())
        async with self.lock:
            await self.load()
            rows = {k: row for k, row in self.rows.items() if row.get("binding") != binding
                    or not self.matches_source(source, k, row)}
            if len(rows) != len(self.rows):
                if await self.plugin.put_kv_data(STORE, rows) is False:
                    raise QueryError("SELF_UNAVAILABLE")
                self.rows = rows

    @staticmethod
    def matches_source(source, key, row):
        # The v1 store already encodes the panel in the key. Reuse it to
        # recognize old records, including those written before this fix.
        return key == fingerprint([source, row["room"], row["identity"]])

    def allowed(self, session, room):
        p = self.plugin
        return (p.allowed(session) and session in p.notifications.subscriptions()
                and p.notice_allowed(session, {"kind": "maintenance", "roomId": room}))

    async def edit(self, actor, room, action, request, current):
        p = self.plugin
        session = group_origin(actor.scope[2])
        identity = [actor.key[0], actor.key[1], session, actor.user]
        source = fingerprint(p.connections.source())
        key = fingerprint([source, room, identity])
        enabled = action.endswith("_on")
        binding = None
        if enabled:
            if not self.allowed(session, room):
                return "请联系管理员，在本群开启房间维护播报。"
            state = await request("status")
            if not state["settings"]["enabled"]:
                raise QueryError("SELF_DISABLED")
            binding = (state.get("binding") or {}).get("id")
            if not binding:
                raise QueryError("SELF_UNBOUND")
        async with self.lock:
            await self.load()
            current()
            if source != fingerprint(p.connections.source()):
                raise QueryError("CONFIG_CHANGED")
            row = self.rows.get(key, {})
            names = set(row.get("topics", []))
            if action == "subscriptions":
                text = "、".join(LABELS[t] for t in sorted(names))
                return ("本群订阅：" + text + "。仅在绑定有效且本群维护播报开启时发送。"
                        if names else "你在本群还没有订阅此房间的提醒。")
            kind = action.split("_")[0]
            # A group can only be enrolled with one panel. On its first
            # subscription edit after switching, retire the old panel's
            # entries for this bot together with the edit, in one KV write.
            rows = {
                k: v for k, v in self.rows.items()
                if v["identity"][:3] != identity[:3] or self.matches_source(source, k, v)
            }
            if enabled:
                if key not in rows:
                    if sum(v["room"] == room and v["identity"][:3] == identity[:3]
                           for v in rows.values()) >= 16:
                        return "此房间的私信提醒名额已满。"
                    if len(rows) >= 128:
                        # An old panel's inactive groups must not exhaust
                        # the entire plugin budget. Keep every current entry.
                        stale = (k for k, v in rows.items() if not self.matches_source(source, k, v))
                        oldest = min(stale, key=lambda k: rows[k]["created"], default=None)
                        if oldest is None:
                            return "机器人的私信提醒名额已满。"
                        rows.pop(oldest)
                if row.get("binding") != binding:
                    names.clear()
                names.add(kind)
                row = {"room": room, "identity": identity, "binding": binding,
                       "created": time.time(), "seen": row.get("seen", [])}
            else:
                names.discard(kind)
            await self.store(key, {**row, "topics": sorted(names)} if names else None, keep=rows)
            return ("已订阅" if enabled else "已取消") + LABELS[kind] + "提醒。"

    def schedule(self, client, session, bot, text, event):
        p = self.plugin
        if (not p.alive or not p.private_panel.configured or self.pending >= 8
                or not topics(event) or self.rows == {}):
            return
        self.pending += 1
        task = asyncio.create_task(self.deliver(client, session, bot, text, event))
        p.handlers.add(task)

        def finished(t):
            self.pending -= 1
            p.handlers.discard(t)
            if not t.cancelled():
                t.exception()

        task.add_done_callback(finished)

    async def deliver(self, client, session, bot, text, event):
        p, room = self.plugin, event["roomId"]
        async with self.worker:
            async with self.lock:
                await self.load()
                candidates = tuple(self.rows.items())
            for key, row in candidates:
                try:
                    identity = row["identity"]
                    source = p.connections.source()
                    if (identity[1:3] != [bot, session] or row["room"] != room
                            or not topics(event).intersection(row["topics"])
                            or event["occurred"] < row["created"] or not self.allowed(session, room)
                            or key != fingerprint([fingerprint(source), room, identity])):
                        continue
                    claim = fingerprint(event["eventId"])
                    if claim in row.get("seen", []):
                        continue
                    async with asyncio.timeout(12):
                        group = session.rsplit(":", 1)[-1]
                        member = await client.call_action(
                            "get_group_member_info", group_id=int(group),
                            user_id=int(identity[-1]), self_id=bot, no_cache=True,
                        )
                        if (str(member.get("user_id")) != identity[-1]
                                or str(member.get("group_id")) != group
                                or member.get("role") not in {"member", "admin", "owner"}):
                            continue
                        await p.private_panel.refresh()
                        if p.connections.source() != source or not self.allowed(session, room):
                            continue
                        state = await p.private_panel.player_self(
                            room, {"identity": identity, "action": "status"}, fingerprint([key, claim]),
                        )
                        valid = (state["settings"]["enabled"]
                                 and (state.get("binding") or {}).get("id") == row["binding"])
                        async with self.lock:
                            if (self.rows.get(key) != row or p.connections.source() != source
                                    or not self.allowed(session, room)
                                    or not topics(event).intersection(row["topics"])):
                                continue
                            if not valid:
                                if (state.get("binding") or {}).get("id") != row["binding"]:
                                    await self.store(key, None)
                                continue
                            # Commit before sending. Unknown receipts must never cause replay.
                            updated = {**row, "seen": [*row.get("seen", [])[-7:], claim]}
                            await self.store(key, updated)
                        if (p.connections.source() == source and self.allowed(session, room)
                                and self.rows.get(key) == updated):
                            await self.send_private(client, identity, text)
                except Exception:
                    # Isolate a failed membership check, storage, or private
                    # delivery. Do not log QQ identities or private content.
                    continue
