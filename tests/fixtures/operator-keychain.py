"""Smoke-test an installed macOS CLI with a disposable Keychain and loopback HTTPS."""
import argparse
import base64
import contextlib
import http.server
import json
import os
from pathlib import Path
import secrets
import shlex
import ssl
import subprocess
import sys
import tempfile
import threading


def security(*args, output=False):
    return subprocess.run(
        ["/usr/bin/security", *map(str, args)], check=True, text=True,
        stdout=subprocess.PIPE if output else subprocess.DEVNULL,
    ).stdout


@contextlib.contextmanager
def temporary_keychain(path):
    # The hosted runner is disposable. Keep its existing chains out of the
    # search list so writing either Nearic item can only touch this fixture.
    default, = shlex.split(security("default-keychain", "-d", "user", output=True))
    search = shlex.split(security("list-keychains", "-d", "user", output=True))
    password = secrets.token_urlsafe(24)
    security("create-keychain", "-p", password, path)
    try:
        security("list-keychains", "-d", "user", "-s", path)
        security("default-keychain", "-d", "user", "-s", path)
        security("unlock-keychain", "-p", password, path)
        active = shlex.split(security("list-keychains", "-d", "user", output=True))
        if [Path(item).resolve() for item in active] != [path.resolve()]:
            raise RuntimeError("Test Keychain was not isolated")
        yield
    finally:
        security("default-keychain", "-d", "user", "-s", default)
        security("list-keychains", "-d", "user", "-s", *search)
        security("delete-keychain", path)


def encode(value):
    return base64.urlsafe_b64encode(value).decode().rstrip("=")


def verify(cli, directory):
    token = encode(secrets.token_bytes(32))
    device = encode(secrets.token_bytes(16))
    operation = encode(secrets.token_bytes(16))
    requests = []
    label_route = f"/station/v2/preparations/{operation}/label"

    class Service(http.server.BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_GET(self):
            requests.append(self.path)
            if self.headers.get("Authorization") != "Bearer " + token:
                self.send_error(401)
                return
            if self.path == "/station/v2/session":
                result = {"operatorName": "Test Operator"}
            elif self.path == label_route:
                result = {"status": "ready", "operationId": operation, "deviceId": device,
                          "label": {"serial": "TEST-1", "qrPayload": device}}
            else:
                self.send_error(404)
                return
            data = json.dumps(result).encode()
            self.send_response(200)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    cert = directory / "loopback.pem"
    key = directory / "loopback.key"
    config = directory / "openssl.cnf"
    config.write_text("[req]\ndistinguished_name=dn\nx509_extensions=tls\nprompt=no\n"
                      "[dn]\nCN=localhost\n[tls]\nsubjectAltName=DNS:localhost\n")
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                    "-days", "1", "-config", config, "-out", cert, "-keyout", key],
                   check=True, stderr=subprocess.DEVNULL)
    env = dict(os.environ, SSL_CERT_FILE=str(cert), NO_PROXY="localhost,127.0.0.1",
               PYTHON_KEYRING_BACKEND="keyring.backends.macOS.Keyring")
    def invoke(*args, stdin=""):
        result = subprocess.run([cli, *args], cwd=directory, input=stdin, text=True,
                                env=env, capture_output=True, timeout=30)
        if token in result.stdout + result.stderr:
            raise RuntimeError("The CLI printed the operator credential")
        if result.returncode:
            raise RuntimeError(f"nearic {args[0]} failed: {result.stderr.strip()}")

    with http.server.HTTPServer(("127.0.0.1", 0), Service) as api:
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(cert, key)
        api.socket = context.wrap_socket(api.socket, server_side=True)
        origin = f"https://localhost:{api.server_port}"
        thread = threading.Thread(target=api.serve_forever, daemon=True)
        thread.start()
        try:
            keychain = directory / "nearic.keychain-db"
            with temporary_keychain(keychain):
                invoke("operator", "login", origin, "--credential-stdin",
                       stdin=json.dumps({"stationToken": token}))
                # Ask for item metadata; never read the secret into CI output.
                security("find-generic-password", "-s", "nearic-station", "-a", origin, keychain)
                security("find-generic-password", "-s", "nearic-station-profile", "-a", "origin", keychain)
                pdf = directory / "label.pdf"
                invoke("label", operation, "--pdf", pdf)
                if not pdf.read_bytes().startswith(b"%PDF-") or requests != ["/station/v2/session", label_route]:
                    raise RuntimeError("The new CLI process did not re-use the original credential")
        finally:
            api.shutdown()
            thread.join()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("installed_cli", type=Path)
    args = parser.parse_args()
    if sys.platform != "darwin" or os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted":
        sys.exit("This fixture must run on a disposable GitHub-hosted Mac")
    with tempfile.TemporaryDirectory() as work:
        verify(args.installed_cli.resolve(strict=True), Path(work))
    print("PASS: installed Nearic persisted the operator credential in macOS Keychain and reprinted the label from a new process")
