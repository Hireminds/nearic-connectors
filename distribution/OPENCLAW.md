# Nearic для OpenClaw

Понадобятся [BOX в вашем аккаунте](https://nearic.ru/devices) и личный Gateway с одним владельцем. Все пользователи Gateway делят один вход. На общем Gateway использовать Nearic нельзя.

1. На машине с Gateway установите плагин.

   ```sh
   curl -fsSL https://raw.githubusercontent.com/Hireminds/nearic-connectors/main/install-openclaw.sh | sh
   ```

2. Запустите Gateway. Если он уже работает, выполните `openclaw gateway restart`.
3. В личном управляющем чате напишите **«Подключи мою Nearic BOX»** и подтвердите доступ по ссылке в браузере. Вернитесь в чат и попросите продолжить.

Если ссылка не появилась, выполните `openclaw mcp login nearic` на машине с Gateway. Для локального адреса возврата откройте браузер на этой же машине.

[Обновление из архива](AGENT-ADAPTERS.md#ручная-установка-и-обновление) · [Все способы подключения](../README.md#quick-start)
