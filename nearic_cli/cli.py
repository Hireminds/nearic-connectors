"""Public command for operator and connector workflows."""

import argparse
from importlib.metadata import version
import json
import os
from pathlib import Path
import re
import shlex
import sys


PACKAGE = Path(__file__).resolve().parent


class CommandParser(argparse.ArgumentParser):
    def _parse_optional(self, arg_string):
        # A base64url operation ID may start with "-" or even "--".
        if self.prog == "nearic label" and re.fullmatch(r"-[A-Za-z0-9_-]{20}[AQgw]", arg_string):
            return None
        return super()._parse_optional(arg_string)


def parser():
    cli = CommandParser(
        prog="nearic", description="Подготовка колонки по USB и подключение BOX к разговору.",
        allow_abbrev=False,
    )
    cli.add_argument("--version", action="version", version=version("nearic"))
    commands = cli.add_subparsers(dest="command", required=True, metavar="КОМАНДА")
    operator = commands.add_parser("operator", help="личный допуск оператора USB")
    login = operator.add_subparsers(dest="action", required=True).add_parser(
        "login", help="сохранить личный токен в системном хранилище"
    )
    login.add_argument("origin", nargs="?", metavar="HTTPS_ORIGIN",
                       help="адрес сервиса для первого входа")
    login.add_argument("--credential-stdin", action="store_true",
                       help="прочитать выданный сервисом JSON из канала stdin")
    prepare = commands.add_parser("prepare", help="прошить подключённую колонку и напечатать этикетку")
    prepare.add_argument("--port", help="USB-порт для выбора между несколькими устройствами")
    label = commands.add_parser("label", help="повторно напечатать этикетку")
    label.add_argument("operation", metavar="OPERATION")
    for command in (prepare, label):
        command.add_argument("--pdf", metavar="FILE", help="сохранить этикетку в PDF")
    for name, hint in (
        ("init", "подключить BOX к текущему разговору"),
        ("ping", "запросить живой статус BOX из текущего разговора"),
    ):
        chat = commands.add_parser(name, help=hint, allow_abbrev=False)
        chat.add_argument("--device", metavar="DEVICE_ID", help="выбрать BOX из предложенного списка")
    commands.add_parser("mcp", help="запустить Nearic MCP по stdio")
    claude = commands.add_parser("claude", help="настроить подключение Claude Code")
    claude.add_subparsers(dest="action", required=True).add_parser(
        "setup", help="показать настройки PostToolUse для Claude Code на Linux"
    )
    owner = commands.add_parser("owner", help="доступ владельца к BOX для коннекторов")
    owner_actions = owner.add_subparsers(dest="action", required=True)
    owner_actions.add_parser("login", help="подтвердить вход владельца в Nearic")
    owner_actions.add_parser("admission", help="показать публичные данные установки")
    connector = commands.add_parser("codex", help="подключить существующий разговор Codex")
    actions = connector.add_subparsers(dest="action", required=True)
    for action, hint in (
        ("login", "войти как владелец колонки на SSH-хосте"),
        ("check", "проверить установленный SSH-профиль"),
        ("admission", "показать публичные данные установки SSH"),
        ("desktop", "показать подключение диагностического плагина в Codex Desktop на Mac"),
    ):
        actions.add_parser(action, help=hint)
    resume = actions.add_parser("resume", help="обратиться к колонке из существующего разговора")
    resume.add_argument("thread", metavar="THREAD")
    resume.add_argument("prompt", nargs="?", metavar="PROMPT")
    return cli


def station(args):
    script = PACKAGE / "station/scripts/nearic-station.py"
    command = [args.command]
    if args.command == "operator":
        command = ["login"]
        if args.origin:
            command.append(args.origin)
        if args.credential_stdin:
            command.append("--credential-stdin")
    elif args.command == "label":
        # Canonical base64url identifiers may start with a hyphen.
        command.append(args.operation)
    elif args.port:
        command.extend(["--port", args.port])
    if getattr(args, "pdf", None):
        command.extend(["--pdf", args.pdf])
    env = dict(os.environ, NEARIC_UNIFIED_CLI="1")
    os.execve(sys.executable, [sys.executable, "-I", str(script), *command], env)


