package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupStorageFailureIsActionableAndPrivate(t *testing.T) {
	r, _ := newRuntimeFixture(t)
	dir, err := routeDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ file, stage string }{{"runtime.lock", "lock"}, {"routes.sqlite3", "database"}} {
		path := filepath.Join(dir, tc.file)
		if err = os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		got := expectRuntime(t, r.Login(context.Background()), "installation_unavailable")
		msg, _ := got["message"].(string)
		if got["stage"] != tc.stage || msg == "" || strings.Contains(msg, dir) {
			t.Fatal(got)
		}
		if err = os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if got := r.Login(context.Background()); got["stage"] != "directory" {
		t.Fatal(got)
	}
}
