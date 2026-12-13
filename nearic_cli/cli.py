"""Public command for operator and connector workflows."""

import argparse
from importlib.metadata import version
import json
import os
from pathlib import Path
import shlex
import shutil
import sys

from .operator_cli import CommandParser, add_operator, station


PACKAGE = Path(__file__).resolve().parent


def parser():
    cli = CommandParser(
        prog="nearic", description="Подготовка колонки по USB и подключение BOX к разговору.",
        allow_abbrev=False,
    )
    cli.add_argument("--version", action="version", version=version("nearic"))
    commands = cli.add_subparsers(dest="command", required=True, metavar="КОМАНДА")
    ping_login = commands.add_parser(
        "login", help="войти в Nearic для пинга своих колонок", allow_abbrev=False,
        description="Подтвердите в браузере доступ к пингу из всех разговоров этого подключения.",
    )
    ping_login.add_argument("--no-browser", action="store_true", help="открыть ссылку вручную на Mac")
    commands.add_parser("admission", help="показать публичные данные Linux-установки")
    add_operator(commands)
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
    connector = commands.add_parser("codex", help="подключить существующий разговор Codex")
    actions = connector.add_subparsers(dest="action", required=True)
    for action, hint in (
        ("login", "войти как владелец колонки на SSH-хосте"),
        ("check", "проверить установленный SSH-профиль"),
        ("admission", "показать публичные данные установки SSH"),
        ("desktop", "показать подключение плагина Nearic в Codex Desktop на Mac"),
    ):
        actions.add_parser(action, help=hint)
    resume = actions.add_parser("resume", help="обратиться к колонке из существующего разговора")
    resume.add_argument("thread", metavar="THREAD")
    resume.add_argument("prompt", nargs="?", metavar="PROMPT")
    voice = commands.add_parser("voice", help="настроить голосовой режим сессии и слово активации", allow_abbrev=False)
    voice.add_argument("--progress", choices=("off", "auto", "all"), help="режим озвучки промежуточных шагов")
    voice.add_argument("--policy", choices=("steer", "queue", "interrupt"), help="политика подачи реплики в занятого агента")
    voice.add_argument("--wake-word", choices=("nearic", "claw", "claude", "codex", "tamagent"), help="слово активации споттера BOX")
    voice.add_argument("--device", metavar="DEVICE_ID", help="идентификатор BOX")
    voice.add_argument("--json", action="store_true", help="вывести ответ в JSON")
    voice.add_argument("operation", nargs=argparse.REMAINDER, help="wait, listen, reply или progress с параметрами CLI")
    wrap = commands.add_parser("wrap", help="запустить CLI с голосовым вводом через PTY", allow_abbrev=False)
    wrap.add_argument("--session", metavar="NAME_OR_ID")
    wrap.add_argument("child", nargs=argparse.REMAINDER, help="команда и её аргументы")
    vb = commands.add_parser("voice-bridge", help="запустить фоновый голосовой мост локальных сессий", allow_abbrev=False)
    vb.add_argument("--adapter", choices=("auto", "codex", "claude_code"), default=None, help="целевой локальный рантайм (по умолчанию auto)")
    vb.add_argument("--daemon", action="store_true", help="держать постоянный голосовой мост")
    vb.add_argument("--auto-exit", action="store_true", help="завершить демон при отсутствии активных сессий на машине")
    vb.add_argument("--ensure", action="store_true", help="поднять фоновый мост под капотом при наличии сессий")
    vb.add_argument("--stop", action="store_true", help="остановить фоновый голосовой мост")
    vb.add_argument("--check", action="store_true", help="проверить готовность голосового моста")
    vb.add_argument("--json", action="store_true", help="вывести ответ в JSON")
    return cli


