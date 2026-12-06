"""Panel refusals stay distinct from unconfirmed writes, and the journal ages out."""

import copy
import sys
import time
import unittest
from pathlib import Path
from types import SimpleNamespace as NS

sys.path.insert(0, str(Path(__file__).resolve().parent))
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from test_companion import actor, mcp

from astrbot_plugin_dst_companion.capabilities import Directory
from astrbot_plugin_dst_companion.engine import ERRORS
from astrbot_plugin_dst_companion.gateway import PANEL_REJECTIONS, Gateway, QueryError, unpack
from astrbot_plugin_dst_companion.jobs import JOURNAL_LIMIT, Actions, compact
from astrbot_plugin_dst_companion.state import Target

ITEM = {"id": "room.restart", "title": "重启房间", "category": "management", "access": "write",
        "contractVersion": 1, "schemaRevision": "fixture", "resultKind": "job",
        "nativeTools": ["api_runRoomAction"],
        "parameters": {"type": "object", "properties": {}, "required": [], "additionalProperties": False}}


def tool_error(text):
    """What the panel's MCP endpoint returns for an error from a tool."""
    return NS(isError=True, content=[NS(type="text", text=text)])


def result(request_id, status="succeeded"):
    done = status == "succeeded"
    return mcp({"requestId": request_id, "capabilityId": "room.restart", "roomId": "r1", "status": status,
                "complete": done, "resultKind": "job", "executionOutcome": "confirmed" if done else "unconfirmed",
                "mayHaveExecuted": True, "nextAction": "none" if done else "read_original", "jobId": "job-1",
                "data": {"id": "job-1", "status": "succeeded" if done else "running", "outcome": "full" if done else ""}})


def manager(message="message-1"):
    who = actor(role="game-manage")
    who.event.message_obj.message_id = message
    return who


def harness(transport, records=None):
    journal = {} if records is None else records

    async def load():
        return copy.deepcopy(journal)

    async def save(rows):
        rows = copy.deepcopy(rows)
        journal.clear()
        journal.update(rows)

    async def authorize(*_):
        return None

    gateway = Gateway(transport, authorize)
    directory = Directory(gateway)
    # The capability was already discovered; only the write itself is under test.
    directory.cache[manager().read_projection] = {
        "revision": "fixture", "items": [ITEM], "checked": directory.clock(), "protocolVersion": 1}
    return Actions(gateway, load, save, directory=directory), journal, directory


class PanelErrorTests(unittest.TestCase):
    def test_tool_error_keeps_the_panel_code_and_detail(self):
        for text, code, detail in (
            ("AI_BUSY", "AI_BUSY", ""),
            ("AI_INVALID: capability parameters: count", "AI_INVALID", "capability parameters: count"),
            ("AI_RESULT_PERSISTENCE_FAILED: inspect task before retry", "AI_RESULT_PERSISTENCE_FAILED", "inspect task before retry"),
            ("context deadline exceeded", "MCP_TOOL_FAILED", ""),
            ("", "MCP_TOOL_FAILED", ""),
        ):
            with self.subTest(text=text), self.assertRaises(QueryError) as error:
                unpack(tool_error(text))
            self.assertEqual((error.exception.code, error.exception.message), (code, detail))
        self.assertEqual(unpack(NS(isError=False, structuredContent={"status": "succeeded", "data": {"ok": 1}})), {"ok": 1})

    def test_every_refusal_has_a_user_message_and_post_dispatch_errors_are_not_refusals(self):
        self.assertFalse(PANEL_REJECTIONS - set(ERRORS))
        self.assertFalse({"AI_RESULT_UNCERTAIN", "AI_RESULT_PERSISTENCE_FAILED", "AI_UNAVAILABLE", "AI_FAILED", "MCP_TOOL_FAILED"} & PANEL_REJECTIONS)
        self.assertIn("AI_FAILED", ERRORS)
        self.assertIn("ACTION_JOURNAL_FULL", ERRORS)


