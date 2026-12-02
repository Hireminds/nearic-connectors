//go:build linux || darwin

package core

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRoutesSurviveConcurrentRegistrationAndIsolateChatAndGrant(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	a := RouteAddress{"https://fixture.invalid", "installation", "signer", "host-profile", "chat-A"}
	type answer struct {
		key string
		err error
	}
	done := make(chan answer, 2)
	for i := 0; i < 2; i++ {
		go func() {
			db, err := OpenRoutes(ctx)
			if err != nil {
				done <- answer{err: err}
				return
			}
			defer db.Close()
			key, err := a.Key(ctx, db, true)
			done <- answer{key, err}
		}()
	}
	first, second := <-done, <-done
	if first.err != nil || second.err != nil || !channelUUID.MatchString(first.key) || second.key != first.key {
		t.Fatalf("first registration: %v and %v", first, second)
	}
	db, err := OpenRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if resumed, err := a.Key(ctx, db, false); err != nil || resumed != first.key {
		t.Fatalf("resume before saving a server response: %q, %v", resumed, err)
	}
	b := a
	b.Native = "chat-B"
	other := a
	other.Namespace = "second-host"
	keys := map[string]bool{first.key: true}
	for _, addr := range []RouteAddress{b, other} {
		if _, err := addr.Key(ctx, db, false); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("read allocated a route: %v", err)
		}
		key, err := addr.Key(ctx, db, true)
		if err != nil || keys[key] {
			t.Fatalf("crossed chat or profile: %q %v", key, err)
		}
		keys[key] = true
	}
	box := ChannelDevice{NewOperationID(), "Studio"}
	result := ChannelResult{Outcome: "connected", ChannelID: NewOperationID(), Device: &box}
	if err := RememberChannel(ctx, db, first.key, "grant-A", result); err != nil {
		t.Fatal(err)
	}
	if err := RememberChannel(ctx, db, first.key, "grant-A", result); err != nil {
		t.Fatal(err)
	}
	savedID := result.ChannelID
	result.ChannelID = NewOperationID()
	if err := RememberChannel(ctx, db, first.key, "grant-A", result); !errors.Is(err, ErrInvalidChannelResponse) {
		t.Fatalf("channel overwritten by a conflicting reply: %v", err)
	}
	channels, err := ChannelsFor(ctx, db, first.key, "other-grant", "")
	if err != nil || len(channels) != 0 {
		t.Fatalf("other grant: %v, %v", channels, err)
	}
	channels, err = ChannelsFor(ctx, db, first.key, "grant-A", box.ID)
	if err != nil || len(channels) != 1 || channels[0].ID != savedID {
		t.Fatalf("saved route: %v, %v", channels, err)
	}
	dir, err := routeDirectory()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "routes.sqlite3")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("route database permissions: %v, %v", info, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fresh, err := OpenRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if _, err := a.Key(ctx, fresh, false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old route recovered after deletion: %v", err)
	}
	if afterLoss, err := a.Key(ctx, fresh, true); err != nil || afterLoss == first.key {
		t.Fatalf("new route after loss: %q %v", afterLoss, err)
	}
}
