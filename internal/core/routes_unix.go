//go:build linux || darwin

package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
	"github.com/tetratelabs/wazero"
)

func init() {
	// Each shell hook may live for a single lookup. Interpreting avoids
	// compiling the SQLite module on every new process before its first ping.
	sqlite3.RuntimeConfig = wazero.NewRuntimeConfigInterpreter().WithMemoryLimitPages(4096)
}

// The host namespace includes its platform and profile. Origin, installation
// and signer keep routes separate across servers and re-enrollments.
type RouteAddress struct {
	Origin, Installation, Fingerprint, Namespace, Native string
}

type SavedChannel struct {
	ID     string
	Device ChannelDevice
}

const routeSchema = `
CREATE TABLE IF NOT EXISTS conversations (
    origin TEXT NOT NULL, installation TEXT NOT NULL, fingerprint TEXT NOT NULL,
    namespace TEXT NOT NULL, native TEXT NOT NULL, channel_key TEXT NOT NULL UNIQUE,
    PRIMARY KEY (origin, installation, fingerprint, namespace, native)
);
CREATE TABLE IF NOT EXISTS channels (
    channel_key TEXT NOT NULL REFERENCES conversations(channel_key), grant_id TEXT NOT NULL,
    device_id TEXT NOT NULL, channel_id TEXT NOT NULL UNIQUE, device_name TEXT NOT NULL,
    PRIMARY KEY (channel_key, grant_id, device_id)
);`

var errUnsafeRoutes = errors.New("unsafe Nearic route store")

func privateRoutePath(info os.FileInfo, mode os.FileMode) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && info.Mode().Perm() == mode
}

func routeDirectory() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Nearic"), nil
	}
	base := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(base) {
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "nearic"), nil
}

func privateRouteDirectory() (string, error) {
	dir, err := routeDirectory()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err == nil && info.IsDir() && privateRoutePath(info, info.Mode().Perm()) && info.Mode().Perm() != 0700 {
		return "", errProfileMode
	}
	if err != nil || !info.IsDir() || !privateRoutePath(info, 0700) {
		return "", errUnsafeRoutes
	}
	return dir, nil
}

func OpenRoutes(ctx context.Context) (*sql.DB, error) {
	dir, err := privateRouteDirectory()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "routes.sqlite3")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	file.Close()
	if err != nil || !info.Mode().IsRegular() || !privateRoutePath(info, 0600) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, errUnsafeRoutes
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, routeSchema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func (a RouteAddress) Key(ctx context.Context, db *sql.DB, create bool) (string, error) {
	args := []any{a.Origin, a.Installation, a.Fingerprint, a.Namespace, a.Native}
	if create {
		// Commit before HTTPS so a lost reply or simultaneous first use
		// retries with the same random key.
		_, err := db.ExecContext(ctx, `INSERT INTO conversations
			(origin, installation, fingerprint, namespace, native, channel_key) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(origin, installation, fingerprint, namespace, native) DO NOTHING`, append(args, NewOperationID())...)
		if err != nil {
			return "", err
		}
	}
	var key string
	err := db.QueryRowContext(ctx, `SELECT channel_key FROM conversations
		WHERE origin=? AND installation=? AND fingerprint=? AND namespace=? AND native=?`, args...).Scan(&key)
	return key, err
}

func RememberChannel(ctx context.Context, db *sql.DB, key, grantID string, result ChannelResult) error {
	if result.Outcome != "connected" || !channelUUID.MatchString(result.ChannelID) || result.Device == nil || !result.Device.valid() {
		return ErrInvalidChannelResponse
	}
	// A second response may refresh a name but cannot move an established route.
	written, err := db.ExecContext(ctx, `INSERT INTO channels(channel_key, grant_id, device_id, channel_id, device_name)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(channel_key, grant_id, device_id) DO UPDATE SET device_name = excluded.device_name
		WHERE channels.channel_id = excluded.channel_id`, key, grantID, result.Device.ID, result.ChannelID, result.Device.Name)
	if err != nil {
		return err
	}
	n, err := written.RowsAffected()
	if err == nil && n != 1 {
		return ErrInvalidChannelResponse
	}
	return err
}

func ChannelsFor(ctx context.Context, db *sql.DB, key, grantID, deviceID string) ([]SavedChannel, error) {
	rows, err := db.QueryContext(ctx, `SELECT channel_id, device_id, device_name FROM channels
		WHERE channel_key=? AND grant_id=? AND (?='' OR device_id=?) ORDER BY device_name, device_id`, key, grantID, deviceID, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var channels []SavedChannel
	for rows.Next() {
		var c SavedChannel
		if err := rows.Scan(&c.ID, &c.Device.ID, &c.Device.Name); err != nil {
			return nil, err
		}
		channels = append(channels, c)
	}
	return channels, rows.Err()
}

func NewOperationID() string {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		panic("cannot generate a Nearic operation ID without system entropy")
	}
	random[6] = (random[6] & 0x0f) | 0x40
	random[8] = (random[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", random[:4], random[4:6], random[6:8], random[8:10], random[10:])
}
