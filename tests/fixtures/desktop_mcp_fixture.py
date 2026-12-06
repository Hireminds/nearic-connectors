"""Isolated HTTPS OAuth and MCP counterpart for native Codex smoke tests."""

import base64
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import ssl
import subprocess
import threading
from urllib.parse import parse_qs, urlencode, urlsplit


PATH = "/connector/mcp"
SCOPE = "nearic:channel:ping"
TOKEN = "nearic-synthetic-desktop-access"
CLIENT = "nearic-synthetic-public-client"
DEVICE = "00000000-0000-4000-8000-000000000001"
OFFLINE = "00000000-0000-4000-8000-000000000002"
OTHER = "00000000-0000-4000-8000-000000000003"
HEADERS = {"Cache-Control": "no-store"}
TOOLS = {
    "nearic_use": ("deviceId",),
    "nearic_status": ("deviceId", "requestId"),
}


def configure_tls(server, directory):
    ca = directory / "fixture-ca.pem"
    ca_key = directory / "fixture-ca-key.pem"
    cert = directory / "loopback.pem"
    key = directory / "loopback-key.pem"
    req = directory / "loopback.req"
    ca_config = directory / "fixture-ca.cnf"
    extensions = directory / "loopback.cnf"
    ca_config.write_text(
        "[req]\ndistinguished_name=dn\nx509_extensions=ca\n[dn]\n[ca]\n"
        "basicConstraints=critical,CA:TRUE\nkeyUsage=critical,keyCertSign,cRLSign\n"
        "subjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid:always\n", encoding="utf-8",
    )
    extensions.write_text(
        "basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\n"
        "extendedKeyUsage=serverAuth\nsubjectAltName=IP:127.0.0.1\n"
        "subjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid:always\n", encoding="utf-8",
    )
    for command in (
        ["req", "-newkey", "rsa:2048", "-nodes", "-x509", "-days", "2", "-subj", "/CN=Nearic fixture CA",
         "-config", ca_config, "-keyout", ca_key, "-out", ca],
        ["req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=127.0.0.1", "-keyout", key, "-out", req],
        ["x509", "-req", "-in", req, "-CA", ca, "-CAkey", ca_key, "-set_serial", "1",
         "-days", "2", "-extfile", extensions, "-out", cert],
    ):
        subprocess.run(["openssl", *command], check=True, capture_output=True, timeout=15)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(cert, key)
    server.socket = context.wrap_socket(server.socket, server_side=True)
    return ca


