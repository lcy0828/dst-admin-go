"""Actual AstrBot wake -> plugin dispatch -> model routing, with external I/O stubbed.

These tests do not send QQ messages or invoke models. They cover the framework
stages that direct on_message unit tests bypassed.
"""

import copy
import functools
import importlib.util
import sys
import unittest
from pathlib import Path
from types import SimpleNamespace as NS
from unittest.mock import AsyncMock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
AVAILABLE = importlib.util.find_spec("astrbot") is not None
if AVAILABLE:
    import test_astrbot_adapter as adapters
    from astrbot.api import message_components as C
    from astrbot.api.event import filter
    from astrbot.api.platform import AstrBotMessage, MessageMember, PlatformMetadata
    from astrbot.core.pipeline.process_stage.method.star_request import StarRequestSubStage
    from astrbot.core.pipeline.process_stage.stage import ProcessStage
    from astrbot.core.pipeline.waking_check.stage import WakingCheckStage
    from astrbot.core.pipeline.whitelist_check.stage import WhitelistCheckStage
    from astrbot.core.platform.message_type import MessageType
    from astrbot.core.platform.sources.aiocqhttp.aiocqhttp_message_event import (
        AiocqhttpMessageEvent,
    )
    from astrbot.core.star.filter.event_message_type import EventMessageTypeFilter
    from astrbot.core.star.star import star_map
    from astrbot.core.star.star_handler import (
        EventType,
        StarHandlerMetadata,
        star_handlers_registry,
    )
    from test_companion import FakeGateway, mcp


