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
		message = "Nearic не удалось безопасно установить права 0700 на каталог профиля. Выполните nearic doctor для проверки."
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
	err = secureProfileDirectory(dir, repair)
	if errors.Is(err, os.ErrNotExist) {
		return "Профиль ещё не создан. Выполните nearic connect.", nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Каталог профиля %q доступен владельцу с правами 0700.", dir), nil
}

// Existing installations can have a directory created with the default umask.
// Only remove access. Never trust a directory others could have written to.
func secureProfileDirectory(dir string, repair bool) error {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if !privateRoutePath(info, mode) {
		return fmt.Errorf("%w: каталог %q принадлежит другому пользователю", errUnsafeRoutes, dir)
	}
	if mode&0700 != 0700 || mode&0022 != 0 || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return fmt.Errorf("%w: небезопасные права %04o у %q. Проверьте владельца и доступ вручную", errProfileMode, mode, dir)
	}
	if mode != 0700 {
		if !repair {
			return fmt.Errorf("права %04o у %q. Nearic автоматически ограничит доступ до 0700 при подключении", mode, dir)
		}
		if err = f.Chmod(0700); err != nil {
			return fmt.Errorf("%w: %w", errProfileMode, err)
		}
	}
	current, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) || !privateRoutePath(current, 0700) {
		return errUnsafeRoutes
	}
	return nil
}
