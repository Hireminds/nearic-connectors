"""Exercise station TLS in the Python environment of the installed wheel."""

from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import ssl
import subprocess
import sys
from tempfile import TemporaryDirectory
from threading import Thread

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import rsa
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID


SESSION = "/station/v2/session"
BUNDLES = ("/station/v2/preparations/fixture/bundle", "/station/v2/resets/fixture/bundle")
BUNDLE = b"synthetic USB bundle"
TOKEN = "A" * 43

DOWNLOADS = """
import runpy
import sys
from nearic_cli.station_entry import STATION_SCRIPT, configure_tls

configure_tls()
service = runpy.run_path(str(STATION_SCRIPT))["Service"](sys.argv[1], "A" * 43)
for path in sys.argv[2:]:
    assert service.request(path, archive=True) == b"synthetic USB bundle"
"""


def tls_fixture(directory):
    ca_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    leaf_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    serial = x509.random_serial_number()
    ca_name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, f"Nearic CI {serial}")])
    leaf_name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "localhost")])
    now = datetime.now(timezone.utc)

    def certificate(name, key, *, ca):
        builder = (
            x509.CertificateBuilder().subject_name(name).issuer_name(ca_name)
            .public_key(key.public_key()).serial_number(x509.random_serial_number())
            .not_valid_before(now - timedelta(minutes=5)).not_valid_after(now + timedelta(days=1))
            .add_extension(x509.BasicConstraints(ca=ca, path_length=None), critical=True)
            .add_extension(x509.SubjectKeyIdentifier.from_public_key(key.public_key()), critical=False)
        )
        if not ca:
            builder = (
                builder.add_extension(x509.AuthorityKeyIdentifier.from_issuer_public_key(ca_key.public_key()), False)
                .add_extension(x509.SubjectAlternativeName([x509.DNSName("localhost")]), False)
                .add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH]), False)
            )
        else:
            builder = builder.add_extension(x509.KeyUsage(False, False, False, False, False, True, True, False, False), True)
        return builder.sign(ca_key, hashes.SHA256())

    root = certificate(ca_name, ca_key, ca=True)
    ca_path, leaf_path, key_path = (directory / name for name in ("ca.pem", "leaf.pem", "leaf-key.pem"))
    ca_path.write_bytes(root.public_bytes(serialization.Encoding.PEM))
    leaf_path.write_bytes(certificate(leaf_name, leaf_key, ca=False).public_bytes(serialization.Encoding.PEM))
    key_path.write_bytes(leaf_key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
                                              serialization.NoEncryption()))
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(leaf_path, key_path)
    return context, ca_path, root.fingerprint(hashes.SHA1()).hex().upper()


@contextmanager
def trusted_ci_root(ca_path, fingerprint):
    # Only used on disposable GitHub-hosted macOS runners.
    system_keychain = "/Library/Keychains/System.keychain"
    security = ["sudo", "-n", "security"]
    list_certs = [*security, "find-certificate", "-a", "-Z", system_keychain]
    try:
        subprocess.run([*security, "add-trusted-cert", "-d", "-r", "trustRoot", "-p", "ssl",
                        "-k", system_keychain, str(ca_path)], check=True, timeout=20)
        yield
    finally:
        # remove-trusted-cert can wait for a GUI on hosted macOS runners.
        # This CA is unique to a disposable VM and its signing key stays in memory.
        if fingerprint in subprocess.check_output(list_certs, text=True, timeout=20).upper():
            subprocess.run([*security, "delete-certificate", "-Z", fingerprint, system_keychain],
                           check=True, timeout=20)
            assert fingerprint not in subprocess.check_output(list_certs, text=True, timeout=20).upper(), (
                "The temporary CA is still in the System keychain"
            )


def main(nearic):
    requests = []
    connections = []

    class Station(BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def do_GET(self):
            requests.append(self.path)
            if self.headers.get("Authorization") != "Bearer " + TOKEN:
                self.send_error(401)
                return
            response = b'{"operatorName":"Fixture"}' if self.path == SESSION else BUNDLE
            self.send_response(200)
            self.end_headers()
            self.wfile.write(response)

    env = {key: value for key, value in os.environ.items()
           if key not in ("SSL_CERT_FILE", "SSL_CERT_DIR") and not key.lower().endswith("_proxy")}
    env["NO_PROXY"] = "localhost,127.0.0.1"
    env["PYTHON_KEYRING_BACKEND"] = "keyring.backends.null.Keyring"

    with TemporaryDirectory(prefix="nearic-station-tls-") as temporary:
        directory = Path(temporary)
        context, ca_path, fingerprint = tls_fixture(directory)
        ca_dir = directory / "capath"
        ca_dir.mkdir()
        ca_hash = subprocess.check_output(["openssl", "x509", "-subject_hash", "-noout", "-in", ca_path],
                                         text=True).strip()
        (ca_dir / f"{ca_hash}.0").symlink_to(ca_path)

        class TLSStation(ThreadingHTTPServer):
            def get_request(self):
                connection, address = super().get_request()
                connections.append(address)
                try:
                    return context.wrap_socket(connection, server_side=True), address
                except OSError:
                    connection.close()
                    raise

        with TLSStation(("127.0.0.1", 0), Station) as server:
            worker = Thread(target=server.serve_forever, daemon=True)
            worker.start()

            def check(*, trusted, host="localhost", **settings):
                origin = f"https://{host}:{server.server_port}"
                before = len(requests)
                checks = (
                    ([nearic, "operator", "login", origin, "--credential-stdin"], json.dumps({"stationToken": TOKEN})),
                    ([sys.executable, "-I", "-c", DOWNLOADS, origin, *BUNDLES], None),
                )
                for command, credential in checks:
                    before_tls = len(connections)
                    result = subprocess.run(command, input=credential, capture_output=True, text=True,
                                            env=env | settings, timeout=20)
                    assert len(connections) > before_tls, result.stderr
                    if trusted:
                        assert result.returncode == 0, result.stderr
                    else:
                        assert result.returncode != 0, "Untrusted TLS was accepted"
                assert requests[before:] == ([SESSION, *BUNDLES] if trusted else [])

            try:
                check(trusted=False)
                check(trusted=True, SSL_CERT_FILE=str(ca_path))
                check(trusted=True, SSL_CERT_DIR=str(ca_dir))
                check(trusted=False, host="127.0.0.1", SSL_CERT_FILE=str(ca_path))
                if sys.platform == "darwin" and os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted":
                    with trusted_ci_root(ca_path, fingerprint):
                        check(trusted=True)
                        check(trusted=False, host="127.0.0.1")
                    check(trusted=False)
                    print("Station login and both bundle downloads use native macOS trust and verify the hostname. "
                          "The temporary CA is rejected again after cleanup.")
                print("Station rejects unknown issuers and wrong hosts. SSL_CERT_FILE and SSL_CERT_DIR work.")
            finally:
                server.shutdown()
                worker.join()


if __name__ == "__main__":
    main(sys.argv[1])
