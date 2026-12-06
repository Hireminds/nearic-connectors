package core

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// The shell UUID is the address. The PID only tells us when it is safe to
// release an abandoned binding. PID reuse can require an extra confirmation.
const sessionSchema = `
CREATE TABLE IF NOT EXISTS shells(id TEXT PRIMARY KEY,pid INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS session_sources(
 scope TEXT PRIMARY KEY, source_key TEXT UNIQUE NOT NULL);
CREATE TABLE IF NOT EXISTS session_names(
 scope TEXT NOT NULL, name TEXT NOT NULL, selection_key TEXT NOT NULL UNIQUE,
 PRIMARY KEY(scope,name));
CREATE TABLE IF NOT EXISTS session_imports(
 scope TEXT PRIMARY KEY, request_id TEXT NOT NULL, snapshot BLOB);
CREATE TABLE IF NOT EXISTS session_attempts(
 id TEXT PRIMARY KEY, route TEXT NOT NULL REFERENCES conversations(channel_key),
 data TEXT NOT NULL, expires INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS session_attempt_route ON session_attempts(route);
`

func (s *runtimeSession) registerShell(id string, pid int) bool {
	if pid <= 0 || int(int32(pid)) != pid || syscall.Kill(pid, 0) != nil {
		return false
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO shells SELECT ?,? WHERE NOT EXISTS
 (SELECT 1 FROM conversations WHERE namespace='["terminal","shell"]' AND native=?)`, id, pid, id); err != nil {
		return false
	}
	var saved int
	return s.db.QueryRow("SELECT pid FROM shells WHERE id=?", id).Scan(&saved) == nil && saved == pid
}

// Only a definitive ESRCH allows restoration without confirmation.
func (s *runtimeSession) expiredShell(id string) bool {
	var pid int
	return s.db.QueryRow("SELECT pid FROM shells WHERE id=?", id).Scan(&pid) == nil && pid > 0 && int(int32(pid)) == pid && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func validName(v string) bool {
	return len(v) <= 128 && utf8.ValidString(v) && strings.TrimSpace(v) == v && strings.IndexFunc(v, unicode.IsControl) < 0
}

func scope(origin, installation, fingerprint, namespace, grant string) string {
	b, _ := json.Marshal([]string{origin, installation, fingerprint, namespace, grant})
	return string(b)
}

func (s *runtimeSession) scope(namespace string) string {
	return scope(s.origin, s.p.ID, s.fingerprint, namespace, s.p.Token.GrantID)
}

// Keys are allocated before the first network attempt. Neither the local
// namespace nor a user-defined alias appears on the wire.
func (s *runtimeSession) source(ns string) (string, error) {
	if ns == "" {
		return "", nil
	}
	scope := s.scope(ns)
	if _, err := s.db.Exec("INSERT INTO session_sources VALUES(?,?) ON CONFLICT(scope) DO NOTHING", scope, NewOperationID()); err != nil {
		return "", err
	}
	var key string
	err := s.db.QueryRow("SELECT source_key FROM session_sources WHERE scope=?", scope).Scan(&key)
	return key, err
}

func (s *runtimeSession) alias(ns, name string) (string, error) {
	scope := s.scope(ns)
	if _, err := s.db.Exec("INSERT INTO session_names VALUES(?,?,?) ON CONFLICT(scope,name) DO NOTHING", scope, name, NewOperationID()); err != nil {
		return "", err
	}
	return s.lookupAlias(ns, name)
}

func (s *runtimeSession) lookupAlias(ns, name string) (string, error) {
	var key string
	err := s.db.QueryRow("SELECT selection_key FROM session_names WHERE scope=? AND name=?", s.scope(ns), name).Scan(&key)
	return key, err
}

func (s *runtimeSession) selectSession(ns, name string, q *sessionRequest) error {
	if name == "" {
		return nil
	}
	if channelUUID.MatchString(name) {
		// A name from an earlier CLI can itself look like a UUID.
		key, err := s.lookupAlias(ns, name)
		if errors.Is(err, sql.ErrNoRows) {
			q.Session = name
			return nil
		}
		q.SelectionKey = key
		return err
	}
	key, err := s.alias(ns, name)
	q.SelectionKey = key
	return err
}

func (s *runtimeSession) displayName(ns string, v sessionView) (string, error) {
	if v.SelectionKey != "" {
		var name string
		err := s.db.QueryRow("SELECT name FROM session_names WHERE scope=? AND selection_key=?", s.scope(ns), v.SelectionKey).Scan(&name)
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	return v.SessionID, nil
}

func (s *runtimeSession) closedShell(ns, key string) bool {
	if ns != `["terminal","shell"]` || key == "" {
		return false
	}
	var native string
	return s.db.QueryRow("SELECT native FROM conversations WHERE origin=? AND installation=? AND fingerprint=? AND namespace=? AND channel_key=?", s.origin, s.p.ID, s.fingerprint, ns, key).Scan(&native) == nil && s.expiredShell(native)
}
