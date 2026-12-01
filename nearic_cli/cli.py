"""Public command for operator and connector workflows."""

import argparse
from importlib.metadata import version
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
        prog="nearic", description="Подготовка колонки по USB и подключение к Codex.",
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
    commands.add_parser("mcp", help="запустить MCP по stdio для разговора, выбранного хостом")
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
    if sys.platform != "linux":
        if args.command == "mcp":
            cli.error("Авторизованный MCP-сервер этого выпуска работает на Linux-хосте подключения.")
        cli.error("Для Codex Desktop на Mac выполните nearic codex desktop. "
                  "Для входа через SSH запустите команду на Linux-хосте.")
    profile = Path(os.environ.get("NEARIC_INSTALL") or Path.home() / ".config/nearic/connector")
    if not profile.is_absolute():
        cli.error("Укажите абсолютный путь к существующему SSH-профилю в NEARIC_INSTALL.")
    if not (profile / "installation.json").is_file():
        cli.error(f"Профиль подключения Codex не настроен в {profile}. "
                  "Укажите каталог существующей установки в NEARIC_INSTALL "
                  "или настройте профиль по инструкции выпуска.")
    binary = str(PACKAGE / "bin/nearic-connector")
    if args.command == "mcp":
        command = ["mcp-channel", str(profile)]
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
                  "для подключения Codex — nearic codex login.")
    args = cli.parse_args(argv)
    if args.command in ("codex", "mcp"):
        return connector(args, cli)
    return station(args)
