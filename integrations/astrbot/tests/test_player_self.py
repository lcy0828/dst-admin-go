"""Synthetic identities, panel, chat and OneBot only. Never contacts a real service."""

import json
import sys
import time
import unittest
from dataclasses import replace
from pathlib import Path
from types import SimpleNamespace as NS
from unittest.mock import AsyncMock

import httpx

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from astrbot_plugin_dst_companion.broadcast import BroadcastEngine
from astrbot_plugin_dst_companion.event_notices import accept_page
from astrbot_plugin_dst_companion.gateway import QueryError
from astrbot_plugin_dst_companion.generic import actor_envelope
from astrbot_plugin_dst_companion.player_reminders import Reminders, topics
from astrbot_plugin_dst_companion.player_self import parse, resolve, display
from astrbot_plugin_dst_companion.policy import Policy
from astrbot_plugin_dst_companion.private_connection import PrivatePanel
from test_companion import actor
from test_private_connection import config, handshake


class PlayerSelfTests(unittest.IsolatedAsyncioTestCase):
    def test_commands_only_accept_the_players_own_target(self):
        fixtures = {
            "绑定游戏": ("challenge", {}), "确认绑定": ("verify", {}), "解绑游戏": ("preview", {}),
            "取消绑定": ("cancel", {}), "确认解绑": ("unlink", {}), "绑定状态": ("status", {}),
            "我的背包": ("inventory", {}), "我的背包 2": ("inventory", {"choice": 2}),
            "查我的背包": ("inventory", {}), "查询自己的资料": ("profile", {}),
            "我的档案": ("profile", {}), "白名单进度": ("application", {}),
            "我最近两天做了什么": ("activity", {"days": 2}),
            "我的活动": ("activity", {"days": 7}), "我的死亡记录": ("deaths", {"days": 7}),
            "我近30天的死亡记录": ("deaths", {"days": 30}),
            "申请白名单 KU_demo 申请加入": ("apply", {"playerId": "KU_demo", "reason": "申请加入"}),
            "申请白名单 申请加入": ("apply", {"reason": "申请加入"}),
        }
        for text, expected in fixtures.items():
            self.assertEqual(resolve("测试服 " + text, {"测试服": "room"}), ("room", expected))
        for text in ("确认", "确认解绑 KU_target", "确认绑定 123", "绑定游戏 别人", "我的背包 KU_other",
                     "我的背包 2 或者查别人", "不要解绑游戏", "AI: 绑定游戏"):
            self.assertIsNone(parse(text), text)

    def test_formats_are_bounded_and_no_raw_status(self):
        self.assertIn("等待审核", display("application", {"application": {"status": "pending"}}))
        self.assertIn("尚未绑定", display("status", {"settings": {"enabled": True}}))
        self.assertIn("取消", display("cancel", {"deleted": True}))
        self.assertIn("已解除", display("unlink", {"deleted": True}))
        self.assertIn("角色档案", display("profile", {}))
        self.assertIn("存档快照", display("inventory", {"source": "save", "status": "complete"}))
        result = display("deaths", {"enabled": True, "days": 2, "partial": True, "items": [
            {"kind": "player.death", "at": "2026-01-01T01:00:00Z", "worldName": "Master"}
        ]})
        self.assertIn("死亡记录", result)
        self.assertIn("可能不完整", result)
        self.assertNotIn("更早的记录", result)
        self.assertIn("地面", result)
        self.assertNotIn("player.death", result)
        history = display("activity", {"enabled": False, "days": 7, "partial": True, "items": [
            {"kind": "player.death", "at": "2026-01-01T01:00:00Z", "worldName": "Master"}
        ]})
        self.assertIn("以前保存", history)
        self.assertIn("死亡", history)
        self.assertNotIn("死亡", display("activity", {"enabled": False, "items": []}))
        with self.assertRaises(QueryError):
            display("challenge", {"code": "invalid"})

    def test_personal_activity_truncation_has_a_separate_message_from_coverage(self):
        for more in (True, False):
            for partial in (True, False):
                result = display("activity", {
                    "enabled": True, "days": 2, "partial": partial, "hasMore": more,
                    "items": [{"kind": "action.harvest", "prefab": "cutgrass", "count": 2,
                               "at": "2026-01-01T01:00:00Z", "worldName": "Caves"}],
                })
                self.assertIn("我的活动 · 最近 2 天", result)
                self.assertIn("洞穴 · 采集 · 采下的草 · ×2", result)
                self.assertEqual("更早的记录" in result, more)
                self.assertEqual("可能不完整" in result, partial)
                self.assertNotIn("采集缺口", result)

    def test_profile_shows_known_observations_and_keeps_real_zero_separate(self):
        player = {"name": "角色甲", "prefab": "wilson", "online": True,
                  "presenceStatus": "live", "worldConfirmed": True, "worldName": "Master",
                  "age": 0, "health": 0, "healthMax": 150, "hunger": 78.25,
                  "sanityPercent": 64.4, "presenceObservedAt": "2026-01-01T01:00:00Z",
                  "fields": {k: {"status": "live"} for k in ("health", "healthMax", "hunger", "sanityPercent")}}
        card = display("profile", {"player": player})
        self.assertIn("角色甲 · 威尔逊 · 在线 · 地面", card)
        self.assertNotIn("已游玩", card)
        self.assertIn("生命 0/150", card)
        self.assertIn("饱食 78.2", card)
        self.assertIn("精神 64.4%", card)
        self.assertIn("2026-01-01 09:00:00", card)
        player.update(online=False, age=16, sanityPercent=None, hunger=None)
        player["fields"]["age"] = {"status": "stale"}
        card = display("profile", {"player": player})
        self.assertIn("离线 · 上次在地面", card)
        self.assertIn("上次记录 · 已游玩 16 天 · 生命 0/150", card)
        self.assertNotIn("饱食", card)
        self.assertNotIn("精神", card)
        player["fields"]["age"] = {"status": "unavailable"}
        self.assertNotIn("已游玩", display("profile", {"player": player}))

    async def test_private_connection_scoping_and_lost_receipt(self):
        for extra in ({}, {"roomIds": ["r1"]}, {"profile": "game-manage"}):
            info = {"profile": "panel-manage", "protocolVersions": [1, 2],
                    "capabilityContractVersions": [1], "selfOnlyRoomIds": ["r1"],
                    "features": ["player-self-v1", "companion-gateway-v1"], **extra}
            panel, requests = PrivatePanel(config()), []
            body = {"identity": ["onebot", "222", "onebot:GroupMessage:333", "111"], "action": "apply"}

            async def handler(request):
                if request.url.path.endswith("/mcp"):
                    return await handshake(info)(request)
                requests.append(request)
                raise httpx.ReadError("lost")

            panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
            await panel.refresh()
            with self.assertRaises(QueryError) as err:
                await panel.player_self("r1", body, "a" * 64)
            if not extra:
                self.assertEqual(err.exception.code, "RESULT_UNCERTAIN")
                self.assertEqual(len(requests), 1)
                self.assertEqual(requests[0].url.path, "/api/v2/rooms/r1/bot/player-self")
                self.assertEqual(requests[0].headers["Idempotency-Key"], "a" * 64)
                self.assertEqual(json.loads(requests[0].content), body)
                self.assertEqual(panel.self_only_rooms, {"r1"})
            else:
                self.assertEqual(requests, [])
                self.assertFalse(panel.self_only_rooms)
            await panel.close()

    async def test_handshake_expiry_replaces_room_scope_but_failure_cannot_downgrade_privacy(self):
        info = {"profile": "panel-manage", "protocolVersions": [1, 2],
                "capabilityContractVersions": [1], "selfEnabledRoomIds": ["r1", "r2"],
                "selfOnlyRoomIds": ["r1"], "features": ["player-self-v1", "companion-gateway-v1"]}
        panel = PrivatePanel(config())
        calls = []
        panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handshake(info, calls)))
        try:
            await panel.refresh()
            self.assertEqual(panel.self_only_rooms, {"r1"})
            self.assertEqual(panel.self_enabled_rooms, {"r1", "r2"})
            info["selfOnlyRoomIds"] = ["r2"]
            await panel.refresh()
            self.assertEqual(len(calls), 2)
            self.assertLessEqual(panel.until - time.monotonic(), 15)
            panel.until = 0
            await panel.refresh()
            self.assertEqual(panel.self_only_rooms, {"r2"})
            panel.until = 0
            info["selfOnlyRoomIds"] = "malformed"
            with self.assertRaises(QueryError):
                await panel.refresh()
            self.assertEqual(panel.self_only_rooms, {"r2"})
            self.assertFalse(panel.features)
            with self.assertRaises(QueryError):
                await panel.player_self("r2", {"action": "challenge"}, "example-key")
        finally:
            await panel.close()

    async def test_legacy_reads_cannot_cross_private_room_even_for_member_with_grants(self):
        policy = Policy(AsyncMock(return_value=True))
        regular = actor(rooms=("r1", "r2"), role="game-manage")
        private = replace(regular, member=True, self_only_rooms=("r1",))
        self.assertNotIn("member", actor_envelope(regular))
        self.assertTrue(actor_envelope(private)["member"])
        self.assertNotEqual(private.read_projection, regular.read_projection)
        for tool in ["api_getRoomPlayerInventory", "api_resolveRoomPlayer", "api_listRoomPlayerActivity",
                     "api_getRoomPlayerTrajectory", "api_getRoomPlayerCombat", "api_listRoomRecentEvents"]:
            with self.assertRaises(QueryError):
                await policy.authorize(private, tool, {"path": {"roomId": "r1"}})
            await policy.authorize(private, tool, {"path": {"roomId": "r2"}})
            await policy.authorize(regular, tool, {"path": {"roomId": "r1"}})
        for capability in ("room.players", "world.online_players", "world.player_modes", "room.network"):
            item = {"id": capability, "access": "read", "category": "players", "nativeTools": []}
            policy.directory = NS(lookup=lambda a, cid: item)
            with self.assertRaises(QueryError):
                await policy.authorize(private, "api_queryBotCapability",
                                       {"path": {"roomId": "r1", "capabilityId": capability}})
            with self.assertRaises(QueryError):
                await policy.authorize_receipt(private, item)
            await policy.authorize(private, "api_queryBotCapability",
                                   {"path": {"roomId": "r2", "capabilityId": capability}})
        for query in ({}, {"status": "all"}, {"status": "online", "includeAccessLists": True},
                      {"status": "online", "includeAccessLists": False, "query": "history"}):
            with self.assertRaises(QueryError):
                await policy.authorize(private, "api_listRoomPlayers", {"path": {"roomId": "r1"}, "query": query})
        await policy.authorize(private, "api_listRoomPlayers", {"path": {"roomId": "r1"},
                               "query": {"status": "online", "includeAccessLists": False}})

    async def test_chat_code_is_never_queued_or_saved(self):
        engine = BroadcastEngine(None, None, AsyncMock(), {"r1": "demo"}, options={"chat": True})
        items = [{"id": str(i), "occurredAt": time.time(), "kind": "say", "content": text}
                 for i, text in enumerate(("正常发言", "DSTB-" + "A" * 16, "验证 DSTB-" + "a" * 16))]
        engine.record_chat("r1", items)
        self.assertIn("正常发言", str(engine.state))
        self.assertNotIn("DSTB-", str(engine.state))
        self.assertEqual(engine.room("r1")["chat_seen"], ["0", "1", "2"])

    async def test_reminder_quota_follows_panel_and_bot_after_reenrollment(self):
        session = "adapter:GroupMessage:333"
        p = NS(get_kv_data=AsyncMock(return_value={}), put_kv_data=AsyncMock(),
               connections=NS(source=lambda: "old"), allowed=lambda s: True,
               notifications=NS(subscriptions=lambda: {session: {}}), notice_allowed=lambda *_: True)
        reminders = Reminders(p)
        state = {"settings": {"enabled": True}, "binding": {"id": "binding"}}

        async def edit(user, bot="222", action="start_on"):
            key = ("adapter", bot, session, str(user))
            member = replace(actor(), key=key, scope=key[:3], user=key[-1])
            return await reminders.edit(member, "r1", action, AsyncMock(return_value=state), lambda: None)

        for user in range(1, 17):
            self.assertIn("已订阅", await edit(user))
        self.assertIn("已满", await edit(17))
        self.assertIn("已订阅", await edit(17, bot="444"))
        previous = reminders.rows
        p.connections.source = lambda: "new"
        self.assertIn("没有订阅", await edit(1, action="subscriptions"))
        p.put_kv_data.return_value = False
        with self.assertRaises(QueryError):
            await edit(1)
        self.assertEqual(reminders.rows, previous)
        p.put_kv_data.return_value = True
        self.assertIn("已订阅", await edit(1))
        self.assertEqual(len(reminders.rows), 2)
        self.assertIn("已取消", await edit(1, action="start_off"))
        self.assertEqual(len(reminders.rows), 1)
        self.assertEqual(next(iter(reminders.rows.values()))["identity"][1], "444")

    async def test_full_reminder_store_reclaims_only_an_inactive_panel_entry(self):
        from astrbot_plugin_dst_companion.configuration import fingerprint
        session = "adapter:GroupMessage:333"
        key = ("adapter", "222", session, "111")
        rows = {}
        for i in range(128):
            identity = ["adapter", "222", "adapter:GroupMessage:777", str(1000 + i)]
            room = f"r{i // 16}"
            panel = "old" if i == 7 else "current"
            rows[fingerprint([fingerprint(panel), room, identity])] = {
                "identity": identity, "room": room, "binding": "example", "created": i, "topics": ["start"]
            }
        p = NS(get_kv_data=AsyncMock(return_value=rows), put_kv_data=AsyncMock(),
               connections=NS(source=lambda: "current"), allowed=lambda s: True,
               notifications=NS(subscriptions=lambda: {session: {}}), notice_allowed=lambda *_: True)
        reminders = Reminders(p)
        member = replace(actor(), key=key, scope=key[:3], user=key[-1])
        request = AsyncMock(return_value={"settings": {"enabled": True}, "binding": {"id": "binding"}})
        self.assertIn("已订阅", await reminders.edit(member, "r1", "start_on", request, lambda: None))
        self.assertEqual(len(reminders.rows), 128)
        self.assertEqual(set(rows) - set(reminders.rows), {list(rows)[7]})
        self.assertIn("已满", await reminders.edit(member, "r2", "start_on", request, lambda: None))
        p.put_kv_data.assert_awaited_once()

    async def test_maintenance_event_delivery_only_for_verified_subscriber_once(self):
        session = "adapter:GroupMessage:333"
        key = ("adapter", "222", session, "111")
        state = {"settings": {"enabled": True}, "binding": {"id": "binding"}}
        p = NS(private_panel=NS(refresh=AsyncMock(), player_self=AsyncMock(return_value=state)),
               get_kv_data=AsyncMock(return_value={}), put_kv_data=AsyncMock(),
               connections=NS(source=lambda: "panel"), allowed=lambda s: s == session,
               notifications=NS(subscriptions=lambda: {session: {}}),
               notice_allowed=lambda s, event: event["roomId"] == "r1")
        client = NS(call_action=AsyncMock())

        async def send(action, **args):
            if action == "get_group_member_info":
                return {"user_id": 111, "group_id": 333, "role": "member"}
            return {"message_id": 999}

        client.call_action.side_effect = send
        reminders = Reminders(p)
        member = replace(actor(), key=key, scope=key[:3], user=key[-1])
        p.notifications.subscriptions = lambda: {}
        unavailable = await reminders.edit(member, "r1", "start_on", AsyncMock(return_value=state), lambda: None)
        self.assertIn("开启", unavailable)
        p.put_kv_data.assert_not_awaited()
        p.notifications.subscriptions = lambda: {session: {}}
        await reminders.edit(member, "r1", "start_on", AsyncMock(return_value=state), lambda: None)
        engine = BroadcastEngine(None, None, AsyncMock(), {"r1": "demo"}, options={"maintenance": True})
        await accept_page(engine, "r1", {"items": [
            {"id": "running", "roomId": "r1", "category": "maintenance", "kind": "room.operation",
             "title": "启动", "message": "已启动", "status": "succeeded", "facts": {"action": "start"},
             "occurredAt": time.time()},
        ], "nextCursor": "next"})
        related = engine.state["outbox"][0]["related"]
        self.assertEqual(topics(related), {"start"})
        self.assertFalse(topics({**related, "status": "running"}))
        self.assertFalse(topics({**related, "action": "save"}))
        self.assertEqual(topics({**related, "action": "restart"}), {"start", "maintenance"})
        self.assertFalse(topics({**related, "occurred": time.time() - 300}))
        p.notifications.subscriptions = lambda: {}
        await reminders.deliver(client, session, "222", "停用", related)
        client.call_action.assert_not_awaited()
        p.notifications.subscriptions = lambda: {session: {}}
        await reminders.deliver(client, session, "222", "启动", related)
        self.assertEqual(client.call_action.await_count, 2)
        self.assertEqual(client.call_action.await_args.args[0], "send_private_msg")
        self.assertEqual(client.call_action.await_args.kwargs["user_id"], 111)
        p.get_kv_data.return_value = p.put_kv_data.await_args.args[-1]
        reloaded = Reminders(p)
        await reloaded.deliver(client, session, "222", "重复", related)
        self.assertEqual(client.call_action.await_count, 2)
        state["binding"]["id"] = "changed"
        await reloaded.deliver(client, session, "222", "启动", {**related, "eventId": "different"})
        self.assertEqual(client.call_action.await_count, 3)
        self.assertEqual(reloaded.rows, {})
