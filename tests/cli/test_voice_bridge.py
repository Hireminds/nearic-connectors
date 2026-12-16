"""End-to-end integration tests for OpenClaw Gateway voice bridge, Claude Code hook, and CLI voice settings."""

from __future__ import annotations

import base64
from hashlib import sha1
import json
import os
from pathlib import Path
import queue
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from uuid import uuid4

REPO = Path(__file__).resolve().parents[2]
WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"


def _recv_exact(sock: socket.socket, n: int) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise ConnectionError("socket closed")
        buf.extend(chunk)
    return bytes(buf)


def _read_ws_json(sock: socket.socket) -> tuple[int, dict | None]:
    b0, b1 = _recv_exact(sock, 2)
    opcode = b0 & 0x0F
    masked = bool(b1 & 0x80)
    length = b1 & 0x7F
    if length == 126:
        (length,) = struct.unpack(">H", _recv_exact(sock, 2))
    elif length == 127:
        (length,) = struct.unpack(">Q", _recv_exact(sock, 8))
    mask = _recv_exact(sock, 4) if masked else b""
    payload = bytearray(_recv_exact(sock, length)) if length else bytearray()
    if masked:
        for i in range(length):
            payload[i] ^= mask[i & 3]
    if opcode == 0x8:
        return opcode, None
    return opcode, json.loads(payload.decode("utf-8"))


def _write_ws_json(sock: socket.socket, obj: object) -> None:
    raw = json.dumps(obj).encode("utf-8")
    head = bytearray([0x81])
    if len(raw) < 126:
        head.append(len(raw))
    else:
        head.append(126)
        head.extend(struct.pack(">H", len(raw)))
    sock.sendall(bytes(head) + raw)


def _write_ws_close(sock: socket.socket, code: int) -> None:
    sock.sendall(b"\x88\x02" + struct.pack(">H", code))


class MockVoiceBridgeServer:
    def __init__(self):
        self.listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.listener.bind(("127.0.0.1", 0))
        self.listener.listen(8)
        self.port = self.listener.getsockname()[1]
        self.frames: queue.Queue[dict] = queue.Queue()
        self.peer_sock: socket.socket | None = None
        self.peer_ready = threading.Event()
        self._stop = False
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    @property
    def url(self) -> str:
        return f"ws://127.0.0.1:{self.port}/connector/v1/voice/bridge"

    def _run(self) -> None:
        while not self._stop:
            try:
                conn, _ = self.listener.accept()
            except OSError:
                return
            raw = bytearray()
            while b"\r\n\r\n" not in raw:
                chunk = conn.recv(4096)
                if not chunk:
                    conn.close()
                    return
                raw.extend(chunk)
            headers = {}
            for line in bytes(raw).split(b"\r\n\r\n", 1)[0].decode("latin1").split("\r\n")[1:]:
                if ":" in line:
                    k, v = line.split(":", 1)
                    headers[k.strip().lower()] = v.strip()
            accept = base64.b64encode(sha1((headers["sec-websocket-key"] + WS_GUID).encode()).digest()).decode()
            conn.sendall((
                "HTTP/1.1 101 Switching Protocols\r\n"
                "Upgrade: websocket\r\n"
                "Connection: Upgrade\r\n"
                f"Sec-WebSocket-Accept: {accept}\r\n\r\n"
            ).encode("ascii"))
            self.peer_sock = conn
            self.peer_ready.set()
            try:
                while not self._stop:
                    op, msg = _read_ws_json(conn)
                    if op == 0x8 or msg is None:
                        break
                    self.frames.put(msg)
            except Exception:
                pass
            finally:
                try:
                    conn.close()
                except Exception:
                    pass

    def wait_frame(self, expected_type: str, timeout: float = 5.0) -> dict:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            msg = self.frames.get(timeout=max(0.05, deadline - time.monotonic()))
            if msg.get("type") == expected_type:
                return msg
        raise TimeoutError(f"Timed out waiting for {expected_type}")

    def send(self, obj: object) -> None:
        assert self.peer_sock is not None
        _write_ws_json(self.peer_sock, obj)

    def close_with_code(self, code: int) -> None:
        if self.peer_sock is not None:
            _write_ws_close(self.peer_sock, code)

    def shutdown(self) -> None:
        self._stop = True
        try:
            self.listener.close()
        except Exception:
            pass
        if self.peer_sock is not None:
            try:
                self.peer_sock.close()
            except Exception:
                pass


