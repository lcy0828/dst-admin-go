"""Run by the Go HTTP fixture with an ephemeral synthetic service credential."""

import json
import os
import time
import unittest

import test_task_tools as adapter
from test_generic_operations import install_test_storage

from astrbot_plugin_dst_companion.engine import Engine
from astrbot_plugin_dst_companion.gateway import QueryError
from astrbot_plugin_dst_companion.state import State


@unittest.skipUnless(os.getenv("DST_TEST_GENERIC_URL"), "requires Go HTTP fixture")
class FrozenPluginHTTPTests(unittest.IsolatedAsyncioTestCase):
    def companion(self):
        return adapter.TaskAdapterTests.companion(self)

    def event(self, role="maintainer"):
        return adapter.TaskAdapterTests.event(self, role)

    async def test_private_qq_binding_and_personal_queries_on_live_router(self):
        from unittest.mock import AsyncMock

        from astrbot.api import message_components as C

        bot = self.companion()
        install_test_storage(bot)
        room = os.environ["DST_TEST_SELF_ROOM"]
        bot.config.update(panel_url=os.environ["DST_TEST_GENERIC_URL"] + "/mcp?view=tasks&pagination=off",
                          panel_token=os.environ["DST_TEST_GENERIC_TOKEN"], access_policy="simple",
                          room_ids=[room], room_aliases="{}")
        # Room listing remains the unrelated original r1 fixture. Only room
        # selection and QQ delivery are faked; protocol and actions use HTTP.
        session = "adapter:GroupMessage:789"
        bot.enrollment.records[session] = {
            "enabled": True, "query": True, "source": bot.connections.source(), "rooms": [room],
        }
        bot.catalog.read = AsyncMock(return_value={"items": [{"id": room, "name": "测试服"}]})
        bot.group_roles.refresh = AsyncMock(return_value="member")

        async def ask(number, text):
            event = self.event("member")
            event.unified_msg_origin = session
            event.get_messages = lambda: [C.At(qq="456"), C.Plain(text)]
            event.message_obj.message_id = str(number)
            event.bot.call_action = AsyncMock(return_value={"message_id": 100 + number})
            await bot.on_message(event)
            calls = event.bot.call_action.await_args_list
            self.assertEqual([c.args[0] for c in calls], ["send_private_msg", "send_group_msg"])
            self.assertEqual(calls[0].kwargs["user_id"], 123)
            self.assertEqual(calls[1].kwargs["message"][-1]["data"]["text"], "已发送 QQ 私信，请查收。")
            return calls[0].kwargs["message"][0]["data"]["text"]

        try:
            await bot.private_panel.refresh()
            self.assertIn(room, bot.private_panel.self_only_rooms)
            self.assertIn(room, bot.private_panel.self_enabled_rooms)
            # Avoid echoing a temporary code to the runner, even on failure.
            self.assertTrue("DSTB-" in await ask(1, "绑定游戏"))
            self.assertIn("已绑定", await ask(2, "确认绑定"))
            self.assertIn("Demo", await ask(3, "我的档案"))
            self.assertIn("草 ×5", await ask(4, "我的背包"))
            selected = await bot.private_panel.player_self(room, {
                "identity": ["adapter", "456", session, "123"], "action": "inventory",
                "worldId": "TWFzdGVy", "sourceId": "a" * 64,
            }, "self-inventory-source")
            self.assertEqual(selected["worldId"], "TWFzdGVy")
            self.assertEqual(selected["sourceId"], "a" * 64)
            self.assertIn("等待审核", await ask(11, "申请白名单"))
            self.assertIn("等待审核", await ask(12, "白名单进度"))
            self.assertIn("死亡", await ask(5, "我最近两天做了什么"))
            self.assertIn("死亡记录", await ask(6, "我的死亡记录"))
            self.assertIn("确认解绑", await ask(7, "解绑游戏"))
            self.assertIn("已解除", await ask(8, "确认解绑"))
            self.assertIn("尚未绑定", await ask(9, "绑定状态"))
            self.assertIn("请先", await ask(10, "我的档案"))
            self.assertIn("player-self-check-v1", bot.private_panel.features)
            event = self.event("maintainer")
            event.unified_msg_origin = session
            event.is_admin = lambda: True
            event.get_messages = lambda: [C.Plain("/dst 接入检查")]
            event.message_obj.message_id = "13"
            event.send = AsyncMock()
            await bot.on_message(event)
            event.send.assert_awaited_once()
            reply = event.send.await_args.args[0].chain[0].text
            self.assertIn("面板已收到检查结果", reply)
            self.assertIn("私信 · QQ 已接收", reply)
            event.bot.call_action.assert_not_awaited()
            bot.engine.execute.assert_not_awaited()
        finally:
            await bot.terminate()

    async def test_history_and_offline_inventory_share_real_scoped_transport(self):
        bot, event = self.companion(), self.event("admin")
        event.is_admin = lambda: True
        bot.config.update(panel_url=os.environ["DST_TEST_GENERIC_URL"],
                          panel_token=os.environ["DST_TEST_GENERIC_TOKEN"], access_policy="simple")
        await bot.prepare(event)
        who = bot.actor(event)
        engine = Engine(bot.gateway, State(), reader=bot.generic.read_native)
        try:
            reply = await engine.handle(who, "查询示例玩家最近两天做了什么", woken=True)
            self.assertEqual(reply.outcome, "matched", reply.text)
            self.assertIn("采集", reply.text)
            self.assertIn("洞穴", reply.text)
            self.assertIn("采集缺口", reply.text)
            reply = await engine.handle(who, "查询示例玩家最近两天的移动轨迹", woken=True)
            self.assertEqual(reply.outcome, "matched", reply.text)
            self.assertIn("X 12.5 / Z -3.0", reply.text)
            self.assertIn("洞穴", reply.text)
            reply = await engine.handle(who, "查询示例玩家最近两天的战斗记录", woken=True)
            self.assertEqual(reply.outcome, "matched", reply.text)
            self.assertIn("伤害未确认", reply.text)
            reply = await engine.handle(who, "查询示例玩家背包", woken=True)
            self.assertEqual(reply.outcome, "needs_selection", reply.text)
            self.assertIn("多个背包存档", reply.text)
            reply = await engine.handle(who, "2")
            self.assertEqual(reply.outcome, "matched", reply.text)
            self.assertIn("存档快照", reply.text)
            self.assertIn("洞穴", reply.text)
            self.assertIn("草", reply.text)
            # The legacy MCP adapter retains the original error string while
            # exposing the same selectable details. No alternate retry occurs.
            with self.assertRaises(QueryError) as error:
                await bot.gateway.call(who, "api_getRoomPlayerInventory", {
                    "path": {"roomId": "r1", "playerId": "KU_SYNTH001"},
                    "query": {"source": "auto", "refresh": False}}, time.monotonic() + 8)
            self.assertEqual(error.exception.code, "SOURCE_AMBIGUOUS")
            self.assertEqual(len(error.exception.details["candidates"]), 2)
        finally:
            await bot.terminate()

    async def test_new_native_api_over_real_private_transport(self):
        bot, event = self.companion(), self.event("admin")
        install_test_storage(bot)
        event.is_admin = lambda: True
        bot.config.update(panel_url=os.environ["DST_TEST_GENERIC_URL"],
                          panel_token=os.environ["DST_TEST_GENERIC_TOKEN"], access_policy="simple")
        # This user is the synthetic fixture's configured bot maintainer.
        await bot.prepare(event)
        self.assertEqual(bot.actor(event).role, "panel-manage")
        try:
            found = json.loads(await bot.tasks.perform(event, "dst_find", query="readSprout"))
            self.assertEqual(found["items"][0]["id"], "api:readSprout")
            read = json.loads(await bot.tasks.perform(event, "dst_read", capability_id="api:readSprout"))
            self.assertEqual(read["result"]["data"], [False, 0, None, "synthetic"])
            bot.input = lambda _: ("修改合成植物设置", True, "", None)
            arguments = {"body": {"enabled": False, "nullable": None, "composite": 0}}
            result = json.loads(await bot.tasks.perform(event, "dst_run", capability_id="api:changeSprout", parameters=arguments))
            self.assertEqual(result["state"], "succeeded", result)
            self.assertEqual(result["result"]["httpStatus"], 204)
            again = json.loads(await bot.tasks.perform(event, "dst_run", capability_id="api:changeSprout", parameters=arguments))
            self.assertEqual(again["taskRef"], result["taskRef"])
            recovered = json.loads(await bot.tasks.perform(event, "dst_result", task_ref=result["taskRef"]))
            self.assertEqual(recovered["state"], "succeeded")
            bot.directory.items.assert_not_awaited()
        finally:
            await bot.terminate()
