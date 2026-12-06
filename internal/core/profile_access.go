package core

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

var errProfileMode = errors.New("private profile permissions required")

func profileFailure(stage string, err error) RuntimeResult {
	message := "Не удалось открыть профиль Nearic. Проверьте доступ к файлам профиля на этом компьютере. Вход проверить не удалось."
	if errors.Is(err, errProfileMode) {
		stage = "directory_permissions"
		message = "Права каталога профиля слишком широкие. Выполните nearic doctor для проверки. Владелец может ограничить права каталога командой nearic doctor --repair-permissions."
	}
	return RuntimeResult{"outcome": "installation_unavailable", "stage": stage, "message": message}
}

// Inspect the directory itself without opening the database or reading credentials.
// A repair is scoped to the opened directory descriptor and never follows a final symlink.
func CheckProfileDirectory(repair bool) (string, error) {
	dir, err := routeDirectory()
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "Профиль ещё не создан. Выполните nearic connect.", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	mode := info.Mode().Perm()
	if !privateRoutePath(info, mode) {
		return "", fmt.Errorf("каталог %q принадлежит другому пользователю", dir)
	}
	if mode != 0700 {
		if mode&0700 != 0700 || mode&0022 != 0 {
			return "", fmt.Errorf("небезопасные права %04o у %q. Проверьте владельца и доступ вручную", mode, dir)
		}
		if !repair {
			return "", fmt.Errorf("права %04o у %q. Для ограничения до 0700 выполните nearic doctor --repair-permissions", mode, dir)
		}
		if err = f.Chmod(0700); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("Каталог профиля %q доступен владельцу с правами 0700.", dir), nil
}
