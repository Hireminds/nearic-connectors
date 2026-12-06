"""USB commands shared by the release and the legacy wheel."""

import argparse
import os
import re
import sys


DEFAULT_STATION_ORIGIN = "https://nearic.ru"


class CommandParser(argparse.ArgumentParser):
    def _parse_optional(self, arg_string):
        # A base64url operation ID may start with "-" or even "--".
        if self.prog == "nearic operator label" and re.fullmatch(r"-[A-Za-z0-9_-]{20}[AQgw]", arg_string):
            return None
        return super()._parse_optional(arg_string)


def add_operator(commands):
    operator = commands.add_parser("operator", help="вход оператора, подготовка, сброс и этикетки")
    operator_actions = operator.add_subparsers(dest="action", required=True)
    login = operator_actions.add_parser(
        "login", help="сохранить личный токен в системном хранилище"
    )
    login.add_argument("origin", nargs="?", metavar="HTTPS_ORIGIN",
                       help=f"адрес стенда, обычный вход использует {DEFAULT_STATION_ORIGIN}")
    login.add_argument("--credential-stdin", action="store_true",
                       help="прочитать выданный сервисом JSON из канала stdin")
    prepare = operator_actions.add_parser("prepare", help="прошить подключённую колонку и напечатать этикетку")
    reset = operator_actions.add_parser(
        "reset", help="вернуть подключённую колонку к первому запуску",
        description="Сбросит настройки и прежнюю привязку BOX после подтверждения серийного номера.",
        allow_abbrev=False,
    )
    for command in (prepare, reset):
        command.add_argument("--port", metavar="PORT", help="USB-порт для выбора между несколькими устройствами")
    label = operator_actions.add_parser("label", help="повторно напечатать этикетку")
    label.add_argument("operation", metavar="OPERATION")
    for command in (prepare, label):
        command.add_argument("--pdf", metavar="FILE", help="сохранить этикетку в PDF")


def station(args):
    command = [args.action]
    if args.action == "login":
        if args.origin or not os.environ.get("NEARIC_STATION_ORIGIN"):
            # A fresh token must go to the default pilot or an explicit override.
            command.append(args.origin or DEFAULT_STATION_ORIGIN)
        if args.credential_stdin:
            command.append("--credential-stdin")
    elif args.action == "label":
        # Canonical base64url identifiers may start with a hyphen.
        command.append(args.operation)
    elif args.port:
        command.extend(["--port", args.port])
    if getattr(args, "pdf", None):
        command.extend(["--pdf", args.pdf])
    env = dict(os.environ, NEARIC_UNIFIED_CLI="1")
    os.execve(sys.executable, [sys.executable, "-I", "-m", "nearic_cli.station_entry", *command], env)


if __name__ == "__main__":
    cli = CommandParser(prog="nearic", allow_abbrev=False)
    add_operator(cli.add_subparsers(dest="command", required=True))
    station(cli.parse_args())
