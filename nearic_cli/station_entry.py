"""Run the bundled station with the platform's TLS trust policy."""

import os
from pathlib import Path
import runpy
import sys


STATION_SCRIPT = Path(__file__).resolve().parent / "station/scripts/nearic-station.py"


def configure_tls():
    if sys.platform == "darwin" and not (os.environ.get("SSL_CERT_FILE") or os.environ.get("SSL_CERT_DIR")):
        import truststore

        # This process is dedicated to the station. Configure urllib before it is imported.
        truststore.inject_into_ssl()


if __name__ == "__main__":
    configure_tls()
    runpy.run_path(str(STATION_SCRIPT), run_name="__main__")
