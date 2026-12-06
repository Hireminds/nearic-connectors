package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProfileDirectoryRepair(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	dir, err := routeDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err = CheckProfileDirectory(false); err == nil {
		t.Fatal("accepted broad access")
	}
	if _, err = privateRouteDirectory(); err != errProfileMode {
		t.Fatal(err)
	}
	if _, err = CheckProfileDirectory(true); err != nil {
		t.Fatal(err)
	}
	if _, err = privateRouteDirectory(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "other")
	if err = os.Rename(dir, target); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(target, 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
	if _, err = CheckProfileDirectory(true); err == nil {
		t.Fatal("followed symlink")
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatal(info, err)
	}
}
