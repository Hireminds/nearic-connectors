"""Loopback responses for installed adapter tests. Signature checks run in Service."""

from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import threading
from urllib.parse import parse_qs
from uuid import uuid4

from desktop_mcp_fixture import configure_tls, DEVICE

SCOPE = "nearic:sessions"


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def reply(self, status=200, **fields):
        data = json.dumps(fields).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        service = self.server
        body = self.rfile.read(int(self.headers["Content-Length"]))
        assert self.headers.get("Signature") and self.headers.get("Signature-Input")
        if self.path == "/oauth/device/code":
            assert parse_qs(body.decode())["scope"] == [SCOPE]
            service.starts += 1
            return self.reply(device_code="private-fixture-device-code", user_code="TEST-1234",
                              verification_uri=service.origin + "/oauth/device",
                              verification_uri_complete=service.origin + "/oauth/device?user_code=TEST-1234",
                              expires_in=600, interval=1)
        if self.path == "/oauth/token":
            form = parse_qs(body.decode())
            if form["grant_type"] == ["refresh_token"]:
                assert form["refresh_token"] == [service.refresh_token] and service.exchanges
                if service.revoked:
                    return self.reply(400, error="invalid_grant")
                service.refreshes += 1
                service.refresh_token = f"fixture-refresh-{service.refreshes}"
            else:
                assert form["device_code"] == ["private-fixture-device-code"]
                if form["grant_type"] == ["urn:nearic:grant-type:cancel_device_code"]:
                    return self.reply(outcome="cancelled")
                if not service.approved:
                    return self.reply(400, error="authorization_pending")
                service.exchanges += 1
            return self.reply(grantId=service.grant, scope=SCOPE, token_type="Bearer",
                              access_token="fixture-access", refresh_token=service.refresh_token, expires_in=3600)
        assert self.headers["Authorization"] == "Bearer fixture-access"
        if service.revoked:
            return self.reply(403, outcome="access_revoked")
        params = json.loads(body)
        device = {"deviceId": DEVICE, "name": service.device_name}
        assert self.path == "/connector/v1/sessions"
        address = (params.get("sourceKey"), params.get("contextKey"))
        selected = service.active.get(address)
        action = params["action"]
        if action == "status":
            target = service.channels.get(selected)
            if selected is not None and target is None:
                return self.reply(403, outcome="access_denied")
            extra = {**target, "deviceName": device["name"]} if target else {}
            return self.reply(outcome="status", signedIn=True, **extra)
        if action == "sessions":
            items = [
                {**item, "deviceName": device["name"], "active": key == selected}
                for key, item in service.channels.items()
                if key[0] == address[0]
            ]
            return self.reply(outcome="sessions", signedIn=True, sessions=items)
        request = params.get("requestId", "")
        if action in ("ask", "askResult", "resolveQuestion"):
            if selected is None:
                return self.reply(409, outcome="connect_required")
            if action == "ask":
                existing = service.questions.setdefault(request, (address, params["question"], str(uuid4()), params.get("native", False)))
                if existing[:2] != (address, params["question"]):
                    return self.reply(409, outcome="request_conflict")
                return self.reply(202, outcome="pending", questionId=request)
            saved = service.questions.get(request)
            if not saved or saved[0] != address:
                return self.reply(404, outcome="request_not_found")
            if action == "resolveQuestion":
                assert saved[3] and "native" not in params and params["answerId"] == saved[2]
                service.receipts.append((request, params["resolution"]))
                return self.reply(outcome=params["resolution"], questionId=request)
            assert "native" not in params
            prior = [state for key, state in service.receipts if key == request]
            if prior:
                return self.reply(outcome=prior[-1], questionId=request)
            return self.reply(outcome="answered", questionId=request,
                              answer={"answerId": saved[2], "text": "  Another time "})
        if action in ("continue", "readPing"):
            if not request and action == "continue":
                request = service.last_request_by_address.get(address, "")
            saved = service.saved_actions.get(request)
            if not request or not saved or saved[1] != address:
                return self.reply(404, outcome="request_not_found")
            if saved[0] == "connect":
                key = saved[2]
                target = service.channels.get(key)
                if not target:
                    return self.reply(403, outcome="access_denied")
                return self.reply(outcome="connected", requestId=request, device=device,
                                  **{**target, "deviceName": device["name"]})
            key, ping_reply = saved[2], saved[3]
            if key not in service.channels:
                return self.reply(403, outcome="access_denied")
            return self.reply(**ping_reply)
        if action == "cancel":
            return self.reply(outcome="cancelled", requestId=request, mayHaveStarted=False)
        if action == "disconnect":
            service.active.pop(address, None)
            service.last_request_by_address.pop(address, None)
            return self.reply(outcome="disconnected", requestId=request)
        if action == "voiceSettings":
            target = service.channels.get(selected)
            if selected is None and any(params.get(k) for k in ("voiceProgress", "midWorkPolicy")):
                return self.reply(409, outcome="connect_required")
            extra = {**target, "deviceName": device["name"]} if target else {}
            return self.reply(outcome="voice_settings", requestId=request, deviceId=DEVICE,
                              voiceWakeCapable=True, boxVoiceOnline=True, **extra)
        if action == "connect":
            key = (address[0], params.get("selectionKey") or address[1])
            target = service.channels.setdefault(key, dict(
                sessionId=str(uuid4()), channelId=str(uuid4()), deviceId=DEVICE,
                selectionKey=params.get("selectionKey", ""), deviceName=device["name"]))
            if params.get("title"):
                target.setdefault("title", params["title"])
            prior = next((a for a, value in service.active.items() if value == key), None)
            if transfer := params.get("transfer"):
                if service.challenges.pop(transfer, None) != (key, address, prior):
                    return self.reply(409, outcome="request_conflict")
                del service.active[prior]
            elif prior and prior != address:
                transfer = str(uuid4())
                service.challenges[transfer] = (key, address, prior)
                return self.reply(outcome="transfer_required", requestId=request, transfer=transfer,
                                  previousContextKey=prior[1], device=device, effect="move_session",
                                  **{**target, "deviceName": device["name"]})
            service.active[address] = key
            service.saved_actions[request] = ("connect", address, key)
            service.last_request_by_address[address] = request
            return self.reply(outcome="connected", requestId=request, device=device,
                              **{**target, "deviceName": device["name"]})
        assert action == "ping"
        if selected is None:
            return self.reply(outcome="connect_required")
        if selected not in service.channels:
            return self.reply(403, outcome="access_denied")
        service.pings += 1
        ping_reply = dict(outcome="ok", requestId=request, channelId=service.channels[selected]["channelId"],
                          firmwareVersion="fixture-firmware", uptimeMs=501)
        service.saved_actions[request] = ("ping", address, selected, ping_reply)
        service.last_request_by_address[address] = request
        return self.reply(**ping_reply)


@contextmanager
def fixture(root):
    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as service:
        service.cert = configure_tls(service, root)
        service.origin = f"https://127.0.0.1:{service.server_port}"
        service.grant = str(uuid4())
        service.refresh_token = "fixture-refresh"
        service.starts = service.exchanges = service.refreshes = service.pings = 0
        service.approved = service.revoked = False
        service.device_name = "Fixture BOX"
        service.channels = {}
        service.active = {}
        service.challenges = {}
        service.saved_actions = {}
        service.questions = {}
        service.receipts = []
        service.last_request_by_address = {}
        worker = threading.Thread(target=service.serve_forever, daemon=True)
        worker.start()
        try:
            yield service
        finally:
            service.shutdown()
            worker.join(timeout=3)
