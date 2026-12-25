"""One private stateless connection; never registers privileged tools with AstrBot."""

import asyncio
import json
import re
import time
import uuid
from datetime import datetime
from types import SimpleNamespace
from urllib.parse import quote, urlsplit, urlunsplit

import httpx

from .configuration import fingerprint
from .gateway import QueryError, panel_error, unpack
from .streams import listing_options
from .version import VERSION

PRIVATE_NAME = "__dst_private_panel__"
DELIVERY_STATES = frozenset({"none", "sent", "not_sent", "unknown", "sending", "expired"})
LEGACY_MOVEMENT = frozenset({
    "workbench.teleport_player", "workbench.relocate_players",
    "workbench.teleport_to_nearest_entity",
})


async def error_text(response, limit=4096):
    chunks, size = [], 0
    async for chunk in response.aiter_bytes():
        chunks.append(chunk)
        size += len(chunk)
        if size >= limit:
            break
    return b"".join(chunks)[:limit].decode("utf-8", "replace")


def rest_failure(status, text):
    """Keep the panel's own refusal; only a rejected key is a credential problem."""
    try:
        failure = json.loads(text).get("error") or {}
    except (ValueError, AttributeError):
        failure = {}
    code, message = str(failure.get("code", "")), str(failure.get("message", ""))
    if status == 401:
        return QueryError("PANEL_CREDENTIAL_REJECTED")
    if code == "AI_REQUEST_FAILED":  # the message carries the actual reason
        return panel_error(message, "API_FAILED")
    if re.fullmatch(r"AI_[A-Z][A-Z0-9_]{0,60}", code):
        return QueryError(code, message=message[:300])
    return QueryError("PANEL_CREDENTIAL_REJECTED" if status == 403 else "API_FAILED")


