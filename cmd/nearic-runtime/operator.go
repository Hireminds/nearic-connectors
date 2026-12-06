package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Only the full CLI distribution includes the isolated USB environment.
func operator(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	python := filepath.Join(filepath.Dir(exe), "usb", "bin", "python")
	argv := append([]string{python, "-I", "-m", "nearic_cli.operator_cli", "operator"}, args...)
	if err := syscall.Exec(python, argv, os.Environ()); err != nil {
		return fmt.Errorf("Не удалось запустить USB-модуль. Установите полный пакет Nearic CLI: %w", err)
	}
	return nil
}
