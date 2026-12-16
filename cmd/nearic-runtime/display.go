package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

const help = `Nearic CLI

Владелец BOX
  nearic connect [--session ИМЯ] [--title НАЗВАНИЕ]   Подключить BOX и при необходимости войти
  nearic status                   Показать состояние текущего разговора
  nearic sessions                 Показать сессии
  nearic ask --question JSON      Задать вопрос в текущей сессии
  nearic ask --request-id UUID    Прочитать ответ на заданный вопрос
  nearic ping                     Проверить связь с BOX
  nearic continue                 Продолжить запрос
  nearic cancel                   Отменить запрос
  nearic disconnect               Отключить текущий разговор
  nearic voice                    Настроить озвучивание шагов, политику вброса и имя активации
  nearic voice wait [--timeout SEC] Ждать одну реплику с BOX (0 или без флага — бессрочно)
  nearic voice reply [--turn ID] TEXT     Отправить ответ на BOX
  nearic voice progress [--turn ID] TEXT  Передать промежуточный статус
  nearic voice listen [--json]    Получать реплики с BOX непрерывно в формате NDJSON
  Для wait, listen, reply и progress можно указать --session ID, для отправки текста — --stdin.
  nearic wrap [--session NAME_OR_ID] -- КОМАНДА   Запустить CLI с голосовым вводом через PTY
  nearic voice-bridge             Запустить фоновый голосовой мост для открытых разговоров
  nearic login                    Войти без подключения BOX
  nearic logout                   Выйти во всех разговорах профиля

Оператор
  nearic operator login           Войти по служебному токену
  nearic operator prepare         Подготовить BOX по USB
  nearic operator label ID        Повторно получить этикетку
  nearic operator reset           Сбросить BOX с подтверждением

  nearic doctor                   Проверить права каталога профиля
  nearic --version                Показать версию
  nearic mcp                      Запустить локальный сервер для агента

Для одного шага в формате JSON добавьте --json к команде владельца.
Для выбора BOX используйте --device ID, для продолжения запроса — --request-id ID.`

