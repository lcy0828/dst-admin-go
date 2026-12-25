import json
import sys
import unittest
from pathlib import Path
from types import SimpleNamespace as NS

import httpx

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from astrbot_plugin_dst_companion.gateway import QueryError
from astrbot_plugin_dst_companion.private_connection import (
    PRIVATE_NAME,
    PrivateManager,
    PrivatePanel,
)


def config():
    return {"panel_url": "https://panel.invalid", "panel_token": "dstai_" + "fixture" * 5}


class PrivateConnectionTests(unittest.IsolatedAsyncioTestCase):
    def test_private_panel_accepts_copied_mcp_views_and_preserves_pagination(self):
        root = "https://panel.invalid/subpath"
        for suffix in ("", "/", "/mcp", "/mcp?view=tasks", "/mcp/?view=bot", "/mcp?view=all",
                       "/mcp?view=legacy", "/mcp?view=compact", "/mcp?pagination=on",
                       "/mcp?pagination=off&view=tasks", "/mcp?view=bot&pagination=off"):
            panel = PrivatePanel({**config(), "panel_url": root + suffix})
            expected = root + "/mcp?view=bot"
            if "pagination=" in suffix:
                expected += "&pagination=" + ("off" if "off" in suffix else "on")
            self.assertEqual(panel._mcp_server_config["url"], expected, suffix)
        for url in (
            "https://user@panel.invalid/mcp?view=tasks", "https://panel.invalid:bad/mcp",
            root + "?view=tasks", root + "/mcp?view=another", root + "/mcp?view=",
            root + "/mcp?view=tasks#fragment", root + "/mcp?view=tasks&redirect=elsewhere",
            root + "/mcp?view=tasks&view=bot", root + "/mcp?view=tasks&pagination=yes",
            root + "/mcp?pagination=off&pagination=off", root + "/mcp?token=example",
        ):
            with self.subTest(url=url), self.assertRaises(QueryError) as err:
                PrivatePanel({**config(), "panel_url": url})._mcp_server_config
            self.assertEqual(err.exception.code, "PANEL_ADDRESS_INVALID")

    async def test_old_panel_without_handshake_remains_usable_as_protocol_one(self):
        async def handler(request):
            value = json.loads(request.content)
            self.assertEqual(value["method"], "tools/list")
            return httpx.Response(200, json={"id": value["id"], "result": {"tools": [{"name": "api_listBotCapabilities", "inputSchema": {"type": "object"}}]}})

        panel = PrivatePanel(config())
        panel.protocol, panel.full_access = 2, True
        panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
        await panel.refresh()
        self.assertEqual(panel.protocol, 1)
        self.assertFalse(panel.full_access)
        self.assertEqual(panel.tools[0].name, "api_listBotCapabilities")
        await panel.close()

    async def test_private_directory_and_handshake_never_register_host_tools(self):
        calls = []

        async def handler(request):
            value = json.loads(request.content)
            calls.append(value["method"])
            if value["method"] == "tools/list":
                result = {
                    "tools": [{"name": "api_getBotProtocol", "inputSchema": {"type": "object"}}]
                }
            else:
                result = {
                    "content": [],
                    "structuredContent": {
                        "status": "succeeded",
                        "data": {
                            "httpStatus": 200,
                            "data": {
                                "protocolVersions": [1, 2],
                                "capabilityContractVersions": [1],
                                "profile": "panel-manage",
                                "features": ["task-tools"],
                            },
                        },
                    },
                }
            return httpx.Response(200, json={"jsonrpc": "2.0", "id": value["id"], "result": result})

        panel = PrivatePanel(config())
        panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
        host = NS(mcp_server_runtime_view={})
        manager = PrivateManager(host, panel)
        await panel.refresh()
        await panel.refresh()
        self.assertEqual(calls, ["tools/list", "tools/call"])
        self.assertEqual(panel.protocol, 2)
        self.assertTrue(panel.full_access)
        self.assertEqual(host.mcp_server_runtime_view, {})
        self.assertIn(PRIVATE_NAME, manager.mcp_server_runtime_view)
        await panel.close()

    async def test_no_redirect_no_write_replay_and_bounded_response(self):
        for outcome in ("redirect", "lost", "oversized", "wrong_id"):
            calls = []

            async def handler(request, calls=calls, outcome=outcome):
                calls.append(1)
                if outcome == "redirect":
                    return httpx.Response(302, headers={"location": "https://other.invalid"})
                if outcome == "lost":
                    raise httpx.ReadError("connection lost")
                if outcome == "oversized":
                    return httpx.Response(
                        200,
                        content=b" " * (2**21 + 1),
                        headers={"content-type": "application/json"},
                    )
                return httpx.Response(200, json={"id": "wrong", "result": {}})

            panel = PrivatePanel(config())
            panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
            with self.assertRaises((QueryError, httpx.ReadError)):
                await panel.call_tool("api_runBotCapability", {})
            self.assertEqual(len(calls), 1)
            await panel.close()

    async def test_key_change_during_response_cannot_reuse_old_authority(self):
        settings = config()

        async def handler(request):
            value = json.loads(request.content)
            settings["panel_token"] = "dstai_differentfixture"
            return httpx.Response(200, json={"id": value["id"], "result": {"tools": []}})

        panel = PrivatePanel(settings)
        panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
        with self.assertRaises(QueryError):
            await panel.refresh()
        self.assertEqual(panel.tools, [])
        await panel.close()


