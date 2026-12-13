import contextlib
import io
import json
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

    def test_root_login_never_reads_operator_credentials(self):
        with patch.object(os, "execve") as usb, patch.object(os, "execv") as ssh:
            with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                cli.main(["login", "https://nearic.example", "--credential-stdin"])
            usb.assert_not_called()
            ssh.assert_not_called()

    def test_usb_uses_same_interpreter_and_state(self):
        with patch.object(os, "execve") as run:
            cli.main(["operator", "login", "https://nearic.example", "--credential-stdin"])
            interpreter, command, env = run.call_args.args
            self.assertEqual(interpreter, cli.sys.executable)
            self.assertEqual(command[1:4], ["-I", "-m", "nearic_cli.station_entry"])
            self.assertEqual(command[4:], ["login", "https://nearic.example", "--credential-stdin"])
            self.assertEqual(env["NEARIC_UNIFIED_CLI"], "1")
            self.assertEqual(env.get("HOME"), os.environ.get("HOME"))
            for prefix in ([], ["operator"]):
                cli.main([*prefix, "prepare", "--pdf", "my label.pdf", "--port", "/dev/example"])
                self.assertEqual(run.call_args.args[1][4:], [
                    "prepare", "--port", "/dev/example", "--pdf", "my label.pdf",
                ])
                op = "--" + "A" * 20
                cli.main([*prefix, "label", op, "--pdf", "copy.pdf"])
                self.assertEqual(run.call_args.args[1][4:], ["label", op, "--pdf", "copy.pdf"])

    def test_reset_forwards_only_the_optional_port_to_the_packaged_station(self):
        with patch.object(os, "execve") as usb:
            for options in ([], ["--port", "/dev/console"]):
                with self.subTest(options=options):
                    cli.main(["operator", "reset", *options])
                    python, command, env = usb.call_args.args
                    self.assertEqual(python, cli.sys.executable)
                    self.assertEqual(command[1:4], ["-I", "-m", "nearic_cli.station_entry"])
                    self.assertEqual(command[4:], ["reset", *options])
                    self.assertEqual(env["NEARIC_UNIFIED_CLI"], "1")

    def test_reset_has_no_alias_or_arguments_for_bypassing_confirmation(self):
        for argv in (
            ["reset"],
            ["operator", "reset", "--yes"],
            ["operator", "reset", "--token", "fixture"],
            ["operator", "reset", "--pdf", "fixture.pdf"],
            ["operator", "reset", "--po", "/dev/console"],
        ):
            with (
                self.subTest(argv=argv),
                patch.object(os, "execve") as usb,
                contextlib.redirect_stderr(io.StringIO()),
            ):
                with self.assertRaises(SystemExit):
                    cli.main(argv)
                usb.assert_not_called()

    def test_owner_commands_forward_to_agent_independent_native_entrypoints(self):
        with tempfile.TemporaryDirectory() as profile, patch.object(cli.sys, "platform", "linux"):
            (Path(profile) / "installation.json").write_text("{}")
            with patch.dict(os.environ, NEARIC_INSTALL=profile), patch.object(os, "execv") as run:
                binary = str(cli.PACKAGE / "bin/nearic-connector")
                cli.main(["login"])
                self.assertEqual(run.call_args.args, (binary, [binary, "ping-login", profile]))
                cli.main(["owner", "login"])
                self.assertEqual(run.call_args.args, (binary, [binary, "owner-login", profile]))
                for prefix in ([], ["owner"]):
                    cli.main([*prefix, "admission"])
                    self.assertEqual(run.call_args.args, (binary, [binary, "admission", profile]))

    def test_mac_login_uses_codex_standard_oauth_for_installed_plugin(self):
        with patch.object(cli.sys, "platform", "darwin"), patch.object(cli.shutil, "which", return_value="/opt/bin/codex"):
            with patch.object(os, "execv") as run:
                cli.main(["login"])
                run.assert_called_once_with("/opt/bin/codex", ["/opt/bin/codex", "mcp", "login", "nearic"])
                cli.main(["login", "--no-browser"])
                self.assertEqual(run.call_args.args[1][-1], "--no-browser")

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

    def test_mcp_chooses_host_mode_even_when_session_configuration_is_incomplete(self):
        binary = str(cli.PACKAGE / "bin/nearic-connector")
        for settings, entry in [
            ({}, "mcp-agent"),
            ({"NEARIC_MCP_NAMESPACE": "workspace", "NEARIC_MCP_SESSION": "chat-a"}, "mcp-channel"),
            ({"NEARIC_MCP_SESSION": ""}, "mcp-channel"),
            ({"NEARIC_MCP_NAMESPACE": "workspace"}, "mcp-channel"),
        ]:
            with self.subTest(settings=settings), patch.object(cli.sys, "platform", "linux"):
                with patch.dict(os.environ, {"NEARIC_INSTALL": "/profile", **settings}, clear=True):
                    with patch.object(os, "execv") as run:
                        cli.main(["mcp"])
                        run.assert_called_once_with(binary, [binary, entry, "/profile"])

    def test_chat_is_forwarded_from_current_host_environment(self):
        profile = "/private profile"
        device = "c7e98c42-f128-47b7-ace9-1021a05544d2"
        binary = str(cli.PACKAGE / "bin/nearic-connector")
        with patch.object(cli.sys, "platform", "linux"), patch.dict(os.environ, NEARIC_INSTALL=profile):
            with patch.object(os, "execv") as run:
                for command in ("init", "ping"):
                    cli.main([command])
                    self.assertEqual(run.call_args.args, (binary, [binary, "chat-" + command, profile]))
                    cli.main([command, "--device", device])
                    self.assertEqual(run.call_args.args[1], [binary, "chat-" + command, profile, device])

    def test_chat_has_no_manual_context_argument(self):
        for args in (["init", "thread-a"], ["ping", "--thread", "thread-b"], ["init", "--d", "box"]):
            with self.subTest(args=args), contextlib.redirect_stderr(io.StringIO()):
                with patch.object(os, "execv") as run, self.assertRaises(SystemExit):
                    cli.main(args)
                run.assert_not_called()

    def test_mac_fails_closed_for_chat_commands(self):
        for command in ("init", "ping", "mcp"):
            message = io.StringIO()
            with patch.object(cli.sys, "platform", "darwin"), contextlib.redirect_stderr(message):
                with patch.object(os, "execv") as run, self.assertRaises(SystemExit):
                    cli.main([command])
                self.assertIn("context_unverified", message.getvalue())
                run.assert_not_called()

    def test_claude_setup_prints_direct_hook_for_installed_native_binary(self):
        output = io.StringIO()
        with patch.object(cli.sys, "platform", "linux"), patch.dict(os.environ, NEARIC_INSTALL="/private profile"):
            with contextlib.redirect_stdout(output):
                cli.main(["claude", "setup"])
        hook = json.loads(output.getvalue())["hooks"]["PostToolUse"][0]
        self.assertEqual(hook["matcher"], "Bash")
        self.assertEqual(hook["hooks"], [{"type": "command", "timeout": 25,
                                         "command": str(cli.PACKAGE / "bin/nearic-connector"),
                                         "args": ["claude-post-tool", "/private profile"]}])

    def test_desktop_shows_installed_marketplace_and_supported_mode(self):
        target = io.StringIO()
        with patch.object(cli.sys, "platform", "darwin"), contextlib.redirect_stdout(target):
            cli.main(["codex", "desktop"])
        self.assertIn(str(cli.PACKAGE / "marketplace"), target.getvalue())
        self.assertIn("nearic login", target.getvalue())

    def test_standalone_voice_actions_preserve_arguments(self):
        binary = str(cli.PACKAGE / "bin/nearic-connector")
        with patch.object(cli.sys, "platform", "linux"), patch.object(os, "execv") as run:
            for args in (
                ["voice", "wait", "--timeout", "0", "--json"],
                ["voice", "listen", "--session", "abc", "--json"],
                ["voice", "reply", "--stdin", "--turn", "abc"],
                ["voice", "progress", "Проверяю сборку", "--json"],
                ["wrap", "--session", "demo", "--", "agent", "--json"],
            ):
                with self.subTest(args=args):
                    cli.main(args)
                    self.assertEqual(run.call_args.args, (binary, [binary, *args]))

    def test_voice_and_voice_bridge_dispatch_and_skill_sync(self):
        binary = str(cli.PACKAGE / "bin/nearic-connector")
        with patch.object(cli.sys, "platform", "linux"), patch.dict(os.environ, NEARIC_INSTALL="/private profile"):
            with patch.object(os, "execv") as run:
                cli.main(["voice", "--progress", "all", "--policy", "steer", "--wake-word", "tamagent", "--json"])
                self.assertEqual(
                    run.call_args.args,
                    (binary, [binary, "voice", "--progress", "all", "--policy", "steer", "--wake-word", "tamagent", "--json"]),
                )
                cli.main(["voice-bridge", "--adapter", "claude_code", "--daemon"])
                self.assertEqual(
                    run.call_args.args,
                    (binary, [binary, "voice-bridge", "--adapter", "claude_code", "--daemon"]),
                )
        with patch.object(cli.sys, "platform", "darwin"), patch.dict(os.environ, NEARIC_INSTALL="/private profile"):
            with patch.object(os, "execv") as run:
                cli.main(["voice-bridge", "--daemon", "--auto-exit", "--json"])
                self.assertEqual(
                    run.call_args.args,
                    (binary, [binary, "voice-bridge", "--daemon", "--auto-exit", "--json"]),
                )
                cli.main(["voice-bridge", "--ensure"])
                self.assertEqual(
                    run.call_args.args,
                    (binary, [binary, "voice-bridge", "--ensure"]),
                )

        repo = Path(__file__).resolve().parents[2]
        cli_skill = (repo / "skills/nearic/SKILL.md").read_text(encoding="utf-8")
        runtime_skill = (repo / "distribution/runtime/skills/nearic/SKILL.md").read_text(encoding="utf-8")
        remote_skill = (repo / "distribution/remote/skills/nearic/SKILL.md").read_text(encoding="utf-8")
        legacy_skill = (repo / "distribution/legacy/skills/nearic/SKILL.md").read_text(encoding="utf-8")
        self.assertIn("nearic voice", cli_skill)
        self.assertIn("nearic voice-bridge", cli_skill)
        self.assertIn("[voice]", cli_skill)
        self.assertIn("nearic_use", runtime_skill)
        self.assertIn("nearic_continue", runtime_skill)
        self.assertIn("nearic_voice_settings", runtime_skill)
        self.assertNotIn("nearic connect --json", runtime_skill)
        self.assertIn("nearic_voice_settings", remote_skill)
        self.assertIn("voiceWakeCapable: false", remote_skill)
        self.assertIn("nearic_voice_settings", legacy_skill)