func display(r core.RuntimeResult) error {
	if r["questionId"] != nil {
		return json.NewEncoder(os.Stdout).Encode(r)
	}
	var view struct {
		Outcome, Message, Stage, Account, RequestID, Session, DeviceID, DeviceName, FirmwareVersion, BindingURL string
		UptimeMs                                                                                                uint64
		MayHaveStarted                                                                                          bool
		Operations                                                                                              []struct{ RequestID, Action string }
		SignedIn                                                                                                bool
		Device                                                                                                  struct{ Name string }
		Sessions                                                                                                []struct {
			Session, DeviceName, Title string
			VoiceActive                bool
			Active                     bool
		}
		DesiredWakeWord struct{ WordID, DisplayName string }
		SessionVoice    struct{ VoiceProgress, MidWorkPolicy string }
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, &view); err != nil {
		return err
	}
	switch view.Outcome {
	case "connected":
		fmt.Printf("Подключена BOX %q. Сессия %q.\n", view.Device.Name, view.Session)
	case "sessions", "status":
		if !view.SignedIn {
			fmt.Println("Вход не выполнен. Выполните nearic connect.")
			return nil
		}
		if view.Account != "" {
			fmt.Printf("Аккаунт Nearic %q.\n", view.Account)
		} else {
			fmt.Println("Вход в Nearic выполнен.")
		}
		if view.Outcome == "sessions" {
			if len(view.Sessions) == 0 {
				fmt.Println("Нет подключённых сессий.")
			}
			for _, s := range view.Sessions {
				mark := " "
				if s.Active {
					mark = "*"
				}
				fmt.Printf("%s %q — %q", mark, s.Session, s.DeviceName)
				if s.Title != "" {
					fmt.Printf(" · %q", s.Title)
				}
				if s.VoiceActive {
					fmt.Print(" · получает голос")
				}
				fmt.Println()
			}
		} else if view.DeviceName != "" {
			fmt.Printf("BOX %q. Сессия %q. Для проверки связи выполните nearic ping.\n", view.DeviceName, view.Session)
		} else {
			fmt.Println("Для подключения BOX выполните nearic connect.")
		}
	case "ok":
		fmt.Printf("BOX ответила. Прошивка %s. Время работы %d с.\n", view.FirmwareVersion, view.UptimeMs/1000)
	case "authorization_pending":
		showLogin(os.Stdout, r)
		fmt.Println("После подтверждения выполните nearic continue.")
	case "pending":
		fmt.Printf("Ответ ожидается. Выполните nearic continue --request-id %s.\n", view.RequestID)
	case "logged_out":
		fmt.Println("Выполнен выход из профиля владельца.")
	case "disconnected":
		fmt.Println("Разговор отключён.")
	case "voice_settings":
		if view.DesiredWakeWord.WordID != "" {
			fmt.Printf("Голосовые настройки: слово активации %q (%s)", view.DesiredWakeWord.DisplayName, view.DesiredWakeWord.WordID)
			if view.SessionVoice.VoiceProgress != "" {
				fmt.Printf(", прогресс шагов %q, вброс реплик %q", view.SessionVoice.VoiceProgress, view.SessionVoice.MidWorkPolicy)
			}
			fmt.Println(".")
		} else if view.SessionVoice.VoiceProgress != "" {
			fmt.Printf("Голосовые настройки: прогресс шагов %q, вброс реплик %q.\n", view.SessionVoice.VoiceProgress, view.SessionVoice.MidWorkPolicy)
		} else {
			fmt.Println("Голосовые настройки обновлены.")
		}
	case "cancelled", "transfer_declined":
		if view.MayHaveStarted {
			fmt.Println("Ожидание прекращено. BOX уже могла получить команду.")
		} else if view.Message != "" {
			fmt.Println(view.Message)
		} else {
			fmt.Println("Операция отменена.")
		}
	case "transfer_required":
		return fmt.Errorf("перенос сессии %q на BOX %q (%s) отключит прежний разговор и заменит текущий выбор. Для подтверждения выполните nearic continue --request-id %s в этом интерактивном терминале", view.Session, view.DeviceName, view.DeviceID, view.RequestID)
	case "operation_required":
		for _, op := range view.Operations {
			fmt.Printf("%s  %s\n", op.Action, op.RequestID)
		}
		return fmt.Errorf("выберите запрос через nearic continue --request-id ID или nearic cancel --request-id ID. Чтобы сравнить ожидающие переносы, посмотрите имя и ID каждой BOX через nearic continue --request-id ID --json")
	case "authentication_required":
		return fmt.Errorf("сначала войдите и подключите BOX командой nearic connect")
	case "connect_required":
		return fmt.Errorf("подключите BOX командой nearic connect")
	case "request_not_found":
		return fmt.Errorf("такой запрос или сессия здесь недоступны. Для выбора сессии выполните nearic sessions. Недавние запросы этого разговора доступны через nearic status --json")
	case "request_conflict":
		return fmt.Errorf("запрос больше не соответствует текущему выбору. Проверьте nearic status перед новым действием")
	case "context_unverified":
		return fmt.Errorf("не удалось определить разговор. Для работы в терминале откройте новое окно Bash или Zsh после установки Nearic")
	case "no_devices":
		return fmt.Errorf("добавьте BOX в кабинете %s", view.BindingURL)
	case "access_revoked", "authorization_expired", "authorization_denied":
		return fmt.Errorf("доступ отсутствует (%s). Для нового входа выполните nearic connect", view.Outcome)
	case "temporarily_unavailable":
		if view.Message != "" {
			return fmt.Errorf("%s", view.Message)
		}
		return fmt.Errorf("Nearic временно недоступен. Проверьте сеть и повторите попытку")
	default:
		if view.Stage != "" {
			return fmt.Errorf("%s Этап %s.", view.Message, view.Stage)
		}
		if view.Message != "" {
			return fmt.Errorf("%s", view.Message)
		}
		return fmt.Errorf("Nearic не завершил действие (%s). Проверьте nearic status", view.Outcome)
	}
	return nil
}