def handshake(info, calls=None):
    async def handler(request):
        value = json.loads(request.content)
        if calls is not None:
            calls.append(value["method"])
        if value["method"] == "tools/list":
            result = {"tools": [{"name": "api_getBotProtocol", "inputSchema": {"type": "object"}}]}
        else:
            result = {"content": [], "structuredContent": {"status": "succeeded", "data": {"httpStatus": 200, "data": info}}}
        return httpx.Response(200, json={"jsonrpc": "2.0", "id": value["id"], "result": result})

    return handler


class PanelRefusalTests(unittest.IsolatedAsyncioTestCase):
    async def test_gateway_is_negotiated_only_for_an_unrestricted_panel_key(self):
        base = {"protocolVersions": [1, 2], "capabilityContractVersions": [1],
                "features": ["task-tools", "companion-gateway-v1"]}
        for info, negotiated in (
            ({"profile": "panel-manage"}, True),
            ({"profile": "panel-manage", "roomIds": None, "roomId": ""}, True),
            # Older panels advertised the gateway to keys it then refused.
            ({"profile": "panel-manage", "roomIds": ["room-a"]}, False),
            ({"profile": "panel-manage", "roomId": "room-a"}, False),
            ({"profile": "game-manage", "roomIds": ["room-a"]}, False),
        ):
            panel = PrivatePanel(config())
            panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handshake({**base, **info})))
            await panel.refresh()
            with self.subTest(info=info):
                self.assertEqual("companion-gateway-v1" in panel.features, negotiated)
                self.assertIn("task-tools", panel.features)
                self.assertEqual(panel.full_access, info["profile"] == "panel-manage")
            await panel.close()

    async def test_room_role_keys_negotiate_scoped_group_access_without_delegation(self):
        base = {"protocolVersions": [1, 2], "capabilityContractVersions": [1],
                "features": ["room-role-grants-v1", "companion-gateway-v1"]}
        for profile in ("game-read", "game-manage", "panel-manage"):
            info = {**base, "profile": profile, "roomIds": ["room-a"]}
            panel = PrivatePanel(config())
            panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handshake(info)))
            await panel.refresh()
            self.assertTrue(panel.role_access)
            self.assertFalse(panel.full_access)
            self.assertNotIn("companion-gateway-v1", panel.features)
            info["roomIds"] = []
            panel.until = 0
            with self.assertRaises(QueryError):
                await panel.refresh()
            self.assertFalse(panel.role_access or panel.full_access)
            self.assertEqual(panel.features, [])
            await panel.close()

    async def test_admission_refusals_are_not_reported_as_a_lost_connection(self):
        for status, body, code in (
            (429, "AI_BUSY\n", "AI_BUSY"),
            (503, "AI_DISABLED\n", "AI_DISABLED"),
            (502, "<html>Bad Gateway</html>", "PANEL_DISCONNECTED"),
            (401, "AI_AUTH_INVALID\n", "PANEL_CREDENTIAL_REJECTED"),
        ):
            async def handler(request, status=status, body=body):
                return httpx.Response(status, text=body)

            panel = PrivatePanel(config())
            panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
            with self.subTest(status=status), self.assertRaises(QueryError) as error:
                await panel.rpc("tools/call", {"name": "api_listRooms", "arguments": {}}, 5)
            self.assertEqual(error.exception.code, code)
            await panel.close()

    async def test_confirmation_route_keeps_the_panel_refusal(self):
        preview = "0" * 8 + "-0000-4000-8000-" + "0" * 12
        arguments = {"path": {"roomId": "room-a", "previewId": preview}}
        for status, payload, code in (
            (403, {"error": {"code": "AI_REQUEST_FAILED", "message": "AI_DENIED"}}, "AI_DENIED"),
            (429, {"error": {"code": "AI_REQUEST_FAILED", "message": "AI_BUSY"}}, "AI_BUSY"),
            (403, {"error": {"code": "AI_SCOPE_DENIED", "message": "此密钥不允许访问该功能或房间"}}, "AI_SCOPE_DENIED"),
            (401, {"error": {"code": "AI_AUTH_INVALID", "message": "接入密钥无效"}}, "PANEL_CREDENTIAL_REJECTED"),
            (409, {"error": {"code": "PREVIEW_EXPIRED", "message": "expired"}}, "API_FAILED"),
            (500, "not json", "API_FAILED"),
        ):
            async def handler(request, status=status, payload=payload):
                if isinstance(payload, str):
                    return httpx.Response(status, text=payload)
                return httpx.Response(status, json=payload)

            panel = PrivatePanel(config())
            panel.http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
            with self.subTest(status=status, code=code), self.assertRaises(QueryError) as error:
                await panel.confirmation_request("api_executeRoomTeleport", arguments, 5)
            self.assertEqual(error.exception.code, code)
            await panel.close()