class ConnectorVoiceBridgeIntegrationTests(unittest.TestCase):
    def test_claude_pre_tool_hook_attaches_context_to_nearic_voice_settings(self):
        script = REPO / "distribution/remote/claude/scripts/context.py"
        hooks = json.loads((REPO / "distribution/remote/claude/hooks/hooks.json").read_text(encoding="utf-8"))
        matcher = hooks["hooks"]["PreToolUse"][0]["matcher"]
        tool_name = "mcp__plugin_nearic_nearic__nearic_voice_settings"
        self.assertRegex(tool_name, matcher)

        payload = {
            "session_id": "session_01VOICEHOOK123456",
            "hook_event_name": "PreToolUse",
            "tool_name": tool_name,
            "tool_input": {"voiceProgress": "all", "wakeWordId": "tamagent"},
        }
        proc = subprocess.run(
            [sys.executable, "-I", "-S", str(script)],
            input=json.dumps(payload),
            text=True,
            capture_output=True,
            timeout=10,
            check=True,
        )
        out = json.loads(proc.stdout)["hookSpecificOutput"]
        self.assertEqual(
            out["updatedInput"],
            {
                "voiceProgress": "all",
                "wakeWordId": "tamagent",
                "nearicContext": {"source": "claude-code", "sessionId": "session_01VOICEHOOK123456"},
            },
        )

    def test_openclaw_gateway_voice_bridge_owner_isolation_steer_deltas_and_revocation(self):
        self.check_gateway("remote")

    def test_openclaw_runtime_question_delivery(self):
        self.check_gateway("runtime")

    def check_gateway(self, package):
        node = shutil.which("node")
        if not node:
            self.skipTest("node runtime not installed")

        server = MockVoiceBridgeServer()
        self.addCleanup(server.shutdown)

        session_a = str(uuid4())
        turn_1 = str(uuid4())
        turn_2 = str(uuid4())
        turn_bad = str(uuid4())

        with tempfile.TemporaryDirectory(prefix="openclaw-voice-bridge-") as tmp:
            root = Path(tmp)
            sdk = root / "node_modules/openclaw"
            sdk.mkdir(parents=True)
            (sdk / "package.json").write_text(json.dumps({
                "exports": {"./plugin-sdk/session-store-runtime": "./read.mjs"},
            }))
            (sdk / "read.mjs").write_text("export const getSessionEntryAsync = q => globalThis.lookup(q);\n")
            shutil.copyfile(REPO / "distribution" / package / "openclaw/index.mjs", root / "index.mjs")

            driver = root / "driver.mjs"
            driver.write_text(f"""
import {{ createOpenClawVoiceBridge }} from "./index.mjs";

let revision = "rev-owner-1";
globalThis.lookup = async ({{ sessionKey }}) => ({{
  sessionId: sessionKey === "agent:main:chat-a" ? "gw-session-a" : "gw-session-b",
  lifecycleRevision: revision,
  chatType: "direct",
  createdActor: {{ type: "human", source: "profile", id: "gateway-owner" }},
  participantCount: 1,
  participants: [{{ identity: {{ type: "profile", id: "gateway-owner" }} }}],
}});

const sentMessages = [];
let eventSink = null;

const hostControl = {{
  async sendOwnerMessage(req) {{
    sentMessages.push(req);
    if (req.message.includes("многошаговая")) {{
      setTimeout(() => {{
        eventSink({{ stream: "tool", phase: "start", sessionId: req.sessionId, commentary: "Читаю конфигурацию шлюза..." }});
        setTimeout(() => {{
          eventSink({{ stream: "tool", phase: "end", sessionId: req.sessionId }});
        }}, 60);
      }}, 10);
    }} else if (req.mode === "steer") {{
      setTimeout(() => {{
        eventSink({{ stream: "assistant", delta: "Применил уточнение без тегов!", sessionId: req.sessionId }});
        eventSink({{ stream: "lifecycle", phase: "end", sessionId: req.sessionId }});
      }}, 10);
    }}
  }},
}};

const bridge = createOpenClawVoiceBridge(hostControl, {{
  wsUrl: {json.dumps(server.url)},
  getAccessToken: async () => "oauth-gateway-token",
  reconnectDelayMs: 50,
}});
eventSink = bridge.handleGatewayAgentEvent;
bridge.bindSession({{
  nearicSessionId: {json.dumps(session_a)},
  agentId: "main",
  sessionKey: "agent:main:chat-a",
  gatewaySessionId: "gw-session-a",
  lifecycleRevision: "rev-owner-1",
}});
bridge.start();

process.stdin.setEncoding("utf8");
process.stdin.on("data", async chunk => {{
  if (chunk.includes("KEYBOARD_TURN")) {{
    const owner = {{ senderIsOwner: true, isGroup: false, content: "  Original text  ", messageId: "input-1", timestamp: 1736682103111 }};
    const route = {{ channelId: "webchat", sessionKey: "agent:main:chat-a", runId: "typed-turn" }};
    await bridge.observeOwner({{ ...owner, senderIsOwner: false, content: "guest" }}, route);
    await bridge.observeOwner({{ ...owner, isGroup: true, content: "shared" }}, route);
    await bridge.observeOwner(owner, route);
    eventSink({{ stream: "assistant", runId: route.runId, delta: "Отвечаю голосом на сообщение из веб-чата!", sessionId: "gw-session-a" }});
    eventSink({{ stream: "lifecycle", runId: route.runId, phase: "end", sessionId: "gw-session-a" }});
    eventSink({{ stream: "lifecycle", runId: route.runId, phase: "end", fullText: "duplicate", sessionId: "gw-session-a" }});
    eventSink({{ stream: "assistant", delta: "Непривязанный чат молчит", sessionId: "gw-session-b" }});
    eventSink({{ stream: "lifecycle", phase: "end", sessionId: "gw-session-b" }});
  }}
  if (chunk.includes("QUEUE_START")) {{
    eventSink({{ stream: "assistant", sessionId: "gw-session-a", runId: "busy-turn", delta: "busy" }});
  }}
  if (chunk.includes("QUEUE_END")) {{
    eventSink({{ stream: "lifecycle", sessionId: "gw-session-a", runId: "busy-turn", phase: "end" }});
  }}
  if (chunk.includes("ROTATE_REVISION")) {{
    revision = "rev-after-reset-2";
  }}
  if (chunk.includes("DUMP")) {{
    console.log(JSON.stringify({{ state: bridge.state, sentMessages }}));
    bridge.stop();
    process.exit(0);
  }}
}});
""")
            proc = subprocess.Popen(
                [node, str(driver)],
                cwd=root,
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                env={**os.environ, "NODE_USE_ENV_PROXY": "0", "HTTP_PROXY": "", "HTTPS_PROXY": ""},
            )
            self.addCleanup(lambda: proc.kill() if proc.poll() is None else None)

            # Wait for bound bridge.hello containing session_a.
            while True:
                hello = server.wait_frame("bridge.hello")
                if hello.get("sessions"):
                    break
            self.assertEqual(hello["adapter"], "openclaw")
            self.assertEqual(hello["sessions"][0]["sessionId"], session_a)
            self.assertTrue(hello["sessions"][0]["canSend"])
            server.send({"type": "bridge.ready", "acceptedSessions": [session_a],
                         "accountSessions": [{"sessionId": session_a, "generation": 2}]})
            server.send({"type": "bridge.turn.deliver", "turnId": turn_bad, "sessionId": session_a,
                         "transcript": "stale", "origin": "cabinet", "generation": 1, "midWorkPolicy": "queue"})
            self.assertEqual(server.wait_frame("bridge.turn.ack")["deliveryStatus"], "context_mismatch")

            # Deliver multi-step turn 1, then inject steer turn 2 with Barge-in interruptedContext!
            server.send({
                "type": "bridge.turn.deliver",
                "turnId": turn_1,
                "sessionId": session_a,
                "transcript": "Запусти: многошаговая проверка",
                "midWorkPolicy": "steer",
            })
            ack1 = server.wait_frame("bridge.turn.ack")
            self.assertEqual(ack1["deliveryStatus"], "started_idle")

            prog = server.wait_frame("bridge.agent.event")
            self.assertEqual(prog["kind"], "inter_tick_progress")
            self.assertEqual(prog["text"], "Читаю конфигурацию шлюза...")

            t_steer = time.monotonic()
            server.send({
                "type": "bridge.turn.deliver",
                "turnId": turn_2,
                "sessionId": session_a,
                "transcript": "Проверь только приватный тред",
                "midWorkPolicy": "steer",
                "interruptedContext": {
                    "previousTurnId": turn_1,
                    "playedMs": 2100,
                    "spokenPrefix": "Я открыл список",
                },
            })
            ack2 = server.wait_frame("bridge.turn.ack")
            self.assertEqual(ack2["deliveryStatus"], "injected_steer")

            delta_ev = server.wait_frame("bridge.agent.event")
            self.assertEqual(delta_ev["kind"], "assistant_delta")
            self.assertEqual(delta_ev["text"], "Применил уточнение без тегов!")
            self.assertNotIn("[voice]", delta_ev["text"])
            self.assertLess((time.monotonic() - t_steer) * 1000.0, 400.0)

            done_ev = server.wait_frame("bridge.agent.event")
            self.assertEqual(done_ev["kind"], "turn_completed")
            self.assertEqual(done_ev["fullText"], "Применил уточнение без тегов!")

            # Owner types a webchat/keyboard prompt on the bound gateway session -> emits origin="keyboard" events!
            proc.stdin.write("KEYBOARD_TURN\n")
            proc.stdin.flush()
            owner = server.wait_frame("bridge.agent.event")
            self.assertEqual(owner["kind"], "owner_message")
            self.assertEqual(owner["userTranscript"], "  Original text  ")
            self.assertEqual(owner["atMs"], 1736682103111)
            self.assertEqual(owner["generation"], 2)
            self.assertEqual(len(owner["userMessageId"]), 64)
            kb_delta = server.wait_frame("bridge.agent.event")
            self.assertEqual(kb_delta["generation"], 2)
            self.assertEqual(owner["turnId"], kb_delta["turnId"])
            self.assertEqual(kb_delta["seq"], 2)
            self.assertEqual(kb_delta["kind"], "assistant_delta")
            self.assertEqual(kb_delta["origin"], "keyboard")
            self.assertEqual(kb_delta["sessionId"], session_a)
            self.assertEqual(kb_delta["text"], "Отвечаю голосом на сообщение из веб-чата!")
            kb_done = server.wait_frame("bridge.agent.event")
            self.assertEqual(kb_done["kind"], "turn_completed")
            self.assertEqual(kb_done["origin"], "keyboard")
            self.assertEqual(kb_done["turnId"], kb_delta["turnId"])
            self.assertEqual(kb_done["fullText"], "Отвечаю голосом на сообщение из веб-чата!")

            # A queued cabinet message is delivered only after the gateway accepts it.
            proc.stdin.write("QUEUE_START\n")
            proc.stdin.flush()
            self.assertEqual(server.wait_frame("bridge.agent.event")["text"], "busy")
            queued = {"type": "bridge.turn.deliver", "turnId": str(uuid4()), "sessionId": session_a,
                      "origin": "cabinet", "generation": 2, "transcript": "Queued input", "midWorkPolicy": "queue"}
            server.send(queued)
            self.assertEqual(server.wait_frame("bridge.turn.ack")["deliveryStatus"], "queued")
            server.send(queued)
            proc.stdin.write("QUEUE_END\n")
            proc.stdin.flush()
            started = server.wait_frame("bridge.turn.ack")
            self.assertEqual(started["turnId"], queued["turnId"])
            self.assertEqual(started["deliveryStatus"], "started_idle")

            if package == "runtime":
                self.assertIn("question_answers_v1", hello["sessions"][0]["capabilities"])
                answer = dict(queued, turnId=str(uuid4()), questionId=str(uuid4()), answerId=str(uuid4()),
                              origin="question", midWorkPolicy="steer", transcript="Когда?\n«Завтра»")
                for invalid in ({"generation": 1}, {"answerId": [answer["answerId"]]}):
                    server.send(answer | invalid)
                    self.assertEqual(server.wait_frame("bridge.turn.ack")["deliveryStatus"], "context_mismatch")
                server.send(answer)
                ack = server.wait_frame("bridge.turn.ack")
                self.assertEqual((ack["turnId"], ack["deliveryStatus"]), (answer["turnId"], "injected_steer"))
                server.send(answer)
                server.send(answer | {"turnId": str(uuid4())})

            # Rotate lifecycleRevision (/reset) -> voice delivery to stale revision must be rejected with context_mismatch!
            proc.stdin.write("ROTATE_REVISION\n")
            proc.stdin.flush()
            time.sleep(0.05)
            server.send({
                "type": "bridge.turn.deliver",
                "turnId": turn_bad,
                "sessionId": session_a,
                "transcript": "Попытка после сброса ревизии",
                "midWorkPolicy": "steer",
            })
            ack_bad = server.wait_frame("bridge.turn.ack")
            self.assertEqual(ack_bad["deliveryStatus"], "context_mismatch")

            # Close with 4403 -> bridge transitions permanently to auth_revoked!
            server.close_with_code(4403)
            time.sleep(0.1)
            proc.stdin.write("DUMP\n")
            proc.stdin.flush()
            stdout, stderr = proc.communicate(timeout=10)
            self.assertEqual(proc.returncode, 0, stderr)
            summary = json.loads(stdout.strip().splitlines()[-1])
            self.assertEqual(summary["state"], "auth_revoked")
            self.assertEqual(len(summary["sentMessages"]), 4 if package == "runtime" else 3)
            if package == "runtime":
                self.assertEqual(summary["sentMessages"][-1]["message"], answer["transcript"])
            self.assertTrue(all(m["sessionId"] == "gw-session-a" for m in summary["sentMessages"]))
            self.assertIn("Я открыл список", summary["sentMessages"][1]["message"])


if __name__ == "__main__":
    unittest.main()
