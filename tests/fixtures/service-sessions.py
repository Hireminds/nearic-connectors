"""Run the built CLI against a built Nearic Service, TLS and disposable PostgreSQL.

python3 -B tests/fixtures/service-sessions.py /path/to/nearic ../nearic-service [previous-cli]
Requires Docker, Node, OpenSSL and the service's test dependencies. Uses synthetic
accounts and simulated device sync. Never contacts the public Nearic service.
"""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import select
import socket
import sqlite3
import subprocess
import sys
from threading import Thread
import time
import unittest


def tunnel(port):
    # Preserve the real signed HTTPS origin, without changing system DNS.
    class Connect(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_CONNECT(self):
            if self.path != "nearic.fixture.test:443":
                return self.send_error(403)
            with socket.create_connection(("127.0.0.1", port), timeout=10) as upstream:
                self.send_response(200)
                self.end_headers()
                peers = {self.connection: upstream, upstream: self.connection}
                while ready := select.select(list(peers), [], [], 15)[0]:
                    for src in ready:
                        data = src.recv(65536)
                        if not data:
                            return
                        peers[src].sendall(data)

    return ThreadingHTTPServer(("127.0.0.1", 0), Connect)


def run(binary, service, previous):
    sys.path.insert(0, str(service / "tests" / "service"))
    import test_connector_pilot as pilot

    class Client(pilot.ConnectorPilotTest):
        def setUp(self):
            super().setUp()
            self.owner = self.personal_owner(pilot.ACCOUNT_A)
            self.binary = binary
            proxy = tunnel(self.proxy_port)
            Thread(target=proxy.serve_forever, daemon=True).start()
            self.addCleanup(proxy.server_close)
            self.addCleanup(proxy.shutdown)
            self.env = dict(HOME=str(self.credential_directory), PATH="/usr/bin:/bin",
                            NEARIC_ORIGIN=pilot.ORIGIN, HTTPS_PROXY=f"http://127.0.0.1:{proxy.server_port}",
                            NEARIC_CA_FILE=str(self.credential_directory / "certificate.pem"))

        def invoke(self, chat, expected, *args, profile="host"):
            env = self.env.copy()
            if chat:
                env.update(NEARIC_CONTEXT_PROFILE=profile, NEARIC_CONTEXT_ID=chat)
            result = subprocess.run([self.binary, *args, "--json"], env=env, cwd=self.credential_directory,
                                    timeout=30, check=True, capture_output=True)
            reply = json.loads(result.stdout)
            self.assertIn(reply["outcome"], expected.split(), (args[0], reply["outcome"]))
            return reply

        def approve(self, prompt):
            code = prompt["userCode"]
            status, view = self.owner("/oauth/device?user_code=" + code)
            self.assertEqual(status, 200)
            self.assertEqual(view["scope"], pilot.PING_SCOPE if self.binary == previous else "nearic:sessions")
            fields = dict(user_code=code, decision="approved", confirmation=view["confirmation"])
            self.assertEqual(self.owner("/oauth/device", fields)[0], 200)
            time.sleep(prompt["retryAfterMs"] / 1000 + .15)

        def enroll(self):
            prompt = self.invoke("one", "authorization_pending", "connect", "--session", "first")
            self.approve(prompt)
            return self.invoke("one", "connected", "continue", "--request-id", prompt["requestId"])

        def test_contract_examples(self):
            # Replay the service-owned cases through the public CLI. The host
            # receives only local addresses. CLI generates all wire IDs itself.
            self.approve(self.invoke(None, "authorization_pending", "login"))
            self.invoke(None, "authorized", "login")
            samples = service / "specs/001-box-service/contracts/session-v1.examples.json"
            sessions = {}
            for case in json.loads(samples.read_text()):
                q = case["request"]
                result = self.invoke(q.get("contextKey"), case["outcome"], q["action"],
                                     profile=q.get("sourceKey", "host"))
                for key in case.get("absent", []):
                    self.assertNotIn(key, result)
                if "save" in case:
                    self.assertNotIn(result["sessionId"], sessions.values())
                    sessions[case["save"]] = result["sessionId"]
                if "session" in case:
                    self.assertEqual(result["sessionId"], sessions[case["session"]])

        def test_sessions(self):
            another = self.personal_owner(pilot.ACCOUNT_B)
            self.invoke("one", "authentication_required", "ping")
            a = self.enroll()
            b = self.invoke("two", "connected", "connect", "--session", "second")
            self.assertNotEqual(a["channelId"], b["channelId"])
            self.assertNotEqual(a["sessionId"], b["sessionId"])
            self.assertEqual(self.invoke("one", "status", "status")["session"], "first")
            # No network means no fallback to a stale local assignment.
            proxy = self.env["HTTPS_PROXY"]
            self.env["HTTPS_PROXY"] = "http://127.0.0.1:1"
            try:
                offline = self.invoke("one", "temporarily_unavailable", "status")
                self.assertNotIn("session", offline)
                self.assertNotIn("signedIn", offline)
            finally:
                self.env["HTTPS_PROXY"] = proxy
            self.assertFalse(self.invoke("one", "sessions", "sessions", profile="other")["sessions"])
            self.assertEqual(self.invoke("two", "status", "status")["session"], "second")
            profile = self.invoke(None, "status", "status")
            self.assertTrue(profile["account"])
            self.assertNotIn("session", profile)
            self.assertNotIn("operations", profile)
            self.invoke(None, "context_unverified", "ping")
            self.box_sync(["channel_status"])
            requests = [self.invoke(chat, "pending", "ping")["requestId"] for chat in ("one", "two")]
            self.invoke("two", "request_not_found access_denied", "continue", "--request-id", requests[0])
            for i in range(2):
                op = self.box_sync(["channel_status"])["command"]["operationId"]
                result = dict(operationId=op, firmwareVersion=f"fixture-{i}", uptimeMs=100 + i)
                self.assertEqual(self.box_sync(["channel_status"], result)["acknowledgedOperationId"], op)
            for i, (chat, channel) in reversed(list(enumerate((("one", a), ("two", b))))):
                reply = self.invoke(chat, "ok", "continue", "--request-id", requests[i])
                self.assertEqual((reply["channelId"], reply["uptimeMs"]), (channel["channelId"], 100 + i))
            self.assertIn(requests[0], [op["requestId"] for op in self.invoke("one", "status", "status")["operations"]])
            self.invoke("one", "ok", "ping", "--request-id", requests[0])
            self.invoke("one", "ok", "cancel", "--request-id", requests[0])
            self.invoke("one", "request_not_found", "ping", "--request-id", a["requestId"])
            self.assertEqual(self.database_sql("SELECT count(*) FROM nearic.status_operation"), "2")

            def ask(chat):
                return self.invoke(chat, "transfer_required", "connect", "--session", "first")["transfer"]
            transfer, stale = ask("two"), ask("three")
            moved = self.invoke("two", "connected", "connect", "--session", "first", "--transfer", transfer)
            self.assertEqual(moved["channelId"], a["channelId"])
            self.invoke("three", "request_conflict", "connect", "--session", "first", "--transfer", stale)
            self.invoke("one", "connect_required", "ping")
            self.invoke("one", "request_conflict", "continue", "--request-id", a["requestId"])
            self.invoke("two", "disconnected", "disconnect")
            self.assertNotIn("session", self.invoke("two", "status", "status"))
            self.invoke("one", "connected", "connect", "--session", a["sessionId"])
            self.invoke("two", "logged_out", "logout")
            self.assertFalse(self.invoke("one", "status", "status")["signedIn"])
            self.owner = another
            fresh = self.enroll()
            self.assertEqual(fresh["device"]["deviceId"], pilot.DEVICE_B)
            self.assertNotEqual(fresh["sessionId"], a["sessionId"])
            self.invoke("one", "request_not_found", "continue", "--request-id", requests[0])

        def test_choice_and_cancel(self):
            self.database_sql(f"UPDATE nearic.device SET owner_id='{pilot.ACCOUNT_B}'")
            self.approve(self.invoke(None, "authorization_pending", "login"))
            self.invoke(None, "authorized", "login")
            missing = self.invoke("chat", "no_devices", "connect")
            self.assertEqual(missing["bindingUrl"], pilot.ORIGIN + "/box")
            self.database_sql(f"UPDATE nearic.device SET owner_id='{pilot.ACCOUNT_A}'")
            first = self.invoke("chat", "selection_required", "ping")
            second = self.invoke("chat", "selection_required", "connect")
            self.assertEqual(len(first["devices"]), 2)
            choice = self.invoke("chat", "operation_required", "continue")
            self.assertEqual({r["requestId"] for r in choice["operations"]}, {first["requestId"], second["requestId"]})
            self.invoke("chat", "cancelled", "cancel", "--request-id", second["requestId"])
            self.box_sync(["channel_status"])
            self.invoke("chat", "pending", "continue", "--request-id", first["requestId"], "--device", pilot.DEVICE_A)
            self.assertIsNotNone(self.box_sync(["channel_status"])["command"])
            stopped = self.invoke("chat", "cancelled", "cancel", "--request-id", first["requestId"])
            self.assertTrue(stopped["mayHaveStarted"])
            self.assertTrue(self.invoke("chat", "cancelled", "continue", "--request-id", first["requestId"])["mayHaveStarted"])
            # The same named session can have two outstanding moves with
            # different destinations. Recover both entirely from new processes.
            selected = self.invoke("chat", "connected", "connect", "--session", "desk", "--device", pilot.DEVICE_A)
            local_db = next(self.credential_directory.rglob("routes.sqlite3"), None)
            if local_db:
                # Interrupt receipt cleanup after the first move reaches the
                # service. Only that move remains in the local recovery journal.
                with sqlite3.connect(local_db) as local:
                    local.execute("""CREATE TRIGGER lose_move BEFORE DELETE ON session_attempts
                                     BEGIN SELECT RAISE(ABORT,'lost move'); END""")
            self.invoke("next", "temporarily_unavailable" if local_db else "transfer_required",
                        "connect", "--session", "desk", "--device", pilot.DEVICE_A)
            if local_db:
                with sqlite3.connect(local_db) as local:
                    local.execute("DROP TRIGGER lose_move")
            self.invoke("next", "transfer_required", "connect", "--session", "desk", "--device", pilot.DEVICE_B)
            pending = self.invoke("next", "operation_required", "continue")
            moves = {}
            for op in pending["operations"]:
                move = self.invoke("next", "transfer_required", "continue", "--request-id", op["requestId"])
                self.assertEqual(move["effect"], "move_session")
                self.assertEqual(move["device"], {"deviceId": move["deviceId"], "name": move["deviceName"]})
                self.assertEqual(move["sessionId"], selected["sessionId"])
                self.assertNotIn("previousContextKey", move)
                moves[move["deviceId"]] = move["transfer"]
            self.assertEqual(set(moves), {pilot.DEVICE_A, pilot.DEVICE_B})
            self.invoke("next", "request_conflict", "connect", "--session", "desk",
                        "--device", pilot.DEVICE_B, "--transfer", moves[pilot.DEVICE_A])
            self.assertEqual(self.invoke("chat", "status", "status")["deviceId"], pilot.DEVICE_A)
            self.invoke("next", "connected", "connect", "--session", "desk",
                        "--device", pilot.DEVICE_B, "--transfer", moves[pilot.DEVICE_B])
            self.assertEqual(self.invoke("next", "status", "status")["deviceId"], pilot.DEVICE_B)
            self.assertNotIn("session", self.invoke("chat", "status", "status"))
            self.database_sql("UPDATE nearic.connector_grant SET revoked_at=clock_timestamp()")
            self.invoke("chat", "access_revoked", "status")
            self.assertFalse(self.invoke("chat", "status", "status")["signedIn"])

        @unittest.skipUnless(previous, "pass previous CLI to exercise a real profile upgrade")
        def test_upgrade(self):
            self.binary = previous
            a = self.enroll()
            b = self.invoke("two", "connected", "connect", "--session", "second")
            self.invoke("two", "disconnected", "disconnect")
            self.box_sync(["channel_status"])
            old = self.invoke("one", "pending", "ping")
            self.binary = binary
            self.invoke("one", "migration_action_required", "connect")
            op = self.box_sync(["channel_status"])["command"]["operationId"]
            self.box_sync(["channel_status"], dict(operationId=op, firmwareVersion="previous", uptimeMs=42))
            completed = self.invoke("one", "ok", "continue", "--request-id", old["requestId"])
            self.assertEqual(completed["firmwareVersion"], "previous")
            self.invoke("one", "upgrade_required", "status")
            prompt = self.invoke("one", "authorization_pending", "connect")
            self.approve(prompt)
            db, = self.credential_directory.rglob("routes.sqlite3")
            # Interrupt the local commit after the real service has accepted
            # the snapshot. The same receipt must finish the migration on retry.
            with sqlite3.connect(db) as local:
                local.execute("""CREATE TRIGGER lose_ack BEFORE UPDATE OF snapshot ON session_imports
                                 WHEN NEW.snapshot IS NULL BEGIN SELECT RAISE(ABORT,'lost ack'); END""")
            self.invoke("one", "temporarily_unavailable", "continue", "--request-id", prompt["requestId"])
            self.assertEqual(self.database_sql("SELECT count(*) FROM nearic.connector_session"), "2")
            with sqlite3.connect(db) as local:
                self.assertEqual(local.execute("SELECT count(*) FROM local_sessions").fetchone(), (2,))
                payload, = local.execute("SELECT snapshot FROM session_imports").fetchone()
                snapshot = json.loads(payload)
                self.assertEqual(len(snapshot["assignments"]), 2)
                self.assertEqual(len(snapshot["detached"]), 1)
                for item in snapshot["assignments"]:
                    self.assertIn("generationKey", item)
                    self.assertIn("selectionKey", item)
                for private in (b'"first"', b'"second"', b'"host"', b'"one"', b'"two"'):
                    self.assertNotIn(private, payload)
                local.execute("DROP TRIGGER lose_ack")
            restored = self.invoke("one", "connected", "continue", "--request-id", prompt["requestId"])
            self.assertEqual((restored["channelId"], restored["session"]), (a["channelId"], "first"))
            self.assertEqual(self.database_sql("SELECT count(*) FROM nearic.connector_session"), "2")
            with sqlite3.connect(db) as local:
                self.assertEqual(local.execute("SELECT snapshot FROM session_imports").fetchall(), [(None,)])
                self.assertEqual(local.execute("SELECT count(*) FROM local_sessions").fetchone(), (0,))
                self.assertEqual(local.execute("SELECT count(*) FROM channels").fetchone(), (2,))
            self.invoke("two", "connect_required", "ping")
            self.assertEqual(self.invoke("two", "connected", "connect", "--session", "second")["channelId"], b["channelId"])
            self.assertEqual(self.invoke("one", "status", "status")["session"], "first")

    suite = unittest.TestSuite(Client(name) for name in Client.__dict__ if name.startswith("test_"))
    return unittest.TextTestRunner(verbosity=2).run(suite).wasSuccessful()


if __name__ == "__main__":
    paths = [Path(p).resolve() for p in sys.argv[1:]]
    if len(paths) not in (2, 3):
        raise SystemExit(__doc__)
    raise SystemExit(0 if run(*paths[:2], paths[2] if len(paths) == 3 else None) else 1)