class PrivatePanel:
    def __init__(self, config):
        self.config = config
        self.http = None
        self.protocol = 1
        self.full_access = False
        self.role_access = False
        self.features = []
        self.self_only_rooms = frozenset()
        self.self_enabled_rooms = None
        self.tools = []
        self.session = self
        self.lock = asyncio.Lock()
        self.identity = ""
        self.until = 0

    @property
    def configured(self):
        return bool(str(self.config.get("panel_url", "")).strip())

    @property
    def _mcp_server_config(self):
        try:
            base = urlsplit(str(self.config.get("panel_url", "")).strip())
            path = base.path.rstrip("/")
            options = listing_options(base.query, private=True)
            if (base.scheme not in {"http", "https"} or not base.hostname or base.port == 0
                    or base.username is not None or base.password is not None or base.fragment
                    or options and not path.endswith("/mcp")):
                raise ValueError("invalid private panel address")
        except ValueError:
            raise QueryError("PANEL_ADDRESS_INVALID") from None
        query = "view=bot"
        if "pagination" in options:
            query += "&pagination=" + options["pagination"]
        if not path.endswith("/mcp"):
            path += "/mcp"
        token = str(self.config.get("panel_token", ""))
        if not token.startswith("dstai_") or len(token) > 100 or any(c in token for c in "\r\n"):
            raise QueryError("PANEL_CREDENTIAL_REQUIRED")
        return {
            "url": urlunsplit((base.scheme, base.netloc, path, query, "")),
            "headers": {"Authorization": "Bearer " + token},
            "active": True,
        }

    async def rpc(self, method, params, timeout):
        config = self._mcp_server_config
        identity = fingerprint(config)
        request = uuid.uuid4().hex
        headers = {
            **config["headers"],
            "Accept": "application/json, text/event-stream",
            "MCP-Protocol-Version": "2025-06-18",
        }
        if self.http is None:
            self.http = httpx.AsyncClient(
                follow_redirects=False, limits=httpx.Limits(max_connections=4)
            )
        async with self.http.stream(
            "POST",
            config["url"],
            headers=headers,
            timeout=timeout,
            json={"jsonrpc": "2.0", "id": request, "method": method, "params": params},
        ) as response:
            if response.status_code != 200:
                if response.status_code in {401, 403}:
                    raise QueryError("PANEL_CREDENTIAL_REJECTED")
                # The panel refuses admission in plain text (AI_BUSY, AI_DISABLED).
                # Anything else, such as a proxy error page, is a lost connection.
                raise panel_error(await error_text(response, 256), "PANEL_DISCONNECTED")
            if "application/json" not in response.headers.get("content-type", ""):
                raise QueryError("MCP_RESPONSE_INVALID")
            chunks, size = [], 0
            async for chunk in response.aiter_bytes():
                size += len(chunk)
                if size > 2 << 20:
                    raise QueryError("RESULT_TOO_LARGE")
                chunks.append(chunk)
        value = json.loads(b"".join(chunks))
        if (
            not isinstance(value, dict)
            or value.get("id") != request
            or "error" in value
            or "result" not in value
        ):
            raise QueryError("MCP_RESPONSE_INVALID")
        if identity != fingerprint(self._mcp_server_config):
            raise QueryError("CONFIG_CHANGED")
        return value["result"]

    def _invalidate(self):
        self.tools, self.until, self.identity = [], 0, ""
        self.protocol, self.full_access, self.role_access, self.features = 1, False, False, []
        # Keep the last privacy restrictions until a successful handshake.

    async def refresh(self, *, force=False):
        async with self.lock:
            try:
                identity = fingerprint(self._mcp_server_config)
                if not force and identity == self.identity and time.monotonic() < self.until:
                    return
                if identity != self.identity:
                    self._invalidate()
                await self._refresh(identity)
            except BaseException:
                self._invalidate()
                raise

    async def _refresh(self, identity):
        from mcp.types import Tool

        rows, cursors, params = [], set(), {}
        async with asyncio.timeout(10):
            for _ in range(8):
                result = await self.rpc("tools/list", params, 8)
                page = result.get("tools")
                if not isinstance(page, list) or len(page) > 512:
                    raise QueryError("CAPABILITY_INCOMPATIBLE")
                rows.extend(Tool.model_validate(v) for v in page)
                if len(rows) > 512 or len({v.name for v in rows}) != len(rows):
                    raise QueryError("CAPABILITY_INCOMPATIBLE")
                cursor = result.get("nextCursor")
                if not cursor:
                    break
                if not isinstance(cursor, str) or len(cursor) > 2048 or cursor in cursors:
                    raise QueryError("CAPABILITY_INCOMPATIBLE")
                cursors.add(cursor)
                params = {"cursor": cursor}
            else:
                raise QueryError("CAPABILITY_INCOMPATIBLE")
        if identity != fingerprint(self._mcp_server_config):
            raise QueryError("CONFIG_CHANGED")
        protocol, features, scoped = 1, [], False
        protected, enabled = [], None
        if any(t.name == "api_getBotProtocol" for t in rows):
            info = unpack(await self.call_tool("api_getBotProtocol", {}))
            versions = info.get("protocolVersions", [])
            common = [v for v in (1, 2) if v in versions]
            if not common or 1 not in info.get("capabilityContractVersions", []):
                raise QueryError("CAPABILITY_INCOMPATIBLE")
            protocol = max(common)
            features = [v for v in info.get("features", []) if isinstance(v, str)][:32]
            scoped = "room-role-grants-v1" in features
            rooms = info.get("roomIds")
            if scoped and (
                info.get("profile") not in {"game-read", "game-manage", "panel-manage"}
                or not isinstance(rooms, list) or not 1 <= len(rooms) <= 64
                or not all(isinstance(room, str) and room for room in rooms)
            ):
                raise QueryError("CAPABILITY_INCOMPATIBLE")
            full_access = info.get("profile") == "panel-manage" and not scoped
            if not full_access or info.get("roomIds") or info.get("roomId"):
                # The gateway delegates only for an unrestricted panel key.
                # Older panels advertised it to every key; negotiating it
                # there sends each shortcut read to a route that refuses it.
                features = [v for v in features if v not in {
                    "companion-gateway-v1", "player-self-v1", "player-self-check-v1",
                }]
            if "player-self-v1" in features:
                protected, enabled = info.get("selfOnlyRoomIds"), info.get("selfEnabledRoomIds")
                protected = [] if protected is None else protected
                enabled = [] if enabled is None else enabled
                if any(not isinstance(values, list) or len(values) > 4096
                       or not all(isinstance(v, str) and 0 < len(v) <= 255 for v in values)
                       for values in (protected, enabled)):
                    raise QueryError("CAPABILITY_INCOMPATIBLE")
                enabled = frozenset(enabled).union(protected)
        else:
            # Older panels have no handshake. Their own API authorization remains final.
            full_access = all(
                any(t.name == n for t in rows)
                for n in ("api_runBotCapability", "api_listRoomRuntimeEvents")
            )
        if identity != fingerprint(self._mcp_server_config):
            raise QueryError("CONFIG_CHANGED")
        # No await between publishing the verified fields. Readers never see
        # an empty directory or half-negotiated grants during renewal.
        self.protocol, self.full_access, self.role_access, self.features = protocol, full_access, scoped, features
        self.self_only_rooms = frozenset(protected)
        self.self_enabled_rooms = enabled
        ttl = 15 if "player-self-v1" in self.features else 60
        self.tools, self.identity, self.until = rows, identity, time.monotonic() + ttl

    async def generic_request(self, payload, timeout):
        """Trusted actor envelope is constructed by plugin code, never the model."""
        data = await self._post("/api/v2/bot/gateway", payload, timeout,
                                write=payload.get("mode") in {"run", "execute"})
        return SimpleNamespace(isError=False, structuredContent={"status": "succeeded", "data": data})

    async def player_self(self, room, body, key, timeout=17):
        # Only trusted, addressed QQ messages may use this route. No MCP tool.
        if (not self.full_access or "player-self-v1" not in self.features
                or self.identity != fingerprint(self._mcp_server_config)
                or not isinstance(room, str) or not room or room in {".", ".."} or len(room) > 255):
            raise QueryError("PERMISSION_DENIED")
        write = body["action"] in {"challenge", "verify", "apply", "unlink", "cancel"}
        path = "/api/v2/rooms/" + quote(room, safe="") + "/bot/player-self"
        data = await self._post(path, body, timeout, write=write, key=key)
        if not isinstance(data, dict):
            raise QueryError("RESULT_UNCERTAIN" if write else "MCP_RESPONSE_INVALID")
        return data

    async def report_check(self, room, key, *, queries, broadcast, maintenance, chat, delivery, private):
        """The check route only accepts a fixed summary. Never send a QQ identity or an event."""
        if (not self.full_access or "player-self-check-v1" not in self.features
                or self.identity != fingerprint(self._mcp_server_config) or time.monotonic() >= self.until
                or not isinstance(room, str) or not room or room in {".", ".."} or len(room) > 255):
            raise QueryError("PERMISSION_DENIED")
        if (not key or any(type(flag) is not bool for flag in (queries, broadcast, maintenance, chat))
                or delivery not in DELIVERY_STATES or private not in DELIVERY_STATES):
            raise QueryError("PARAMETER_INVALID")
        path = "/api/v2/rooms/" + quote(room, safe="") + "/bot/player-self/check"
        data = await self._post(path, {
            "pluginVersion": VERSION,
            "queriesEnabled": queries,
            "broadcastEnabled": broadcast,
            "maintenanceEnabled": maintenance,
            "chatEnabled": chat,
            "lastDelivery": delivery,
            "privateDelivery": private,
        }, 4, write=True, key=key)
        try:
            if datetime.fromisoformat(data["receivedAt"]).tzinfo is None:
                raise ValueError("missing timezone")
        except (TypeError, KeyError, ValueError) as error:
            raise QueryError("RESULT_UNCERTAIN") from error

    async def _post(self, path, payload, timeout, *, write, key=None):
        config = self._mcp_server_config
        identity = fingerprint(config)
        base = urlsplit(config["url"])
        url = urlunsplit((base.scheme, base.netloc, base.path.removesuffix("/mcp") + path, "", ""))
        headers = config["headers"]
        if key:
            headers = {**headers, "Idempotency-Key": key}
        if self.http is None:
            self.http = httpx.AsyncClient(follow_redirects=False, limits=httpx.Limits(max_connections=4))
        # No retry, including disconnects after a write might have been accepted.
        try:
            async with self.http.stream("POST", url, headers=headers,
                                        json=payload, timeout=timeout) as response:
                chunks, size = [], 0
                async for chunk in response.aiter_bytes():
                    size += len(chunk)
                    if size > 256 << 10:
                        raise QueryError("RESULT_TOO_LARGE")
                    chunks.append(chunk)
                value = json.loads(b"".join(chunks))
                if not isinstance(value, dict):
                    raise ValueError("invalid response envelope")
                if response.status_code != 200 or value.get("error"):
                    failure = value.get("error") or {}
                    raise QueryError(failure.get("code", "API_FAILED"),
                                     message=failure.get("message", ""), details=failure.get("details"))
        except (httpx.TransportError, TimeoutError) as error:
            raise QueryError("RESULT_UNCERTAIN" if write
                             else "QUERY_TIMEOUT") from error
        except (ValueError, TypeError) as error:
            raise QueryError("RESULT_UNCERTAIN" if write
                             else "MCP_RESPONSE_INVALID") from error
        if identity != fingerprint(self._mcp_server_config):
            raise QueryError("CONFIG_CHANGED")
        return value.get("data")

    async def generic_resource(self, payload, timeout=15):
        config = self._mcp_server_config
        identity = fingerprint(config)
        base = urlsplit(config["url"])
        url = urlunsplit((base.scheme, base.netloc,
                         base.path.removesuffix("/mcp") + "/api/v2/bot/gateway", "", ""))
        if self.http is None:
            self.http = httpx.AsyncClient(follow_redirects=False, limits=httpx.Limits(max_connections=4))
        async with self.http.stream("POST", url, headers=config["headers"], json=payload, timeout=timeout) as response:
            if response.status_code != 200:
                raise QueryError("RESOURCE_UNAVAILABLE")
            kind = response.headers.get("content-type", "").split(";", 1)[0]
            if kind not in {"image/png", "image/jpeg", "image/webp", "application/zip", "application/octet-stream",
                            "application/pdf", "application/json", "text/plain", "text/csv"}:
                raise QueryError("RESOURCE_TYPE_UNSUPPORTED", message="当前聊天适配器不支持此资源类型；文件或事件流尚未下载、未发送。")
            from email.message import Message
            header = Message()
            header["content-disposition"] = response.headers.get("content-disposition", "")
            filename = header.get_filename() or "查询结果"
            chunks, size = [], 0
            async for chunk in response.aiter_bytes():
                size += len(chunk)
                if size > 4 << 20:
                    raise QueryError("RESOURCE_TOO_LARGE")
                chunks.append(chunk)
        if identity != fingerprint(self._mcp_server_config):
            raise QueryError("CONFIG_CHANGED")
        return {"data": b"".join(chunks), "contentType": kind, "name": filename}

    async def confirmation_request(self, name, arguments, timeout):
        # The master credential stays in this trusted plugin transport. Models
        # only see guarded facades; native MCP cannot call this approval route.
        from urllib.parse import quote
        config = self._mcp_server_config
        base = urlsplit(config["url"])
        path = arguments.get("path", {})
        room, preview = path.get("roomId"), path.get("previewId")
        if not isinstance(room, str) or not room or len(room) > 255:
            raise QueryError("PARAMETER_INVALID")
        body = arguments.get("body", {})
        if name == "api_runBotCapability" and (
            path.get("capabilityId") in LEGACY_MOVEMENT or
            isinstance(path.get("capabilityId"),str) and re.fullmatch(r"workbench\.[a-z][a-z0-9_]{0,63}",path["capabilityId"])
            and body.get("parameters",{}).get("phase") in {"execute","cancel"}
            and isinstance(body.get("parameters",{}).get("preview_id"),str)
            and re.fullmatch(r"[a-f0-9-]{36}",body["parameters"]["preview_id"])
        ):
            # Only the trusted engine reaches this adapter, after rechecking the
            # actual group member and consuming their confirmation message.
            suffix = "/bot/actions/" + path["capabilityId"]
            request_id = arguments.get("requestId")
            if not isinstance(request_id, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._:-]{7,127}", request_id):
                raise QueryError("PARAMETER_INVALID")
        elif name in {"api_executeRoomTeleport", "api_cancelRoomTeleport"}:
            if body or not isinstance(preview, str) or not re.fullmatch(r"[a-f0-9-]{36}", preview):
                raise QueryError("PARAMETER_INVALID")
            action = "execute" if name == "api_executeRoomTeleport" else "cancel"
            suffix = "/teleport-previews/" + preview + "/" + action
            request_id = "teleport-" + preview + "-" + action
        else:
            raise QueryError("PERMISSION_DENIED")
        url = urlunsplit((base.scheme, base.netloc, base.path.removesuffix("/mcp") + "/api/v2/rooms/" + quote(room, safe="") + suffix, "", ""))
        identity = fingerprint(config)
        if self.http is None:
            self.http = httpx.AsyncClient(follow_redirects=False, limits=httpx.Limits(max_connections=4))
        async with self.http.stream("POST", url, headers={**config["headers"], "Idempotency-Key": request_id}, json=body, timeout=timeout) as response:
            if response.status_code != 200:
                raise rest_failure(response.status_code, await error_text(response))
            chunks, size = [], 0
            async for chunk in response.aiter_bytes():
                size += len(chunk)
                if size > 65536:
                    raise QueryError("RESULT_TOO_LARGE")
                chunks.append(chunk)
        value = json.loads(b"".join(chunks))
        if identity != fingerprint(self._mcp_server_config):
            raise QueryError("CONFIG_CHANGED")
        if value.get("error") or not isinstance(value.get("data"), dict):
            raise QueryError("API_FAILED")
        # Preserve the MCP transport envelope; the nested business result may
        # itself be partial, running or uncertain.
        data = {"status":"succeeded", "data":value["data"]}
        return {"content":[{"type":"text","text":json.dumps(data)}],"structuredContent":data}

    async def call_tool(self, name, arguments, read_timeout_seconds=None):
        from mcp.types import CallToolResult

        seconds = read_timeout_seconds.total_seconds() if read_timeout_seconds else 18
        if name in {"api_executeRoomTeleport", "api_cancelRoomTeleport"} or (
            name == "api_runBotCapability" and (
                arguments.get("path", {}).get("capabilityId") in LEGACY_MOVEMENT or
                str(arguments.get("path",{}).get("capabilityId","")).startswith("workbench.")
                and arguments.get("body",{}).get("parameters",{}).get("phase") in {"execute","cancel"}
            )
        ):
            return CallToolResult.model_validate(await self.confirmation_request(name, arguments, seconds))
        # No retry here, including transport loss after a management request.
        return CallToolResult.model_validate(
            await self.rpc(
                "tools/call",
                {"name": name, "arguments": arguments},
                seconds,
            )
        )

    async def close(self):
        if self.http is not None:
            await self.http.aclose()


class PrivateManager:
    """Plugin-only view over the host manager; private tools never enter host registration."""

    def __init__(self, host, private):
        self.host, self.private = host, private

    @property
    def mcp_server_runtime_view(self):
        if not self.private.configured:
            return self.host.mcp_server_runtime_view
        return {
            **self.host.mcp_server_runtime_view,
            PRIVATE_NAME: SimpleNamespace(client=self.private),
        }

    def __getattr__(self, name):
        return getattr(self.host, name)
