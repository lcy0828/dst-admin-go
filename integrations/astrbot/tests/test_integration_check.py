"""On-demand diagnostics through the real plugin, synthetic MCP, HTTP and QQ only."""

import asyncio
import copy
import json
import sys
import time
import unittest
from pathlib import Path
from types import SimpleNamespace as NS
from unittest.mock import AsyncMock

import httpx

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import test_astrbot_adapter as adapter
from test_private_connection import config

from astrbot_plugin_dst_companion.connections import DISCOVERY_TOOLS
from astrbot_plugin_dst_companion.gateway import QueryError
from astrbot_plugin_dst_companion.integration_check import recent_delivery
from astrbot_plugin_dst_companion.notice_settings import set_broadcast
from astrbot_plugin_dst_companion.player_reminders import Reminders
from astrbot_plugin_dst_companion.version import VERSION

SESSION = "adapter:GroupMessage:789"


class EvidenceTests(unittest.IsolatedAsyncioTestCase):
    def test_only_valid_group_records_are_used(self):
        rows = [
            {"status": "sent", "at": time.time() - 86500},
            {"status": "sent", "at": time.time() + 3600},
            {"status": "suppressed", "at": time.time()},
        ]
        hub = NS(saved={SESSION: {"source": "panel", "state": {"deliveries": rows}}})
        self.assertEqual(recent_delivery(hub, SESSION, "panel", None), "none")
        rows.append({"status": "sending", "at": time.time()})
        self.assertEqual(recent_delivery(hub, SESSION, "other", None), "none")
        self.assertEqual(recent_delivery(hub, SESSION, "panel", None), "unknown")
        live = NS(state={"deliveries": rows})
        self.assertEqual(recent_delivery(hub, SESSION, "panel", live), "sending")
        rows.append({"status": "not_sent", "at": time.time()})
        self.assertEqual(recent_delivery(hub, SESSION, "panel", live), "not_sent")

    async def test_private_delivery_scope_replacement_and_limits(self):
        plugin = NS(connections=NS(source=lambda: "panel"))
        reminders = Reminders(plugin)
        key = ("adapter", "456", SESSION, "123")
        client = NS(call_action=AsyncMock(return_value={"message_id": 321}))
        await reminders.send_private(client, key, "private-demo")
        self.assertEqual(reminders.recent_private("456", "adapter:GroupMessage:123_789"), "sent")
        self.assertEqual(reminders.recent_private("456", "adapter:GroupMessage:999"), "none")
        self.assertEqual(reminders.recent_private("999", SESSION), "none")
        plugin.connections.source = lambda: "other"
        self.assertEqual(reminders.recent_private("456", SESSION), "none")
        self.assertNotIn("private-demo", str(reminders.private_receipts))
        client.call_action.return_value = {"message_id": False}
        with self.assertRaises(QueryError):
            await reminders.send_private(client, key, "private-demo")
        self.assertEqual(reminders.recent_private("456", SESSION), "unknown")
        self.assertEqual(client.call_action.await_count, 2)
        scope = reminders.receipt_scope("456", SESSION)
        reminders.private_receipts[scope] = (time.monotonic() - 86500, "sent")
        self.assertEqual(reminders.recent_private("456", SESSION), "none")
        client.call_action.return_value = {"message_id": 321}
        for index in range(70):
            await reminders.send_private(
                client, (*key[:2], f"adapter:GroupMessage:{index}", key[-1]), "demo"
            )
        self.assertEqual(len(reminders.private_receipts), 64)


