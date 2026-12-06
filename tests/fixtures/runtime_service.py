"""Loopback responses for installed adapter tests. Signature checks run in Service."""

from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import threading
from urllib.parse import parse_qs
from uuid import UUID, uuid4

from desktop_mcp_fixture import configure_tls, DEVICE, SCOPE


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
        if self.path == "/connector/v1/account":
            assert params == {}
            return self.reply(outcome="ok", profileShared=True, email="owner@example.org", displayName=None)
        if self.path == "/connector/v1/channels/check":
            if not isinstance(params, dict) or set(params) not in (
                {"channelKey"}, {"channelKey", "deviceId", "channelId"}
            ):
                return self.reply(400, outcome="invalid_request")
            try:
                for value in params.values():
                    if not isinstance(value, str) or str(UUID(value)) != value:
                        return self.reply(400, outcome="invalid_request")
            except ValueError:
                return self.reply(400, outcome="invalid_request")
            if "deviceId" not in params:
                return self.reply(outcome="ok", devices=[device] if service.owned else [])
            channel = service.channels.get(params["channelKey"])
            if not service.owned or params["deviceId"] != DEVICE or channel != params["channelId"]:
                return self.reply(403, outcome="access_denied")
            return self.reply(outcome="connected", channelId=channel, device=device)
        if self.path == "/connector/v1/channels/use":
            if not service.owned or params.get("deviceId", DEVICE) != DEVICE:
                return self.reply(403, outcome="access_denied")
            channel = service.channels.setdefault(params["channelKey"], str(uuid4()))
            return self.reply(outcome="connected", channelId=channel, device=device)
        assert self.path == "/connector/v1/operation"
        channel = params["channelId"]
        request = params["requestId"]
        assert channel in service.channels.values()
        if params["operation"] == "get_status":
            service.pings += 1
            service.requests[request] = channel
        else:
            assert params["operation"] == "read_status_result" and service.requests[request] == channel
        return self.reply(outcome="ok", requestId=request, channelId=channel,
                          firmwareVersion="fixture-firmware", uptimeMs=501)


@contextmanager
def fixture(root):
    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as service:
        service.cert = configure_tls(service, root)
        service.origin = f"https://127.0.0.1:{service.server_port}"
        service.grant = str(uuid4())
        service.refresh_token = "fixture-refresh"
        service.starts = service.exchanges = service.refreshes = service.pings = 0
        service.approved = service.revoked = False
        service.owned = True
        service.device_name = "Fixture BOX"
        service.channels = {}
        service.requests = {}
        worker = threading.Thread(target=service.serve_forever, daemon=True)
        worker.start()
        try:
            yield service
        finally:
            service.shutdown()
            worker.join(timeout=3)
