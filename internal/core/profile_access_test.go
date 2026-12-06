package core

import (
	"context"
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
	if _, err = privateRouteDirectory(); err != nil {
		t.Fatal(err)
	}
	if _, err = CheckProfileDirectory(false); err != nil {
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
	if _, err = privateRouteDirectory(); err == nil {
		t.Fatal("runtime followed symlink")
	}
	if _, err = CheckProfileDirectory(true); err == nil {
		t.Fatal("followed symlink")
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatal(info, err)
	}
}

func TestProfileReopenPreservesDatabase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	ctx := context.Background()
	db, err := OpenRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE marker(value INTEGER); INSERT INTO marker VALUES(42)"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	dir, err := routeDirectory()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0755, 0750, 0700} {
		if err = os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		db, err = OpenRoutes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var value int
		if err = db.QueryRow("SELECT value FROM marker").Scan(&value); err != nil || value != 42 {
			t.Fatal(value, err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err = CheckProfileDirectory(false); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []os.FileMode{0777, 0770, 0500} {
		if err = os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if _, err = privateRouteDirectory(); err == nil {
			t.Fatal("unsafe directory accepted", mode)
		}
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatal(info, err)
		}
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
}