def connector(args, cli, *, legacy_owner_login=False):
    if args.command == "codex" and args.action == "desktop":
        if sys.platform != "darwin":
            print("Плагин Codex Desktop устанавливается на Mac. На Mac выполните nearic codex desktop.")
            return
        marketplace = PACKAGE / "marketplace"
        print("В профиле Codex Desktop на этом Mac выполните:")
        print("  codex plugin marketplace add", shlex.quote(str(marketplace)))
        print("  codex plugin add nearic@nearic-local")
        print("Установите Nearic в разделе «Плагины» приложения. "
              "Затем подключите Nearic через браузер в Codex Desktop или командой nearic login.")
        return
    voice_command = args.command in ("voice", "voice-bridge", "wrap")
    chat_command = args.command in ("init", "ping", "mcp") or voice_command
    if legacy_owner_login and sys.platform != "linux":
        cli.error("Прежний nearic owner login для привязки доступен на Linux. Для пинга используйте nearic login.")
    if args.command == "login" and sys.platform == "darwin":
        codex = shutil.which("codex")
        if not codex:
            cli.error("Установите команду codex в PATH или подключите Nearic в разделе «Плагины» Codex Desktop.")
        command = [codex, "mcp", "login", "nearic"]
        if args.no_browser:
            command.append("--no-browser")
        os.execv(codex, command)
        return
    if sys.platform != "linux" and not (sys.platform == "darwin" and voice_command):
        if args.command == "admission":
            cli.error("Регистрация подписывающего коннектора поддерживается на Linux.")
        if args.command == "claude":
            cli.error("Настройка Nearic для Claude Code доступна на Linux.")
        if chat_command:
            cli.error("context_unverified: на Mac вызовите Nearic из разговора в Codex Desktop. "
                      "Установка плагина: nearic codex desktop.")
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
    if args.command == "login":
        command = ["owner-login" if legacy_owner_login else "ping-login", str(profile)]
    elif args.command == "admission":
        command = ["admission", str(profile)]
    elif args.command == "mcp":
        session_host = "NEARIC_MCP_NAMESPACE" in os.environ or "NEARIC_MCP_SESSION" in os.environ
        command = ["mcp-channel" if session_host else "mcp-agent", str(profile)]
    elif args.command in ("init", "ping"):
        command = ["chat-" + args.command, str(profile)]
        if args.device is not None:
            command.append(args.device)
    elif args.command == "voice":
        command = ["voice"]
        if args.progress:
            command.extend(["--progress", args.progress])
        if args.policy:
            command.extend(["--policy", args.policy])
        if args.wake_word:
            command.extend(["--wake-word", args.wake_word])
        if args.device:
            command.extend(["--device", args.device])
        if args.json:
            command.append("--json")
        if args.operation:
            if args.operation[0] not in ("wait", "listen", "reply", "progress") or len(command) != 1:
                cli.error("Укажите голосовую команду отдельно от настроек.")
            command.extend(args.operation)
    elif args.command == "wrap":
        command = ["wrap"]
        if args.session:
            command.extend(["--session", args.session])
        command.extend(args.child)
    elif args.command == "voice-bridge":
        command = ["voice-bridge"]
        if args.adapter:
            command.extend(["--adapter", args.adapter])
        if args.daemon:
            command.append("--daemon")
        if args.auto_exit:
            command.append("--auto-exit")
        if args.ensure:
            command.append("--ensure")
        if args.stop:
            command.append("--stop")
        if args.check:
            command.append("--check")
        if args.json:
            command.append("--json")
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
    if argv[:2] == ["owner", "login"]:
        legacy = argparse.ArgumentParser(
            prog="nearic owner login", allow_abbrev=False,
            description="Прежний Linux-вход для временного разрешения голосовой привязки.",
        )
        legacy.add_argument("--no-browser", action="store_true", help=argparse.SUPPRESS)
        args = legacy.parse_args(argv[2:], namespace=argparse.Namespace(command="login"))
        return connector(args, legacy, legacy_owner_login=True)
    if argv[0] in ("prepare", "label"):
        argv.insert(0, "operator")
    elif argv[:2] == ["owner", "admission"]:
        argv = argv[1:]
    args = cli.parse_args(argv)
    if args.command == "operator":
        return station(args)
    return connector(args, cli)