class DesktopMCP(ThreadingHTTPServer):
    def __init__(self, directory, *, scope=SCOPE, tools=TOOLS, refresh=False):
        self.scope = scope
        self.tools = tools
        self.refresh = refresh
        self.refreshes = 0
        self.registrations = []
        self.token = TOKEN
        super().__init__(("127.0.0.1", 0), Handler)
        self.origin = f"https://127.0.0.1:{self.server_port}"
        self.url = self.origin + PATH
        self.cert = configure_tls(self, directory)
        self.codes = {}
        self.consents = 0
        self.exchanges = 0
        self.unauthorized = 0
        self.revoked = False
        self.channels = {}
        self.requests = {}
        self.actions = []
        self.lock = threading.Lock()

    def tool_call(self, call):
        name, arguments = call.get("name"), call.get("arguments", {})
        if name not in self.tools or arguments.keys() - set(self.tools[name]):
            return {"outcome": "invalid_arguments"}
        thread = call.get("_meta", {}).get("threadId")
        if not thread:
            return {"outcome": "context_unverified"}
        device = arguments.get("deviceId", DEVICE)
        if device == OTHER:
            return {"outcome": "access_denied"}
        with self.lock:
            self.actions.append((name, thread))
            if name == "nearic_use":
                channel = self.channels.setdefault(thread, f"fixture-channel-{len(self.channels) + 1}")
                return {"outcome": "connected", "channelId": channel, "device": {"id": DEVICE, "name": "Fixture BOX"}}
            if device == OFFLINE:
                return {"outcome": "device_unavailable"}
            channel = self.channels.get(thread)
            if not channel:
                return {"outcome": "channel_required"}
            request = arguments.get("requestId")
            if request:
                saved = self.requests.get(request)
                if not saved or saved[0] != channel:
                    return {"outcome": "request_not_found"}
                return saved[1]
            request = f"fixture-request-{len(self.requests) + 1}"
            reply = {"outcome": "ok", "requestId": request, "channelId": channel,
                     "deviceId": DEVICE, "firmwareVersion": "fixture-firmware", "uptimeMs": 501}
            self.requests[request] = channel, reply
            return {"outcome": "pending", "requestId": request, "channelId": channel, "retryAfterMs": 1}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def respond(self, status, body=None, **headers):
        self.send_response(status)
        for header, value in {**HEADERS, **headers}.items():
            self.send_header(header, value)
        if body is not None:
            payload = json.dumps(body).encode()
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        if body is not None:
            self.wfile.write(payload)

    def authorize(self):
        if self.headers.get("Authorization") == f"Bearer {self.server.token}" and self.server.exchanges and not self.server.revoked:
            return True
        self.server.unauthorized += 1
        meta = self.server.origin + "/.well-known/oauth-protected-resource" + PATH
        self.respond(401, {"error": "invalid_token"}, **{
            "WWW-Authenticate": f'Bearer resource_metadata="{meta}", scope="{self.server.scope}"',
        })
        return False

    def do_GET(self):
        service = self.server
        parsed = urlsplit(self.path)
        if parsed.path in ("/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource" + PATH):
            self.respond(200, {"resource": service.url, "authorization_servers": [service.origin],
                               "scopes_supported": [service.scope], "bearer_methods_supported": ["header"]})
        elif parsed.path == "/.well-known/oauth-authorization-server":
            self.respond(200, {
                "issuer": service.origin,
                "authorization_endpoint": service.origin + "/authorize",
                "token_endpoint": service.origin + "/token",
                "registration_endpoint": service.origin + "/register",
                "scopes_supported": [service.scope],
                "response_types_supported": ["code"],
                "grant_types_supported": ["authorization_code", "refresh_token"],
                "authorization_response_iss_parameter_supported": True,
                "token_endpoint_auth_methods_supported": ["none"],
                "code_challenge_methods_supported": ["S256"],
            })
        elif parsed.path == "/authorize":
            fields = {key: values[0] for key, values in parse_qs(parsed.query).items()}
            callback = fields.get("redirect_uri", "")
            if (fields.get("client_id") != CLIENT or fields.get("response_type") != "code"
                    or fields.get("scope") != service.scope or fields.get("code_challenge_method") != "S256"
                    or len(fields.get("code_challenge", "")) != 43 or not fields.get("state")
                    or urlsplit(callback).hostname not in {"localhost", "127.0.0.1", "::1"}):
                self.respond(400, {"error": "invalid_request"})
                return
            with service.lock:
                service.consents += 1
                code = f"fixture-code-{service.consents}"
                service.codes[code] = fields["code_challenge"], callback
            self.respond(302, **{"Location": callback + "?" + urlencode({"code": code, "state": fields["state"], "iss": service.origin})})
        elif parsed.path == PATH:
            if self.authorize():
                self.respond(405, **{"Allow": "POST"})
        else:
            self.respond(404)

    def do_POST(self):
        service = self.server
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if self.path == "/register":
            service.registrations.append(json.loads(body))
            self.respond(201, {**json.loads(body), "client_id": CLIENT, "token_endpoint_auth_method": "none"})
            return
        if self.path == "/token":
            fields = {key: values[0] for key, values in parse_qs(body.decode()).items()}
            if fields.get("grant_type") == "refresh_token":
                if (service.revoked or not service.refresh or fields.get("client_id") != CLIENT
                        or fields.get("refresh_token") != f"fixture-refresh-{service.refreshes}"):
                    self.respond(400, {"error": "invalid_grant"})
                    return
                service.refreshes += 1
                service.token = f"{TOKEN}-{service.refreshes}"
                self.respond(200, {"access_token": service.token, "token_type": "Bearer", "expires_in": 3600,
                                   "refresh_token": f"fixture-refresh-{service.refreshes}", "scope": service.scope})
                return
            challenge = base64.urlsafe_b64encode(hashlib.sha256(fields.get("code_verifier", "").encode()).digest())
            with service.lock:
                expected = service.codes.pop(fields.get("code"), None)
                if (expected != (challenge.decode().rstrip("="), fields.get("redirect_uri"))
                        or fields.get("client_id") != CLIENT or fields.get("grant_type") != "authorization_code"):
                    self.respond(400, {"error": "invalid_grant"})
                    return
                service.exchanges += 1
            token = {"access_token": TOKEN, "token_type": "Bearer", "expires_in": 3600, "scope": service.scope}
            if service.refresh:
                token.update(expires_in=1, refresh_token="fixture-refresh-0")
            self.respond(200, token)
            return
        if self.path != PATH:
            self.respond(404)
            return
        if not self.authorize():
            return
        request = json.loads(body)
        if "id" not in request:
            self.respond(202)
            return
        method = request["method"]
        params = request.get("params", {})
        response = {"jsonrpc": "2.0", "id": request["id"]}
        if method == "initialize":
            result = {"protocolVersion": params["protocolVersion"], "capabilities": {"tools": {}},
                      "serverInfo": {"name": "nearic-fixture", "version": "1"}}
        elif method == "tools/list":
            result = {"tools": [
                {"name": name, "description": name,
                 "inputSchema": {"type": "object", "additionalProperties": False,
                                 "properties": {field: {"type": "string"} for field in fields}}}
                for name, fields in service.tools.items()
            ]}
        elif method == "tools/call":
            output = service.tool_call(params)
            result = {"content": [{"type": "text", "text": json.dumps(output)}], "structuredContent": output,
                      "isError": output["outcome"] not in {"connected", "ok", "pending"}}
        else:
            self.respond(200, {**response, "error": {"code": -32601, "message": "Unknown method"}})
            return
        self.respond(200, {**response, "result": result})
