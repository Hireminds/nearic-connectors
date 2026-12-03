import contextlib
import io
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from nearic_cli import cli


class DispatchTests(unittest.TestCase):
    def setUp(self):
        metadata = patch.object(cli, "version", return_value="1.2.3")
        metadata.start()
        self.addCleanup(metadata.stop)

    def test_ambiguous_login_stops_before_reading_credentials(self):
        with patch.object(os, "execve") as usb, patch.object(os, "execv") as ssh:
            message = io.StringIO()
            with contextlib.redirect_stderr(message), self.assertRaises(SystemExit):
                cli.main(["login"])
            self.assertIn("nearic operator login", message.getvalue())
            self.assertIn("nearic codex login", message.getvalue())
            usb.assert_not_called()
            ssh.assert_not_called()

    def test_usb_uses_same_interpreter_and_state(self):
        with patch.object(os, "execve") as run:
            cli.main(["operator", "login", "https://nearic.example", "--credential-stdin"])
            interpreter, command, env = run.call_args.args
            self.assertEqual(interpreter, cli.sys.executable)
            self.assertEqual(command[1:3], ["-I", str(cli.PACKAGE / "station/scripts/nearic-station.py")])
            self.assertEqual(command[3:], ["login", "https://nearic.example", "--credential-stdin"])
            self.assertEqual(env["NEARIC_UNIFIED_CLI"], "1")
            self.assertEqual(env.get("HOME"), os.environ.get("HOME"))
            cli.main(["prepare", "--pdf", "my label.pdf", "--port", "/dev/example"])
            self.assertEqual(run.call_args.args[1][3:], [
                "prepare", "--port", "/dev/example", "--pdf", "my label.pdf",
            ])
            op = "--" + "A" * 20
            cli.main(["label", op, "--pdf", "copy.pdf"])
            self.assertEqual(run.call_args.args[1][3:], ["label", op, "--pdf", "copy.pdf"])

    def test_codex_uses_original_installation_and_separate_arguments(self):
        with tempfile.TemporaryDirectory() as profile, patch.object(cli.sys, "platform", "linux"):
            (Path(profile) / "installation.json").write_text("{}")
            with patch.dict(os.environ, NEARIC_INSTALL=profile), patch.object(os, "execv") as run:
                cli.main(["codex", "login"])
                binary = str(cli.PACKAGE / "bin/nearic-connector")
                self.assertEqual(run.call_args.args, (binary, [binary, "login", profile]))
                cli.main(["codex", "resume", "thread-id", "запрос с пробелом"])
                self.assertEqual(run.call_args.args[1][1:], [
                    "codex", profile, "resume", "thread-id", "запрос с пробелом",
                ])
                with patch.object(cli.sys.stdin, "isatty", return_value=False):
                    with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                        cli.main(["codex", "resume", "thread-id"])
                self.assertEqual(run.call_count, 2)

    def test_session_host_uses_shared_channel_entrypoint(self):
        with tempfile.TemporaryDirectory() as profile, patch.object(cli.sys, "platform", "linux"):
            (Path(profile) / "installation.json").write_text("{}")
            with patch.dict(os.environ, NEARIC_INSTALL=profile), patch.object(os, "execv") as run:
                cli.main(["mcp"])
                binary = str(cli.PACKAGE / "bin/nearic-connector")
                run.assert_called_once_with(binary, [binary, "mcp-channel", profile])

    def test_desktop_shows_installed_marketplace_and_supported_mode(self):
        target = io.StringIO()
        with patch.object(cli.sys, "platform", "darwin"), contextlib.redirect_stdout(target):
            cli.main(["codex", "desktop"])
        self.assertIn(str(cli.PACKAGE / "marketplace"), target.getvalue())
        self.assertIn("nearic_check_context", target.getvalue())
