"""Exercise an installed owner CLI against a disposable OAuth device endpoint."""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import shutil
import ssl
import subprocess
from tempfile import TemporaryDirectory
from threading import Thread
from urllib.parse import parse_qs


class OwnerService(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        form = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        port = self.server.server_port
        if self.path == "/device":
            self.server.scope = parse_qs(form.decode())["scope"][0]
            payload = {"device_code": "local-device", "user_code": "ABCD-EFGH",
                       "verification_uri": f"https://127.0.0.1:{port}/verify", "interval": 1, "expires_in": 15}
        elif self.path == "/token":
            payload = {"access_token": "local-bearer", "token_type": "Bearer", "expires_in": 600,
                       "scope": self.server.scope, "grantId": "local-grant"}
            if self.server.scope == "nearic:channel:ping":
                assert parse_qs(form.decode())["request_id"][0]
                assert self.headers.get("Authorization") == "Bearer local-device"
                assert self.headers.get("Signature")
                payload["refresh_token"] = "local-refresh"
            else:
                assert not self.headers.get("Signature")
        elif self.path == "/register" and self.headers.get("Authorization") == "Bearer local-bearer" and self.headers.get("Signature"):
            payload = {"outcome": "ok", "grantId": "local-grant", "installationId": "local-install", "keyId": "local-key"}
        else:
            self.send_error(400)
            return
        self.server.calls.append(self.path)
        body = json.dumps(payload).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def verify():
    nearic = shutil.which("nearic")
    assert nearic
    with TemporaryDirectory() as tmp, ThreadingHTTPServer(("127.0.0.1", 0), OwnerService) as service:
        root = Path(tmp)
        profile = root / "profile"
        profile.mkdir(mode=0o700)
        cert = profile / "ca.pem"
        tls_key = root / "tls-key.pem"
        subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
                        "-nodes", "-days", "1", "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1",
                        "-keyout", tls_key, "-out", cert], capture_output=True, check=True)
        cert.chmod(0o600)
        subprocess.run(["openssl", "genpkey", "-algorithm", "ED25519", "-out", profile / "signer.pem"], check=True)
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, tls_key)
        service.socket = tls.wrap_socket(service.socket, server_side=True)
        service.calls = []
        thread = Thread(target=service.serve_forever, daemon=True)
        thread.start()
        try:
            config = profile / "installation.json"
            config.write_text(json.dumps({
                "origin": f"https://127.0.0.1:{service.server_port}", "clientId": "local-client",
                "scope": "nearic:connector", "installationId": "local-install", "keyId": "local-key",
                "deviceCodePath": "/device", "tokenPath": "/token", "registrationPath": "/register",
                "operationPath": "/operation", "ownerIntentPath": "/verify/{intentId}",
            }))
            config.chmod(0o600)
            # The entry point's shebang locates its Python. No agent executable or configured
            # agent account is available to either the Python dispatcher or its native child.
            env = {"HOME": str(root), "PATH": str(root / "empty-bin"), "NEARIC_INSTALL": str(profile)}
            admission = subprocess.check_output([nearic, "owner", "admission"], env=env, text=True)
            assert json.loads(admission)["publicSpki"]
            result = subprocess.run([nearic, "login"], env=env, capture_output=True,
                                    text=True, timeout=15, check=True)
            assert "Пинг Nearic доступен из всех разговоров этой установки." in result.stdout
            assert service.calls == ["/device", "/token"]
            saved = profile / "ping-grant.json"
            assert json.loads(saved.read_text())["grantId"] == "local-grant"
            assert saved.stat().st_mode & 0o777 == 0o600
            assert not (profile / "grant.json").exists()
            service.calls.clear()
            subprocess.run([nearic, "owner", "login"], env=env, capture_output=True,
                           text=True, timeout=15, check=True)
            assert service.calls == ["/device", "/token", "/register"]
            assert json.loads((profile / "grant.json").read_text())["grantId"] == "local-grant"
        finally:
            service.shutdown()
            thread.join()


if __name__ == "__main__":
    verify()