def connector(args, cli):
    if args.command == "codex" and args.action == "desktop":
        if sys.platform != "darwin":
            print("Плагин Codex Desktop устанавливается на Mac. На Mac выполните nearic codex desktop.")
            return
        marketplace = PACKAGE / "marketplace"
        print("В профиле Codex Desktop на этом Mac выполните:")
        print("  codex plugin marketplace add", shlex.quote(str(marketplace)))
        print("  codex plugin add nearic@nearic-local")
        print("Откройте существующий разговор и вызовите nearic_check_context. "
              "Этот выпуск плагина поддерживает диагностику.")
        return
    chat_command = args.command in ("init", "ping", "mcp")
    if sys.platform != "linux":
        if args.command == "owner":
            cli.error("Вход владельца и регистрация коннектора этого выпуска доступны на Linux.")
        if args.command == "claude":
            cli.error("Настройка Nearic для Claude Code доступна на Linux.")
        if chat_command:
            cli.error("context_unverified: для этого хоста не подтверждён защищённый адаптер. "
                      "На Mac для диагностики выполните nearic codex desktop.")
        cli.error("Для Codex Desktop на Mac выполните nearic codex desktop. "
                  "Для входа через SSH запустите команду на Linux-хосте.")
    profile = Path(os.environ.get("NEARIC_INSTALL") or Path.home() / ".config/nearic/connector")
    if not profile.is_absolute():
        cli.error("Укажите абсолютный путь к существующему профилю коннектора в NEARIC_INSTALL.")
    binary = str(PACKAGE / "bin/nearic-connector")
    if args.command == "claude":
        hook = {"type": "command", "command": binary,
                "args": ["claude-post-tool", str(profile)], "timeout": 25}
        print(json.dumps({"hooks": {"PostToolUse": [{"matcher": "Bash", "hooks": [hook]}]}}, indent=2))
        return
    if not chat_command and not (profile / "installation.json").is_file():
        cli.error(f"Профиль коннектора Nearic не настроен в {profile}. "
                  "Укажите каталог существующей установки в NEARIC_INSTALL "
                  "или настройте профиль по инструкции выпуска.")
    if args.command == "owner":
        command = ["owner-login" if args.action == "login" else "admission", str(profile)]
    elif args.command == "mcp":
        session_host = "NEARIC_MCP_NAMESPACE" in os.environ or "NEARIC_MCP_SESSION" in os.environ
        command = ["mcp-channel" if session_host else "mcp-agent", str(profile)]
    elif args.command in ("init", "ping"):
        command = ["chat-" + args.command, str(profile)]
        if args.device is not None:
            command.append(args.device)
    elif args.action == "resume":
        prompt = args.prompt
        if prompt is None and sys.stdin.isatty():
            try:
                prompt = input("Запрос для существующего разговора: ")
            except EOFError:
                prompt = None
        if not prompt or not prompt.strip():
            cli.error("Введите запрос или передайте его аргументом после идентификатора разговора.")
        command = ["codex", str(profile), "resume", args.thread, prompt]
    else:
        command = [args.action, str(profile)]
    os.execv(binary, [binary, *command])


def main(argv=None):
    cli = parser()
    argv = list(sys.argv[1:] if argv is None else argv)
    if not argv:
        cli.print_help()
        return 0
    if argv[0] == "login":
        cli.error("Для подготовки по USB выполните nearic operator login, "
                  "для подключения владельца — nearic owner login.")
    args = cli.parse_args(argv)
    if args.command in ("codex", "claude", "owner", "mcp", "init", "ping"):
        return connector(args, cli)
    return station(args)