@unittest.skipUnless(AVAILABLE, "requires the installed AstrBot framework")
class QQPipelineTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.bot = adapters.AdapterTests.companion(self)
        self.bot.config["allowed_sessions"] = [
            "adapter:GroupMessage:789",
            "adapter:FriendMessage:123",
        ]
        self.bot.config["allow_private"] = True
        self.panel = FakeGateway()
        self.bot.policy.native = AsyncMock(return_value=True)

        async def transport(name, args, timeout, write):
            return mcp(await self.panel.call(None, name, args, 0))

        self.bot.gateway.transport = transport
        self.models = []
        self.other_handlers = []

        async def model(event):
            self.models.append(event)
            if False:
                yield

        async def persona_plugin(event):
            self.other_handlers.append(event)
            event.message_str = "identity prefix " + event.message_str

        self.ctx = NS(
            astrbot_config={
                "platform_settings": {
                    "enable_id_white_list": False,
                    "id_whitelist": [],
                    "wl_ignore_admin_on_group": False,
                    "wl_ignore_admin_on_friend": False,
                    "id_whitelist_log": False,
                },
                "admins_id": [],
                "wake_prefix": ["/"],
                "provider_settings": {"enable": True, "prompt_prefix": "", "identifier": False},
            },
            astrbot_config_id="fixture",
            db_helper=NS(),
        )
        self.wake = WakingCheckStage()
        await self.wake.initialize(self.ctx)
        self.wake._umo_auto_name_recorder = NS(schedule=lambda _: None)
        self.bot.context.get_config = lambda **kw: self.ctx.astrbot_config
        self.process = ProcessStage()
        self.process.ctx = self.ctx
        self.process.agent_sub_stage = NS(process=model)
        self.process.star_request_sub_stage = StarRequestSubStage()
        await self.process.star_request_sub_stage.initialize(self.ctx)
        # Use the plugin's actual decorator registrations and the framework's
        # real session/configuration filtering. Only persistence and I/O are faked.
        self.companion_module = type(self.bot).__module__
        handlers = [
            copy.copy(m)
            for m in star_handlers_registry
            if m.handler_module_path == self.companion_module
            and m.event_type == EventType.AdapterMessageEvent
        ]
        for metadata in handlers:
            metadata.handler = functools.partial(
                getattr(type(self.bot), metadata.handler_name), self.bot
            )
        self.assertEqual({h.handler_name for h in handlers}, {"dst_command", "on_message"})
        handlers.extend(
            [
                StarHandlerMetadata(
                    EventType.AdapterMessageEvent,
                    "fixture.persona",
                    "persona",
                    "fixture.persona",
                    persona_plugin,
                    [EventMessageTypeFilter(filter.EventMessageType.ALL)],
                ),
            ]
        )
        handlers.sort(key=lambda h: -h.extras_configs.get("priority", 0))
        self.handlers = handlers

        def get_handlers(event_type, **kwargs):
            if event_type != EventType.AdapterMessageEvent:
                return []
            selected = kwargs.get("plugins_name")
            return [
                h
                for h in handlers
                if selected is None or star_map[h.handler_module_path].name in selected
            ]

        self.patches = [
            patch.object(
                star_handlers_registry,
                "get_handlers_by_event_type",
                side_effect=get_handlers,
            ),
            patch.dict(
                star_map,
                {
                    m.handler_module_path: NS(
                        name=m.handler_module_path,
                        display_name="fixture",
                        reserved=False,
                        activated=True,
                    )
                    for m in handlers
                },
            ),
            patch(
                "astrbot.core.star.session_plugin_manager.sp.get_async",
                AsyncMock(return_value={}),
            ),
        ]
        for p in self.patches:
            p.start()
        self.sequence = 0

    async def asyncTearDown(self):
        for p in reversed(self.patches):
            p.stop()
        await self.bot.terminate()

    def event(self, parts, user="123", session="789", private=False):
        self.sequence += 1
        message = AstrBotMessage()
        message.type = MessageType.FRIEND_MESSAGE if private else MessageType.GROUP_MESSAGE
        message.self_id = "456"
        message.message_id = str(self.sequence)
        message.group_id = "" if private else session
        message.sender = MessageMember(user, "test-user")
        message.message = parts
        message.message_str = "".join(p.text for p in parts if isinstance(p, C.Plain))
        message.raw_message = {}
        client = NS(call_action=AsyncMock(return_value={"message_id": str(1000 + self.sequence)}))
        client.send_group_msg = client.call_action
        client.send_private_msg = client.call_action
        return AiocqhttpMessageEvent(
            message.message_str,
            message,
            PlatformMetadata("aiocqhttp", "fixture", "adapter"),
            user if private else session,
            client,
        )

    async def dispatch(self, event):
        await self.wake.process(event)
        whitelist = WhitelistCheckStage()
        await whitelist.initialize(self.ctx)
        if not event.is_stopped():
            await whitelist.process(event)
        if not event.is_stopped():
            async for _ in self.process.process(event):
                pass
        return [
            call.kwargs["message"][-1]["data"]["text"]
            for call in event.bot.call_action.call_args_list
            if "message" in call.kwargs
        ]

    def automatic_setup(self):
        import json

        from astrbot.core.config.astrbot_config import AstrBotConfig

        from astrbot_plugin_dst_companion.connections import DISCOVERY_TOOLS

        schema = json.loads(
            (
                Path(__file__).resolve().parents[1]
                / "astrbot_plugin_dst_companion/_conf_schema.json"
            ).read_text()
        )
        self.bot.config.clear()
        self.bot.config.update(AstrBotConfig._config_schema_to_default_config(None, schema))
        self.bot.enrollment.loaded = True
        self.bot.enrollment.save = AsyncMock()
        self.bot.notifications.reconcile = AsyncMock()
        self.bot.manager.mcp_server_runtime_view["panel"] = NS(
            client=NS(
                session=NS(),
                tools=[NS(name=n) for n in DISCOVERY_TOOLS],
                _mcp_server_config={"url": "https://panel.example/mcp"},
            )
        )
        self.bot.catalog.read = AsyncMock(return_value={"items": [{"id": "r1", "name": "1服"}]})
        self.ctx.astrbot_config["admins_id"] = ["123"]

    async def enable_self(self):
        from astrbot_plugin_dst_companion.configuration import fingerprint

        p = self.bot
        p.get_kv_data = AsyncMock(return_value={})
        p.put_kv_data = AsyncMock()
        p.config.update(panel_url="https://panel.invalid", panel_token="dstai_" + "fixture" * 5)
        panel = p.private_panel
        panel.features = ["player-self-v1", "companion-gateway-v1"]
        panel.self_only_rooms = frozenset({"r1"})
        panel.self_enabled_rooms = frozenset({"r1"})
        panel.full_access = True
        panel.identity = fingerprint(panel._mcp_server_config)
        panel.refresh = AsyncMock()
        panel.player_self = AsyncMock()
        p.enrollment.records["adapter:GroupMessage:789"] = {
            "enabled": True, "query": True, "source": p.connections.source(), "rooms": ["r1"],
        }
        p.catalog.read = AsyncMock(return_value={"items": [{"id": "r1", "name": "测试服"}]})
        await p.catalog.refresh()
        return panel.player_self

    async def enable_two_self_rooms(self, default="r1"):
        api = await self.enable_self()
        p = self.bot
        p.config.update(default_room_id=default, room_ids=["r1", "r2"], room_aliases="{}")
        p.enrollment.records["adapter:GroupMessage:789"]["rooms"] = "all"
        p.private_panel.self_enabled_rooms = frozenset({"r1", "r2"})
        p.catalog.read.return_value = {"items": [{"id": "r1", "name": "一服"}, {"id": "r2", "name": "二服"}]}
        await p.catalog.refresh(force=True)
        return api

    async def test_self_unlink_never_falls_back_to_default_or_another_pending_prompt(self):
        api = await self.enable_two_self_rooms()
        api.side_effect = [{"binding": {"id": "first", "playerName": "甲"}},
                           {"binding": {"id": "second", "playerName": "乙"}}, {"deleted": True}]
        await self.dispatch(self.event([C.Plain("/dst 一服 解绑游戏")]))
        sent = await self.dispatch(self.event([C.Plain("/dst 二服 解绑游戏")]))
        self.assertIn("二服 确认解绑", sent[0])
        self.assertNotIn("乙", sent[-1])
        sent = await self.dispatch(self.event([C.Plain("/dst 确认解绑")]))
        self.assertIn("房间名", sent[-1])
        self.assertEqual(api.await_count, 2)
        await self.dispatch(self.event([C.Plain("/dst 二服 确认解绑")]))
        self.assertEqual(api.await_args.args[0], "r2")
        self.assertEqual(api.await_args.args[1]["bindingId"], "second")
        await self.dispatch(self.event([C.Plain("/dst 确认解绑")]))
        self.assertEqual(api.await_count, 3)
        self.assertFalse(self.models)

    async def test_self_cancel_invalidates_only_the_senders_unlink_confirmation(self):
        api = await self.enable_two_self_rooms()
        api.return_value = {"binding": {"id": "binding", "playerName": "乙"}}
        await self.dispatch(self.event([C.Plain("/dst 二服 解绑游戏")]))
        await self.dispatch(self.event([C.Plain("/dst 取消")], user="321"))
        api.return_value = {"deleted": True}
        await self.dispatch(self.event([C.Plain("/dst 确认解绑")]))
        self.assertEqual(api.await_args.args[0], "r2")
        self.assertEqual(api.await_args.args[1]["action"], "unlink")
        api.return_value = {"binding": {"id": "binding", "playerName": "乙"}}
        for cancel in ("/dst 取消", "取消"):
            await self.dispatch(self.event([C.Plain("/dst 二服 解绑游戏")]))
            sent = await self.dispatch(self.event([C.Plain(cancel)]))
            self.assertIn("已取消", sent[-1])
            count = api.await_count
            await self.dispatch(self.event([C.Plain("/dst 二服 确认解绑")]))
            self.assertEqual(api.await_count, count)
        self.assertFalse(self.models)

    async def test_self_binding_and_inventory_follow_unique_prompt_without_default(self):
        from astrbot_plugin_dst_companion.gateway import QueryError
        api = await self.enable_two_self_rooms(default="")
        code = "DSTB-" + "B" * 16
        api.side_effect = [
            {"code": code}, QueryError("SELF_NO_EVIDENCE"), {"id": "binding", "playerId": "KU_demo"},
            QueryError("SOURCE_AMBIGUOUS", details={"candidates": [
                {"sourceId": "a" * 64, "worldId": "Master", "worldName": "Master"},
                {"sourceId": "b" * 64, "worldId": "Caves", "worldName": "Caves"},
            ]}), {"source": "save", "status": "complete"},
        ]
        sent = await self.dispatch(self.event([C.Plain("/dst 二服 绑定游戏")]))
        self.assertIn("二服 确认绑定", sent[0])
        self.assertNotIn(code, str(self.bot.player_self.prompts))
        await self.dispatch(self.event([C.Plain("/dst 确认绑定")]))
        await self.dispatch(self.event([C.At(qq="456"), C.Plain("确认绑定")]))
        sent = await self.dispatch(self.event([C.Plain("/dst 二服 我的背包")]))
        self.assertIn("二服 我的背包 序号", sent[0])
        sent = await self.dispatch(self.event([C.Plain("/dst 我的背包 2")]))
        self.assertIn("存档快照", sent[0])
        self.assertEqual(api.await_args.args[1]["worldId"], "Caves")
        self.assertEqual([call.args[0] for call in api.await_args_list], ["r2"] * 5)
        self.assertFalse(self.models)

    async def test_self_service_binding_route_never_forwards_code_or_falls_back_to_model(self):
        api = await self.enable_self()
        secret = "DSTB-" + "A" * 16
        api.return_value = {"code": secret, "expiresAt": "2026-01-01T00:00:00Z"}
        event = self.event([C.Plain("/dst 测试服 绑定游戏")], user="321", session="321_789")
        event.message_obj.group_id = "789"
        sent = await self.dispatch(event)
        self.assertEqual(len(sent), 2)
        self.assertIn(secret, sent[0])
        self.assertNotIn(secret, sent[-1])
        self.assertEqual([c.args[0] for c in event.bot.call_action.await_args_list],
                         ["send_private_msg", "send_group_msg"])
        self.assertEqual(event.bot.call_action.await_args_list[0].kwargs["user_id"], 321)
        self.assertEqual(api.await_args.args[:2], ("r1", {
            "identity": ["adapter", "456", "adapter:GroupMessage:321_789", "321"],
            "action": "challenge",
        }))
        self.assertEqual(len(api.await_args.args[2]), 64)
        duplicate = self.event([C.Plain("/dst 绑定游戏")], user="321", session="321_789")
        duplicate.message_obj.group_id = "789"
        duplicate.message_obj.message_id = event.message_obj.message_id
        self.assertEqual(await self.dispatch(duplicate), [])
        self.assertEqual(api.await_count, 1)
        api.return_value = {"id": "binding", "playerId": "KU_demo", "playerName": "合成角色"}
        event = self.event([C.At(qq="456"), C.Plain("确认绑定")])
        sent = await self.dispatch(event)
        self.assertIn("合成角色", sent[0])
        self.assertNotIn("合成角色", sent[-1])
        self.assertEqual(api.await_args.args[1]["action"], "verify")
        self.assertFalse(self.models or self.other_handlers)

    async def test_self_service_no_leak_on_dm_failure_and_no_weak_unlink(self):
        api = await self.enable_self()
        api.return_value = {"code": "DSTB-" + "C"*16}
        event = self.event([C.At(qq="456"), C.Plain("绑定游戏")])
        event.bot.call_action.side_effect = [TimeoutError(), {"message_id": "sent"}]
        await self.dispatch(event)
        self.assertNotIn("DSTB-", str(event.bot.call_action.await_args))
        self.assertIn("未能确认私信", str(event.bot.call_action.await_args))
        api.return_value = {"binding": {"id": "binding-1", "playerName": "角色甲"}}
        await self.dispatch(self.event([C.Plain("/dst 解绑游戏")]))
        self.assertEqual(api.await_args.args[1]["action"], "status")
        await self.dispatch(self.event([C.Plain("/dst 确认解绑")], user="321"))
        self.assertEqual(api.await_count, 2)
        api.return_value = {"deleted": True}
        await self.dispatch(self.event([C.Plain("/dst 确认解绑")]))
        self.assertEqual(api.await_args.args[1]["bindingId"], "binding-1")
        self.assertEqual(api.await_args.args[1]["action"], "unlink")
        await self.dispatch(self.event([C.Plain("/dst 确认解绑")]))
        self.assertEqual(api.await_count, 3)
        self.assertFalse(self.models)

    async def test_self_service_private_inventory_selection_is_room_and_sender_bound(self):
        from astrbot_plugin_dst_companion.gateway import QueryError
        api = await self.enable_self()
        api.side_effect = [QueryError("SOURCE_AMBIGUOUS", details={"candidates": [
            {"sourceId": "a" * 64, "worldId": "Master", "worldName": "Master"},
            {"sourceId": "b" * 64, "worldId": "Caves", "worldName": "Caves"},
        ]}), {"source": "save", "status": "complete"}]
        output = await self.dispatch(self.event([C.At(qq="456"), C.Plain("我的背包")]))
        self.assertIn("地面", output[0])
        self.assertNotIn("地面", output[-1])
        await self.dispatch(self.event([C.Plain("/dst 我的背包 2")], user="321"))
        self.assertEqual(api.await_count, 1)
        output = await self.dispatch(self.event([C.Plain("/dst 我的背包 2")]))
        self.assertEqual(api.await_args.args[1]["sourceId"], "b" * 64)
        self.assertEqual(api.await_args.args[1]["worldId"], "Caves")
        self.assertIn("存档快照", output[0])
        self.assertFalse(self.models)

    async def test_self_service_personal_read_suppressed_on_revocation_and_out_of_range(self):
        api = await self.enable_self()
        await self.dispatch(self.event([C.Plain("/dst 我最近31天做了什么")]))
        api.assert_not_awaited()

        async def revoke(room, body, key):
            self.bot.enrollment.records["adapter:GroupMessage:789"]["enabled"] = False
            return {"binding": {"id": "binding"}, "player": {"name": "private-name"}}

        api.side_effect = revoke
        event = self.event([C.At(qq="456"), C.Plain("我的档案")])
        self.assertFalse(await self.dispatch(event))
        api.assert_awaited_once()
        self.assertFalse(self.models)

    async def test_private_room_member_public_queries_use_scoped_gateway_and_hide_private_menu(self):
        api = await self.enable_self()
        operations = []

        async def transport(name, args, timeout, write):
            self.assertEqual(name, "companion_gateway")
            self.assertTrue(args["actor"]["member"])
            operation = args["operationId"]
            operations.append(operation)
            payload = {"items": [{"id": "r1", "name": "测试服"}]}
            if operation == "listRoomPlayers":
                payload = {"online": 1, "items": [{"id": "KU_demo", "name": "合成角色",
                           "presenceStatus": "live", "online": True}]}
            return mcp({"state": "succeeded", "result": {"httpStatus": 200, "data": payload}})

        self.bot.gateway.transport = transport
        self.bot.directory.items = AsyncMock(return_value=[])
        output = await self.dispatch(self.event([C.At(qq="456"), C.Plain("菜单")]))
        self.assertIn("玩家自助", output[-1])
        self.assertNotIn("查背包 昵称", output[-1])
        output = await self.dispatch(self.event([C.At(qq="456"), C.Plain("查背包 合成角色")]))
        self.assertIn("本人", output[-1])
        self.assertEqual(operations, [])
        output = await self.dispatch(self.event([C.At(qq="456"), C.Plain("谁在线")]))
        self.assertIn("合成角色", output[-1])
        self.assertEqual(operations, ["listRooms", "listRoomPlayers"])
        self.assertFalse(self.models)
        api.assert_not_awaited()

    async def test_private_queries_do_not_fall_back_after_failed_handshake_or_role_change(self):
        from astrbot_plugin_dst_companion.gateway import QueryError
        api = await self.enable_self()
        panel = self.bot.private_panel
        panel.refresh.side_effect = QueryError("PANEL_DISCONNECTED")
        event = self.event([C.At(qq="456"), C.Plain("我的背包")])
        result = await self.dispatch(event)
        self.assertIn("暂不可用", result[-1])
        self.assertEqual(self.panel.calls, [])
        api.assert_not_awaited()
        panel.refresh.side_effect = None
        self.bot.config.update(permission_mode="group", access_policy="simple")
        event = self.event([C.At(qq="456"), C.Plain("查背包 合成角色")])
        event.bot.call_action.return_value = {"group_id": 789, "user_id": 123, "role": "admin"}
        await self.bot.prepare(event)
        previous = self.bot.actor(event)
        self.assertFalse(previous.self_only_rooms)
        event.bot.call_action.return_value = {"group_id": 789, "user_id": 123, "role": "member"}
        result = await self.dispatch(event)
        current = self.bot.actor(event)
        self.assertIn("本人", result[-1])
        self.assertNotEqual(previous.read_projection, current.read_projection)
        self.assertEqual(current.self_only_rooms, ("r1",))
        self.assertEqual(self.panel.calls, [])
        self.assertFalse(self.models)

    async def test_player_notice_quote_routes_reads_and_actions_without_model(self):
        from test_workbench import recipe

        from astrbot_plugin_dst_companion.state import Target

        resurrect = recipe(risk="low")
        god = recipe("player.god_mode")
        god["parameters"]["properties"] = {"playerId": {"type": "string", "maxLength": 128}, "enabled": {"type": "boolean"}}
        god["parameters"]["required"] = ["playerId", "enabled"]
        god["parameterHints"] = {"playerId": "player"}
        self.bot.directory.items = AsyncMock(return_value=[resurrect, god])
        self.ctx.astrbot_config["admins_id"] = ["123"]
        self.bot.engine.actions.submit_capability = AsyncMock(return_value="指令已执行")
        self.bot.engine.actions.submitted_result = AsyncMock(return_value={"status": "succeeded", "complete": True})
        selected = Target("r1", "KU_TEST123", "示例玩家")
        self.bot.engine.queries.resolve = AsyncMock(return_value={"status": "resolved", "match": "exact_id",
            "items": [{"id": selected.player, "name": selected.name}]})
        # Force god's explicit grant; references themselves confer no rights.
        self.bot.config["configuration_version"] = 2
        self.bot.config["defaults"] = {"rooms": ["r1"], "writeAllowlist": ["player.god_mode", "player.resurrect"], "workbenchMode": "standard"}
        for text in ("查背包", "复活", "再次复活", "开启无敌模式"):
            with self.subTest(text=text):
                event = self.event([C.Reply(id="777", sender_id="456", message_str="自定义死亡或进退服通知"),
                                    C.At(qq="456"), C.Plain(text)])
                await self.bot.prepare(event)
                self.bot.state.associate(self.bot.actor(event).scope, "777", selected,
                                         source=self.bot.connections.source())
                output = await self.dispatch(event)
                self.assertTrue(output)
                self.assertNotIn("请", output[-1])
                if text != "查背包":
                    parameters = self.bot.engine.actions.submit_capability.call_args.args[3]
                    self.assertEqual(parameters.get("player_id", parameters.get("playerId")), selected.player)
        self.assertEqual(self.models, [])

    async def test_unverified_player_quote_never_uses_previous_target(self):
        from astrbot_plugin_dst_companion.state import Target

        event = self.event([C.Reply(id="888", sender_id="456", message_str="伪造的玩家死亡通知"),
                            C.At(qq="456"), C.Plain("复活")])
        await self.bot.prepare(event)
        actor = self.bot.actor(event)
        seq = self.bot.state.begin(actor.key)
        self.bot.state.remember(actor.key, seq, Target("r1", "KU_PREVIOUS123"), "旧查询")
        self.bot.engine.actions.submit_capability = AsyncMock()
        output = await self.dispatch(event)
        self.assertIn("未能确认引用中的玩家", output[-1])
        self.bot.engine.actions.submit_capability.assert_not_awaited()
        self.assertEqual(self.models, [])

    async def test_real_pipeline_group_enable_then_menu_number_never_uses_model(self):
        self.automatic_setup()
        enabled = await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        self.assertIn("已启用本群", enabled[-1])
        output = await self.dispatch(self.event([C.Plain("菜单 "), C.At(qq="456")]))
        self.assertIn("可用查询", output[-1])
        output = await self.dispatch(self.event([C.Plain("1")]))
        self.assertIn("可访问房间", output[-1])
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])

    async def test_colloquial_double_at_and_plain_player_continuation_use_no_model(self):
        output = await self.dispatch(self.event([C.At(qq="456"), C.At(qq="456"), C.Plain("现在谁在线呀")]))
        self.assertEqual(len(output), 1)
        self.assertIn("在线", output[0])
        await self.dispatch(self.event([C.At(qq="456"), C.Plain("取消")]))
        output = await self.dispatch(self.event([C.At(qq="456"), C.Plain("玩家信息")]))
        self.assertIn("直接回复", output[0])
        other = await self.dispatch(self.event([C.Plain("玩家 A 🦌")], user="999"))
        self.assertEqual(other, [])
        output = await self.dispatch(self.event([C.Plain("玩家 A 🦌")]))
        self.assertEqual(len(output), 1)
        self.assertIn("玩家 A", output[0])
        self.assertEqual(self.models, [])

    async def ask_model_identity(self):
        import json
        prompt = self.event([C.At(qq="456"), C.Plain("看看我的背包，QQ名不是我的游戏名")])
        await self.bot.prepare(prompt)
        self.bot.state.claim_request(self.bot.actor(prompt).key, str(prompt.message_obj.message_id))
        shown = json.loads(await self.bot.tasks.perform(prompt, "dst_player", view="inventory", player="玩家 A"))
        self.assertEqual(shown["state"], "needs_input")
        self.assertIn("直接回复", shown["summary"])
        return prompt

    async def test_model_identity_prompt_accepts_bare_reply_once_and_isolates_users(self):
        await self.ask_model_identity()
        self.assertEqual(await self.dispatch(self.event([C.Plain("玩家 A")], user="999")), [])
        self.assertEqual(await self.dispatch(self.event([C.Plain("玩家 A")], session="other")), [])
        event = self.event([C.Plain("玩家 A")])
        output = await self.dispatch(event)
        self.assertEqual(len(output), 1)
        self.assertIn("背包", output[0])
        self.assertTrue(event.is_stopped())
        self.assertTrue(any(name == "api_getRoomPlayerInventory" for name, _ in self.panel.calls))
        self.assertEqual(self.models, [])
        before = len(self.panel.calls)
        self.assertEqual(await self.dispatch(self.event([C.Plain("玩家 A")])), [])
        self.assertEqual(len(self.panel.calls), before)

    async def test_model_identity_prompt_cancel_expiry_and_config_change_do_not_query(self):
        for ending in ("cancel", "expired", "config"):
            with self.subTest(ending=ending):
                await self.ask_model_identity()
                actor = self.bot.actor(self.event([]))
                if ending == "cancel":
                    output = await self.dispatch(self.event([C.Plain("取消")]))
                    self.assertIn("已取消", output[0])
                elif ending == "expired":
                    self.bot.state.forms[actor.key]["until"] = 0
                else:
                    self.bot.state.forms[actor.key]["configRevision"] = "previous-config"
                before = len(self.panel.calls)
                output = await self.dispatch(self.event([C.Plain("玩家 A")]))
                if ending == "config":
                    self.assertTrue(output)
                else:
                    self.assertEqual(output, [])
                self.assertEqual(len(self.panel.calls), before)
        self.assertEqual(self.models, [])

    async def test_new_natural_question_after_model_identity_prompt_reaches_model(self):
        await self.ask_model_identity()
        event = self.event([C.At(qq="456"), C.Plain("为什么下雨后服务器会卡，帮我分析一下")])
        await self.dispatch(event)
        self.assertFalse(event.is_stopped())
        self.assertEqual(self.models, [event])
        self.assertIsNone(self.bot.state.pending_form(self.bot.actor(event).key))

    async def test_reported_dst_commands_are_claimed_and_combined_setting_is_saved(self):
        self.automatic_setup()
        self.ctx.astrbot_config["plugin_set"] = [self.companion_module]
        output = await self.dispatch(self.event([C.Plain("/dst")]))
        self.assertIn("DST 助手设置", output[-1])
        self.bot.catalog.read.assert_not_awaited()
        output = await self.dispatch(self.event([C.Plain("/dst 启动本群")]))
        self.assertIn("已启用本群", output[-1])
        output = await self.dispatch(self.event([C.Plain("/dst 启动本群 聊天播报 开")]))
        self.assertIn("聊天播报开关：开", output[-1])
        self.assertTrue(self.bot.enrollment.records["adapter:GroupMessage:789"]["notices"]["chat"])
        self.assertNotIn("adapter:GroupMessage:999", self.bot.enrollment.records)
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])
        self.bot.enrollment.save.assert_awaited()

    async def test_manual_check_claims_prefix_and_admin_mentions_even_when_disconnected(self):
        self.automatic_setup()
        self.ctx.astrbot_config["plugin_set"] = [self.companion_module]
        await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        self.bot.enrollment.save.reset_mock()
        self.bot.notifications.reconcile.reset_mock()
        self.bot.catalog.read = AsyncMock(side_effect=TimeoutError("internal detail"))
        for parts in (
            [C.Plain("/dst 接入检查")],
            [C.Plain("/dst 自助检查")],
            [C.At(qq="456"), C.Plain("自检")],
            [C.At(qq="456"), C.Plain("机器人自检")],
        ):
            output = await self.dispatch(self.event(parts))
            self.assertEqual(len(output), 1)
            self.assertIn("无法确认面板连接", output[0])
            self.assertNotIn("internal detail", output[0])
        self.bot.catalog.read.reset_mock()
        denied = await self.dispatch(self.event([C.Plain("/dst 接入检查")], user="124"))
        self.assertIn("仅允许 AstrBot 管理员", denied[0])
        self.bot.catalog.read.assert_not_awaited()
        self.bot.enrollment.save.assert_not_awaited()
        self.bot.notifications.reconcile.assert_not_awaited()
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])

    async def test_isolated_group_member_can_query_named_inventory_without_model(self):
        self.automatic_setup()
        self.ctx.astrbot_config["platform_settings"].update(
            enable_id_white_list=True, id_whitelist=["789"]
        )
        enable = self.event([C.Plain("/dst 启用本群 聊天播报 开")], session="123_789")
        enable.message_obj.group_id = "789"
        output = await self.dispatch(enable)
        self.assertIn("已启用本群", output[-1])
        member = self.event(
            [C.At(qq="456"), C.Plain("查询 example-player 背包")], user="999", session="999_789"
        )
        member.message_obj.group_id = "789"
        output = await self.dispatch(member)
        self.assertTrue(output)
        resolution = [args for name, args in self.panel.calls if name == "api_resolveRoomPlayer"]
        self.assertEqual(resolution[-1]["query"]["query"], "example-player")
        self.assertTrue(any(name == "api_getRoomPlayerInventory" for name, _ in self.panel.calls))
        unnamed = self.event(
            [C.At(qq="456"), C.Plain("查询 玩家背包")], user="888", session="888_789"
        )
        unnamed.message_obj.group_id = "789"
        self.panel.calls.clear()
        output = await self.dispatch(unnamed)
        self.assertIn("玩家昵称", output[-1])
        self.assertFalse(any(name == "api_resolveRoomPlayer" for name, _ in self.panel.calls))
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])
        self.bot.enrollment.save.assert_awaited()

    async def test_unknown_explicit_commands_never_escape_to_model(self):
        self.automatic_setup()
        for text in ("/dst 启用本群 聊天播报 随便", "/dst 未知设置", "/dst\t设置"):
            output = await self.dispatch(self.event([C.Plain(text)]))
            self.assertTrue(output)
            self.assertNotIn("已启用本群", output[-1])
        self.assertEqual(self.models, [])
        self.assertEqual(self.bot.enrollment.records, {})

    async def test_enrolled_group_unknown_command_uses_model_without_ai_prefix(self):
        self.automatic_setup()
        await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        before = copy.deepcopy(self.bot.enrollment.records)
        for parts in (
            [C.Plain("/dst 修改神秘开关")],
            [C.At(qq="456"), C.Plain("/dst 帮我分析管理员应该开放哪些权限")],
        ):
            event = self.event(parts)
            output = await self.dispatch(event)
            self.assertEqual(output, [])
            self.assertFalse(event.is_stopped())
            self.assertEqual(self.models[-1], event)
            self.assertEqual(self.models.count(event), 1)
        self.assertEqual(self.bot.enrollment.records, before)

    async def test_uncertain_setup_reply_never_reaches_model(self):
        self.automatic_setup()
        await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        event = self.event([C.Plain("/dst")])
        event.bot.call_action.side_effect = TimeoutError()
        await self.dispatch(event)
        self.assertTrue(event.is_stopped())
        self.assertEqual(event.bot.call_action.await_count, 1)
        self.assertEqual(self.models, [])

    async def test_unknown_custom_prefix_wakes_model_but_ordinary_chat_does_not(self):
        self.bot.config["command_prefix"] = "!dst"
        addressed = self.event([C.Plain("!dst 为什么更新失败了，帮我分析")])
        await self.dispatch(addressed)
        self.assertEqual(self.models, [addressed])
        await self.dispatch(self.event([C.Plain("为什么更新失败了，帮我分析")]))
        self.assertEqual(self.models, [addressed])

    async def test_expired_catalog_refreshes_before_unknown_command_enters_model(self):
        self.automatic_setup()
        await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        self.bot.catalog.until = 0
        event = self.event([C.Plain("/dst 为什么最近比较卡")])
        self.assertEqual(await self.dispatch(event), [])
        self.assertEqual(self.models, [event])
        self.assertTrue(self.bot.catalog.valid())

    async def test_natural_bulk_group_permissions_are_direct_and_scope_checked(self):
        self.automatic_setup()
        await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        self.bot.config["permission_mode"] = "group"
        record = self.bot.enrollment.records["adapter:GroupMessage:789"]
        self.bot.enrollment.records["adapter:GroupMessage:999"] = copy.deepcopy(record)
        original_other = copy.deepcopy(self.bot.enrollment.records["adapter:GroupMessage:999"])
        for parts in (
            [C.Plain("/dst 给管理员添加所有权限")],
            [C.At(qq="456"), C.Plain("请把管理员的全部权限打开")],
        ):
            output = await self.dispatch(self.event(parts))
            self.assertIn("已向本群管理员开放", output[-1])
            self.assertIn("重启房间", output[-1])
        current = self.bot.enrollment.records["adapter:GroupMessage:789"]
        self.assertEqual(current["rolePermissions"]["admin"]["workbench"], "standard")
        self.assertIn("room.restart", current["rolePermissions"]["admin"]["write"])
        self.assertEqual(self.bot.enrollment.records["adapter:GroupMessage:999"], original_other)
        denied = self.event([C.At(qq="456"), C.Plain("给管理员添加所有权限")], user="999")
        denied.bot.call_action = AsyncMock(side_effect=lambda action=None, **kw:
            {"user_id": 999, "group_id": 789, "role": "admin"}
            if action == "get_group_member_info" else {"message_id": "fixture"})
        denied.bot.send_group_msg = denied.bot.call_action
        denied.bot.send_private_msg = denied.bot.call_action
        before = copy.deepcopy(self.bot.enrollment.records)
        output = await self.dispatch(denied)
        self.assertIn("群主或机器人维护者", output[-1])
        self.assertEqual(self.bot.enrollment.records, before)
        self.assertEqual(self.models, [])

    async def test_permission_discussion_passes_to_model_without_changing_permissions(self):
        self.automatic_setup()
        await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        self.bot.config["permission_mode"] = "group"
        before = copy.deepcopy(self.bot.enrollment.records)
        for text in (
            "/dst 给管理员添加所有权限是否合适？",
            "/dst 如果给管理员添加所有权限会怎样",
            "/dst 不要给管理员添加所有权限",
        ):
            event = self.event([C.Plain(text)])
            self.assertEqual(await self.dispatch(event), [])
            self.assertEqual(self.models[-1], event)
        self.assertEqual(self.bot.enrollment.records, before)

    async def test_real_session_filter_and_plugin_selection_are_respected(self):
        self.automatic_setup()
        # A native exclusion must not be bypassed by either command or listener.
        self.ctx.astrbot_config["plugin_set"] = ["fixture.persona"]
        await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        self.assertEqual(self.bot.enrollment.records, {})
        self.ctx.astrbot_config["plugin_set"] = [self.companion_module]
        with patch(
            "astrbot.core.star.session_plugin_manager.sp.get_async",
            AsyncMock(
                return_value={
                    "adapter:GroupMessage:789": {"disabled_plugins": [self.companion_module]}
                }
            ),
        ):
            await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        self.assertEqual(self.bot.enrollment.records, {})

    async def test_admin_exemption_does_not_silently_grant_whole_group_access(self):
        self.automatic_setup()
        settings = self.ctx.astrbot_config["platform_settings"]
        settings.update(
            enable_id_white_list=True, id_whitelist=["another-group"], wl_ignore_admin_on_group=True
        )
        output = await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        self.assertIn("管理员豁免", output[-1])
        self.assertEqual(self.bot.enrollment.records, {})
        output = await self.dispatch(self.event([C.Plain("/dst")], user="999"))
        self.assertEqual(output, [])
        # Grant only the selected group; native access is checked before setup.
        settings["id_whitelist"].append("adapter:GroupMessage:789")
        output = await self.dispatch(self.event([C.Plain("/dst 启动本群 聊天播报 开")]))
        self.assertIn("已启用本群", output[-1])
        self.assertTrue(self.bot.allowed("adapter:GroupMessage:789"))
        self.assertFalse(self.bot.allowed("adapter:GroupMessage:999"))
        self.assertEqual(self.models, [])

    async def test_real_pipeline_nonadmin_cannot_enable_another_group(self):
        self.automatic_setup()
        output = await self.dispatch(self.event([C.Plain("/dst 启用本群")], user="999"))
        self.assertIn("仅允许 AstrBot 管理员", output[-1])
        self.bot.catalog.read.assert_not_awaited()
        self.assertEqual(self.bot.enrollment.records, {})
        self.assertEqual(self.models, [])

    async def test_real_group_leading_and_trailing_at_menus_never_use_model(self):
        for parts in ([C.At(qq="456"), C.Plain(" 菜单")], [C.Plain("菜单 "), C.At(qq="456")]):
            event = self.event(parts)
            output = await self.dispatch(event)
            self.assertTrue(event.is_stopped())
            self.assertIn("可用查询", output[-1])
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])

    async def test_bad_number_and_replaced_menu_reply_do_not_escape_to_model(self):
        await self.dispatch(self.event([C.At(qq="456"), C.Plain("菜单")]))
        first = self.bot.state.choices[self.bot.actor(self.event([])).key]["messageId"]
        await self.dispatch(self.event([C.At(qq="456"), C.Plain("菜单")]))
        output = await self.dispatch(self.event([C.Plain("99")]))
        self.assertIn("序号不在当前页", output[-1])
        output = await self.dispatch(self.event([C.Reply(id=first, sender_id="456"), C.Plain("1")]))
        self.assertIn("已被替换", output[-1])
        self.assertEqual(self.models, [])

    async def test_mixed_mode_does_not_consume_ordinary_unaddressed_group_chat(self):
        output = await self.dispatch(self.event([C.Plain("这个模组具体什么效果")]))
        self.assertEqual(output, [])
        self.assertEqual(self.models, [])
        self.assertEqual(self.panel.calls, [])

    async def test_menu_reopen_then_plain_number_and_page_are_owned_without_at(self):
        for _ in range(2):
            await self.dispatch(self.event([C.At(qq="456"), C.Plain("菜单")]))
        other = self.event([C.Plain("1")], user="999")
        self.assertEqual(await self.dispatch(other), [])
        selection = self.event([C.Plain("1")])
        output = await self.dispatch(selection)
        self.assertIn("可访问房间", output[-1])
        self.assertEqual(self.models, [])
        # A numeric choice on the new room menu continues to actual panel data.
        output = await self.dispatch(self.event([C.Plain("1")]))
        self.assertIn("运行中", output[-1])
        self.assertTrue(any(name == "api_listWorldStates" for name, _ in self.panel.calls))

    async def test_private_menu_and_reply_to_bot_wake_through_framework(self):
        output = await self.dispatch(self.event([C.Plain("菜单")], private=True))
        self.assertIn("可用查询", output[-1])
        output = await self.dispatch(
            self.event([C.Reply(id="555", sender_id="456"), C.Plain("菜单")])
        )
        self.assertIn("可用查询", output[-1])
        self.assertEqual(self.models, [])

    async def test_quoted_leave_notice_in_isolated_session_queries_inventory_without_model(self):
        from astrbot_plugin_dst_companion.state import Target

        session = "123_789"
        self.bot.config["allowed_sessions"].append("adapter:GroupMessage:" + session)
        self.bot.state.associate(
            ("adapter", "456", "adapter:GroupMessage:789"),
            "555",
            Target("r1", "KU_example", "示例玩家"),
            source=self.bot.connections.source(),
        )
        event = self.event(
            [C.Reply(id="555", sender_id="456"), C.At(qq="456"), C.Plain("查背包")], session=session
        )
        output = await self.dispatch(event)
        self.assertTrue(any("背包" in text for text in output))
        inventory = [
            args for name, args in self.panel.calls if name == "api_getRoomPlayerInventory"
        ]
        self.assertEqual(inventory[0]["path"]["playerId"], "KU_example")
        self.assertTrue(event.is_stopped())
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])

    async def test_untrusted_quote_does_not_reuse_a_previous_players_inventory(self):
        from astrbot_plugin_dst_companion.state import Target

        event = self.event([C.Reply(id="555", sender_id="999"), C.At(qq="456"), C.Plain("查背包")])
        actor = self.bot.actor(event)
        sequence = self.bot.state.begin(actor.key)
        self.bot.state.remember(actor.key, sequence, Target("r1", "KU_previous"), "此前查询")
        output = await self.dispatch(event)
        self.assertIn("未能确认引用中的玩家", output[-1])
        self.assertFalse(any(name == "api_getRoomPlayerInventory" for name, _ in self.panel.calls))
        self.assertEqual(self.models, [])

    async def test_legacy_quoted_notice_rechecks_original_and_reads_offline_inventory(self):
        import time

        from astrbot_plugin_dst_companion.broadcast import presence_text

        self.panel.candidates = [
            {**self.panel.candidates[0], "online": False, "presenceStatus": "offline"}
        ]
        text = presence_text("测试房间", "player.left", {"name": "示例玩家"}, "地面", {})
        event = self.event(
            [
                C.Reply(id="555", sender_id="456", message_str=text),
                C.At(qq="456"),
                C.Plain("查背包"),
            ]
        )
        self.bot.notifications.saved = {
            "adapter:GroupMessage:789": {
                "source": self.bot.connections.source(),
                "state": {
                    "deliveries": [
                        {"key": "r1/world/cursor", "at": time.time() - 1, "status": "sent"}
                    ]
                },
            }
        }
        original = {
            "message_id": 555,
            "message_type": "group",
            "group_id": 789,
            "sender": {"user_id": 456},
            "time": time.time(),
            "message": [{"type": "text", "data": {"text": text}}],
        }

        async def call_action(action, **kwargs):
            return original if action == "get_msg" else {"message_id": "receipt"}

        event.bot.call_action.side_effect = call_action
        output = await self.dispatch(event)
        self.assertTrue(any("存档快照" in text for text in output))
        resolution = [args for name, args in self.panel.calls if name == "api_resolveRoomPlayer"]
        self.assertEqual(resolution[0]["query"]["query"], "示例玩家")
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])

    async def test_chinese_quantity_grant_is_claimed_before_default_model_pipeline(self):
        from astrbot_plugin_dst_companion.engine import Reply

        self.ctx.astrbot_config["admins_id"] = ["123"]
        original = self.bot.engine.handle

        async def handled(actor, text, **kwargs):
            route = self.bot.engine.parse(actor, text)
            self.assertEqual(route.capability, "player.give_item")
            self.assertEqual(route.parameters, {"playerId": "示例玩家", "item": "肉丸", "count": 3})
            self.assertEqual(actor.role, "panel-manage")
            return Reply("matched", "固定发放入口已匹配（测试替身未执行写入）。")

        self.bot.engine.handle = handled
        try:
            event = self.event([C.At(qq="456"), C.Plain("给 示例玩家 三个肉丸")])
            output = await self.dispatch(event)
            self.assertIn("固定发放入口已匹配", output[-1])
            self.assertTrue(event.is_stopped())
            self.assertEqual(self.models, [])
            self.assertEqual(self.other_handlers, [])
            self.assertEqual(self.panel.calls, [])
        finally:
            self.bot.engine.handle = original

    async def test_unconfigured_group_prefix_reports_setup_without_exposing_data(self):
        event = self.event([C.Plain("/dst 菜单")], session="99999")
        output = await self.dispatch(event)
        self.assertIn("尚未启用", output[-1])
        self.assertEqual(self.panel.calls, [])
        self.assertEqual(self.models, [])

    async def test_chinese_quantity_spawn_uses_shortcut_before_model_pipeline(self):
        from astrbot_plugin_dst_companion.engine import Reply

        self.ctx.astrbot_config["admins_id"] = ["123"]

        async def handled(actor, text, **kwargs):
            intent = self.bot.engine.parse(actor, text)
            self.assertEqual(intent.capability, "player.spawn_entity")
            self.assertEqual(
                intent.parameters, {"playerId": "示例玩家", "entity": "座狼", "count": 3}
            )
            self.assertEqual(actor.role, "panel-manage")
            return Reply("matched", "已匹配受控生成入口（测试替身未执行）。")

        self.bot.engine.handle = handled
        event = self.event([C.At(qq="456"), C.Plain("在 示例玩家 附近生成三只座狼")])
        output = await self.dispatch(event)
        self.assertIn("已匹配受控生成入口", output[-1])
        self.assertTrue(event.is_stopped())
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])
        self.assertEqual(self.panel.calls, [])

    async def test_mixed_routes_complex_questions_to_model_but_quick_queries_remain_direct(self):
        event = self.event([C.At(qq="456"), C.Plain("这个模组具体什么效果")])
        await self.dispatch(event)
        self.assertEqual(self.models, [event])
        self.assertEqual(self.panel.calls, [])
        self.models.clear()
        output = await self.dispatch(self.event([C.At(qq="456"), C.Plain("1服信息")]))
        self.assertIn("运行中", output[-1])
        self.assertIn("在线 1 人", output[-1])
        self.assertEqual(self.models, [])

    async def test_template_commands_are_claimed_before_persona_and_models(self):
        self.automatic_setup()
        output = await self.dispatch(self.event([C.Plain("/dst 启用本群")]))
        self.assertIn("已启用本群", output[-1])
        self.bot.catalog.read.reset_mock()
        for command, expected in (
            ("/dst 模板 编辑 聊天播报 💬 {room_name}\n{lines}", "草稿"),
            ("/dst 模板 预览 聊天播报", "模拟预览"),
            ("/dst 模板 保存", "已保存"),
        ):
            event = self.event([C.Plain(command)])
            output = await self.dispatch(event)
            self.assertTrue(event.is_stopped())
            self.assertIn(expected, output[-1])
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])
        self.bot.catalog.read.assert_not_awaited()
        self.assertEqual(self.panel.calls, [])

    async def test_revive_is_claimed_by_plugin_before_model_and_persona(self):
        from test_v41 import Panel
        from test_workbench import recipe

        panel = Panel()
        panel.items = [recipe()]
        self.bot.gateway.transport = panel.transport
        # Explicit manager grants remain subject to the backend and native tools.
        self.ctx.astrbot_config["admins_id"] = ["123"]
        self.bot.policy.native = AsyncMock(return_value=True)
        event = self.event([C.At(qq="456"), C.Plain("复活玩家")])
        output = await self.dispatch(event)
        self.assertTrue(event.is_stopped())
        self.assertTrue(any("玩家昵称或 KU ID" in text for text in output))
        self.assertFalse(any("player_id" in text for text in output))
        self.assertEqual(panel.executions, 0)
        self.assertEqual(self.models, [])
        self.assertEqual(self.other_handlers, [])


if __name__ == "__main__":
    unittest.main()