class RejectedWriteTests(unittest.IsolatedAsyncioTestCase):
    async def test_panel_refusal_is_reported_as_not_executed_and_never_resent(self):
        for code in ("AI_BUSY", "AI_DENIED", "AI_CONFLICT", "AI_INVALID: capability parameters: count"):
            sent = []

            async def transport(name, args, timeout, write, code=code, sent=sent):
                if name == "api_listBotCapabilities":  # reloaded after a revision conflict
                    return mcp({"protocolVersion": 1, "revision": "next", "items": [ITEM], "nextCursor": ""})
                sent.append(name)
                return tool_error(code)

            actions, journal, _ = harness(transport)
            with self.subTest(code=code):
                with self.assertRaises(QueryError) as error:
                    await actions.submit_capability(manager(), ITEM, Target("r1"), {}, time.monotonic() + 5)
                self.assertEqual(error.exception.code, code.split(":")[0])
                record = next(iter(journal.values()))
                self.assertEqual((record["state"], record["rejection"]), ("not_submitted", code.split(":")[0]))
                self.assertFalse(record["data"]["mayHaveExecuted"])
                # The same platform message delivered again reads the refusal.
                text = await actions.submit_capability(manager(), ITEM, Target("r1"), {}, time.monotonic() + 5)
                self.assertIn("游戏没有被修改", text)
                self.assertEqual(sent, ["api_runBotCapability"])

    async def test_unclassified_and_post_dispatch_errors_remain_unconfirmed(self):
        for text in ("AI_RESULT_UNCERTAIN", "AI_RESULT_PERSISTENCE_FAILED: inspect task before retry", "context canceled"):
            async def transport(name, args, timeout, write, text=text):
                return tool_error(text)

            actions, journal, _ = harness(transport)
            with self.subTest(text=text):
                with self.assertRaises(QueryError) as error:
                    await actions.submit_capability(manager(), ITEM, Target("r1"), {}, time.monotonic() + 5)
                self.assertEqual(error.exception.code, "RESULT_UNCERTAIN")
                self.assertEqual(next(iter(journal.values()))["state"], "uncertain")

    async def test_revision_conflict_reloads_the_directory_for_the_next_request(self):
        async def transport(name, args, timeout, write):
            return tool_error("AI_CONFLICT")

        actions, _, directory = harness(transport)
        who = manager()
        directory.seed(who, ITEM)
        self.assertIsNotNone(directory.lookup(who, "room.restart"))
        with self.assertRaises(QueryError):
            await actions.submit_capability(who, ITEM, Target("r1"), {}, time.monotonic() + 5)
        self.assertIsNone(directory.lookup(who, "room.restart"))


class JournalRetentionTests(unittest.IsolatedAsyncioTestCase):
    def test_only_confirmed_final_records_are_released(self):
        now = 1_000_000_000
        day = 86400
        records = {
            "old-done": {"state": "terminal", "createdAt": now - 8 * day},
            "old-unsent": {"state": "not_submitted", "createdAt": now - 8 * day},
            "old-unconfirmed": {"state": "uncertain", "createdAt": now - 90 * day},
            "old-expired-watch": {"state": "tracking_expired", "createdAt": now - 90 * day},
            "recent-done": {"state": "terminal", "createdAt": now - 2 * day},
        }
        self.assertEqual(set(compact(records, now)), {"old-unconfirmed", "old-expired-watch", "recent-done"})
        # Full: release the oldest results confirmed over an hour ago, one slot only.
        full = {f"done-{i}": {"state": "terminal", "createdAt": now - 2 * 3600 + i} for i in range(JOURNAL_LIMIT)}
        kept = compact(full, now)
        self.assertEqual(len(kept), JOURNAL_LIMIT - 1)
        self.assertNotIn("done-0", kept)
        # Results from the last hour and unconfirmed records never make room.
        fresh = {f"done-{i}": {"state": "terminal", "createdAt": now - 60} for i in range(JOURNAL_LIMIT)}
        self.assertEqual(len(compact(fresh, now)), JOURNAL_LIMIT)
        pending = {f"open-{i}": {"state": "uncertain", "createdAt": now - 90 * day} for i in range(JOURNAL_LIMIT)}
        self.assertEqual(len(compact(pending, now)), JOURNAL_LIMIT)

    async def test_completed_operations_no_longer_exhaust_the_journal(self):
        async def transport(name, args, timeout, write):
            return result(args["requestId"])

        old = time.time() - 2 * 3600
        records = {f"done-{i}": {"state": "terminal", "createdAt": old + i, "requestId": f"r-{i}"} for i in range(JOURNAL_LIMIT)}
        actions, journal, _ = harness(transport, records)
        await actions.submit_capability(manager(), ITEM, Target("r1"), {}, time.monotonic() + 5)
        self.assertEqual(len(journal), JOURNAL_LIMIT)
        self.assertNotIn("done-0", journal)

    async def test_unconfirmed_records_still_block_and_are_kept(self):
        sent = []

        async def transport(name, args, timeout, write):
            sent.append(name)
            return result(args["requestId"])

        records = {f"open-{i}": {"state": "uncertain", "createdAt": 0, "requestId": f"r-{i}"} for i in range(JOURNAL_LIMIT)}
        actions, journal, _ = harness(transport, records)
        with self.assertRaises(QueryError) as error:
            await actions.submit_capability(manager(), ITEM, Target("r1"), {}, time.monotonic() + 5)
        self.assertEqual(error.exception.code, "ACTION_JOURNAL_FULL")
        self.assertEqual((len(journal), sent), (JOURNAL_LIMIT, []))

    async def test_reading_a_confirmed_result_settles_its_record(self):
        replies = iter(["running", "succeeded"])

        async def transport(name, args, timeout, write):
            request = args.get("requestId") or args["path"]["requestId"]
            return result(request, next(replies) if name == "api_runBotCapability" else "succeeded")

        actions, journal, directory = harness(transport)
        who = manager()
        await actions.submit_capability(who, ITEM, Target("r1"), {}, time.monotonic() + 5)
        self.assertEqual(next(iter(journal.values()))["state"], "received")
        text = await actions.latest(who, "r1", time.monotonic() + 5)
        self.assertEqual(next(iter(journal.values()))["state"], "terminal")
        self.assertTrue(text)


if __name__ == "__main__":
    unittest.main()