@unittest.skipUnless(adapter.AVAILABLE, "requires AstrBot")
class IntegrationCheckTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.bot = adapter.AdapterTests.companion(self)
        p = self.bot
        p.config.update(**config(), permission_mode="group", room_ids=[], room_aliases="{}")
        p.config["panel_url"] += "/base/mcp?view=tasks&pagination=off"
        self.record = {
            "enabled": True,
            "query": True,
            "source": p.connections.source(),
            "rooms": "all",
            "notices": {"maintenance": True, "chat": True},
            "assignedRooms": ["r1"],
        }
        p.enrollment.records[SESSION] = self.record
        p.enrollment.loaded = True
        p.enrollment.save = AsyncMock()
        p.put_kv_data = AsyncMock()
        p.notifications.reconcile = AsyncMock()
        p.send_notice = AsyncMock()
        p.engine.execute = AsyncMock()
        self.info = {
            "protocolVersions": [1, 2],
            "capabilityContractVersions": [1],
            "profile": "panel-manage",
            "features": ["player-self-v1", "player-self-check-v1"],
            "selfOnlyRoomIds": ["r1"],
        }
        self.tools = {
            *DISCOVERY_TOOLS,
            "api_getBotProtocol",
            "api_readRoomNotificationEvents",
            "api_listRoomChatLogs",
        }
        self.rows = [{"id": "r1", "name": "示例游戏服"}, {"id": "r2", "name": "其他房间"}]
        self.requests, self.reports = [], []
        self.sequence = self.inflight = self.maximum = 0
        self.response = httpx.Response(200, json={"data": {"receivedAt": "2026-01-01T00:00:00Z"}})
        p.private_panel.http = httpx.AsyncClient(transport=httpx.MockTransport(self.serve))

    async def asyncTearDown(self):
        await self.bot.terminate()

    async def subscribe_first_room(self, state=None):
        p = self.bot
        await p.private_panel.refresh()
        p.notifications.source = p.connection_identity()
        p.notifications.engines[SESSION] = NS(
            rooms={"r1": "示例游戏服"}, state=state or {}, options=self.record["notices"].copy()
        )

    async def serve(self, request):
        self.requests.append(request)
        value = json.loads(request.content)
        if request.url.path.endswith("/bot/player-self/check"):
            self.reports.append((request, value))
            self.inflight += 1
            self.maximum = max(self.maximum, self.inflight)
            try:
                await asyncio.sleep(0)
                if isinstance(self.response, Exception):
                    raise self.response
                return self.response
            finally:
                self.inflight -= 1
        if value["method"] == "tools/list":
            result = {
                "tools": [
                    {
                        "name": name,
                        "inputSchema": {"type": "object"},
                        "annotations": {"readOnlyHint": True},
                    }
                    for name in self.tools
                ]
            }
        else:
            data = {"api_getBotProtocol": self.info, "api_listRooms": {"items": self.rows}}[
                value["params"]["name"]
            ]
            result = {
                "content": [],
                "structuredContent": {
                    "status": "succeeded",
                    "data": {"httpStatus": 200, "data": data},
                },
            }
        return httpx.Response(200, json={"jsonrpc": "2.0", "id": value["id"], "result": result})

    async def ask(self, command="/dst 接入检查", *, admin=True, session=SESSION, message=None):
        from astrbot.api import message_components as C

        self.sequence += 1
        event = adapter.AdapterTests.event(
            self,
            [C.Plain(command)],
            admin=admin,
            message_id=str(self.sequence) if message is None else message,
        )
        event.unified_msg_origin = session
        event.get_group_id = lambda: session.rsplit(":", 1)[1].rsplit("_", 1)[-1]
        event.send = AsyncMock()
        self.stopped = False
        await self.bot.on_message(event)
        self.assertTrue(self.stopped)
        self.bot.send_notice.assert_not_awaited()
        self.bot.engine.execute.assert_not_awaited()
        event.bot.call_action.assert_not_awaited()
        self.bot.enrollment.save.assert_not_awaited()
        self.bot.put_kv_data.assert_not_awaited()
        self.bot.notifications.reconcile.assert_not_awaited()
        self.assertIsNone(self.bot.notifications.loop_task)
        if not event.send.await_count:
            return ""
        event.send.assert_awaited_once()
        return event.send.await_args.args[0].chain[0].text

    async def test_minimal_payload_fresh_catalog_and_no_cross_room_or_account_data(self):
        original = copy.deepcopy(self.record)
        journal = {
            "source": self.record["source"],
            "state": {
                "deliveries": [
                    {"status": "unknown", "at": time.time(), "key": "private-event-key"},
                    {"status": "suppressed", "at": time.time()},
                ]
            },
        }
        self.bot.notifications.saved[SESSION] = journal
        await self.subscribe_first_room(journal["state"])
        self.bot.notifications.saved["adapter:GroupMessage:888"] = {
            "source": self.record["source"],
            "state": {"deliveries": [{"status": "sent", "at": time.time()}]},
        }
        output = await self.ask(session="adapter:GroupMessage:123_789")
        self.assertIn("面板已收到检查结果", output)
        self.assertIn("1 个房间限制普通成员仅查本人", output)
        self.assertIn("播报 · 结果未确认", output)
        self.assertIn("尚未确认启动", output)
        self.assertEqual(len(self.reports), 1)
        request, payload = self.reports[0]
        self.assertEqual(request.method, "POST")
        self.assertEqual(
            str(request.url), "https://panel.invalid/base/api/v2/rooms/r1/bot/player-self/check"
        )
        self.assertRegex(request.headers["Idempotency-Key"], "^[a-f0-9]{32}$")
        self.assertTrue(request.headers.get("authorization", "").startswith("Bearer "))
        self.assertEqual(
            payload,
            {
                "pluginVersion": VERSION,
                "queriesEnabled": True,
                "broadcastEnabled": True,
                "maintenanceEnabled": True,
                "chatEnabled": True,
                "lastDelivery": "unknown",
                "privateDelivery": "none",
            },
        )
        self.assertEqual(self.record, original)
        for field in (
            "api_",
            "r1",
            "r2",
            "其他房间",
            "private-event-key",
            "GroupMessage",
            "panel.invalid",
            "dstai_",
        ):
            self.assertNotIn(field, output)
        self.assertEqual(await self.ask(message="1", session="adapter:GroupMessage:123_789"), "")
        self.rows.clear()
        self.assertIn("没有可用房间", await self.ask())
        self.assertEqual(len(self.reports), 1)

    async def test_no_report_for_missing_feature_or_restricted_key_even_if_older_panel_advertises_it(
        self,
    ):
        default = self.info.copy()
        for changes in (
            {"features": ["player-self-v1"]},
            {"profile": "game-read"},
            {"roomId": "r1"},
            {"roomIds": ["r1"]},
            {"roomIds": ["r1"], "features": [*default["features"], "room-role-grants-v1"]},
        ):
            with self.subTest(changes=changes):
                self.info = {**default, **changes}
                self.assertIn("仅在群内显示", await self.ask())
        self.assertEqual(self.reports, [])

    async def test_only_authorized_current_group_can_initiate_checks(self):
        self.assertIn("仅允许", await self.ask(admin=False))
        self.assertIn("尚未启用", await self.ask(session="adapter:GroupMessage:456_890"))
        self.bot.session_native_allowed = lambda _: False
        self.assertIn("白名单", await self.ask())
        self.bot.session_native_allowed = lambda _: True
        self.record["query"] = False
        self.assertIn("尚未开启查询", await self.ask())
        self.record.update(query=True, source="obsolete")
        self.assertIn("面板已变化", await self.ask())
        self.assertEqual(self.requests, [])

    async def test_member_policy_master_switch_and_available_tools_are_all_checked(self):
        self.record["rolePermissions"] = {"member": {"read": ["help"]}}
        self.tools.remove("api_listRoomChatLogs")
        await self.subscribe_first_room()
        output = await self.ask("/dst 自助检查")
        self.assertIn("普通成员查询未开放", output)
        self.assertIn("部分播报暂不可用", output)
        self.assertIn("聊天缺少读取权限", output)
        body = self.reports[-1][1]
        self.assertFalse(body["queriesEnabled"])
        self.assertFalse(body["chatEnabled"])
        self.assertTrue(body["maintenanceEnabled"])
        set_broadcast(self.record, False)
        self.assertIn("播报已关闭", await self.ask("/dst 自检"))
        self.assertFalse(
            any(
                self.reports[-1][1][name]
                for name in (
                    "broadcastEnabled",
                    "chatEnabled",
                    "maintenanceEnabled",
                )
            )
        )

    async def test_group_subscription_and_member_privacy_apply_to_each_room_separately(self):
        self.record.update(assignedRooms="all", rolePermissions={"member": {"read": ["network"]}})
        await self.subscribe_first_room()
        output = await self.ask()
        self.assertIn("普通成员可查询 1/2 个房间", output)
        self.assertIn("维护已订阅 1/2 个房间", output)
        fields = {request.url.path.split("/")[5]: body for request, body in self.reports}
        self.assertFalse(fields["r1"]["queriesEnabled"])
        self.assertTrue(fields["r2"]["queriesEnabled"])
        for key in ("broadcastEnabled", "chatEnabled", "maintenanceEnabled"):
            self.assertTrue(fields["r1"][key])
            self.assertFalse(fields["r2"][key])
        self.record["rolePermissions"]["member"]["read"] = ["inventory"]
        await self.ask("/dst 接入检查 示例游戏服")
        self.assertTrue(self.reports[-1][1]["queriesEnabled"])  # Member can ask for their own DM.
        self.record["rolePermissions"]["member"]["deny"] = ["player.inventory"]
        await self.ask("/dst 接入检查 示例游戏服")
        self.assertFalse(self.reports[-1][1]["queriesEnabled"])
        self.bot.config["access_policy"] = "simple"
        await self.ask("/dst 接入检查 示例游戏服")
        self.assertTrue(self.reports[-1][1]["queriesEnabled"])  # Other categories now available.

    async def test_room_selection_limit_exact_name_and_concurrency(self):
        self.record["assignedRooms"] = "all"
        self.rows = [{"name": f"示例 {i}", "id": f"r{i}"} for i in range(9)]
        self.assertIn("单独检查", await self.ask())
        self.assertEqual(self.reports, [])
        self.assertIn("未找到唯一", await self.ask("/dst 接入检查 错误房间"))
        self.assertIn("面板已收到", await self.ask("/dst 接入检查 示例 2"))
        self.assertEqual(len(self.reports), 1)
        self.assertIn("/r2/", self.reports[0][0].url.path)
        self.rows.pop()
        self.assertIn("面板已收到检查结果 · 8 个房间", await self.ask())
        self.assertEqual(self.maximum, 2)
        self.assertEqual(len({r.headers["Idempotency-Key"] for r, _ in self.reports}), 9)

    async def test_lost_or_malformed_receipt_is_not_retried_and_not_reported_as_success(self):
        for index, response in enumerate(
            (
                httpx.ReadError("private detail"),
                httpx.Response(200, json={"data": {"receivedAt": "invalid"}}),
                httpx.Response(
                    403, json={"error": {"code": "SELF_INVALID", "message": "private detail"}}
                ),
            ),
            1,
        ):
            self.response = response
            output = await self.ask()
            self.assertIn("已确认 0/1", output)
            self.assertNotIn("面板已收到", output)
            self.assertNotIn("private detail", output)
            self.assertEqual(len(self.reports), index)

    async def test_revoke_scope_during_discovery_and_local_only_preview(self):
        self.assertIn("本群接入检查", await self.ask("/dst 配置预览"))
        self.assertEqual(self.reports, [])
        read = self.bot.catalog.read

        async def revoke(*args):
            data = await read(*args)
            self.record.update(enabled=False)
            return data

        self.bot.catalog.read = revoke
        self.assertIn("授权或连接已变化", await self.ask())
        self.assertEqual(self.reports, [])

    async def test_refresh_preserves_queued_notices_and_rechecks_revoked_tools(self):
        from astrbot_plugin_dst_companion.broadcast import BroadcastEngine, READ_TOOLS

        p = self.bot
        self.tools.update(READ_TOOLS)
        await self.subscribe_first_room()
        await p.catalog.refresh()
        hub, panel = p.notifications, p.private_panel
        sent = []

        async def emit(text, related):
            if p.notice_allowed(SESSION, related):
                sent.append(text)
                return True

        engine = BroadcastEngine(None, None, AsyncMock(), {"r1": "示例游戏服"},
                                 options=self.record["notices"], emit_notice=emit)
        hub.engines[SESSION] = engine
        hub.start_presence = lambda *_: None
        related = {"kind": "maintenance", "roomId": "r1"}
        rpc = panel.rpc

        async def suspend(method, *args):
            if method == "tools/list":
                started.set()
                await proceed.wait()
            return await rpc(method, *args)

        panel.rpc = suspend
        for mode in ("renew", "revoke"):
            engine.queue(mode, mode, related)
            started, proceed = asyncio.Event(), asyncio.Event()
            check = asyncio.create_task(self.ask())
            try:
                await asyncio.wait_for(started.wait(), timeout=2)
                self.assertTrue(p.catalog.valid())
                self.assertTrue(p.notice_allowed(SESSION, related))
                self.assertTrue(panel.full_access)
                await hub.deliver_pending()
                self.assertEqual(len(engine.state["outbox"]), 1)
                if mode == "revoke":
                    self.tools.remove("api_readRoomNotificationEvents")
            finally:
                proceed.set()
                await check
            await hub.deliver_pending()
            await hub.deliver_pending()
            self.assertEqual(engine.state["outbox"], [])
            self.assertEqual(sent, ["renew"])
        self.assertFalse(p.notice_allowed(SESSION, related))
        self.assertEqual([item["status"] for item in engine.state["deliveries"]], ["sent", "not_sent"])

    async def test_new_catalog_during_upload_blocks_rooms_waiting_for_a_slot(self):
        self.record["assignedRooms"] = "all"
        self.rows.append({"id": "r3", "name": "新房间"})
        report = self.bot.private_panel.report_check

        async def remove_third(room, *args, **kwargs):
            if room == "r1":
                self.bot.catalog.rows = self.bot.catalog.rows[:2]
            return await report(room, *args, **kwargs)

        self.bot.private_panel.report_check = remove_third
        self.assertIn("已确认 2/3", await self.ask())
        self.assertEqual(len(self.reports), 2)
        for request, _ in self.reports:
            self.assertNotIn("/r3/", request.url.path)
