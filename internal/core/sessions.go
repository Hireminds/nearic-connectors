package core

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// The shell UUID is the address. The PID only tells us when it is safe to
// release an abandoned binding. PID reuse can require an extra confirmation.
const sessionSchema = `
CREATE TABLE IF NOT EXISTS shells(id TEXT PRIMARY KEY,pid INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS local_sessions(
 scope TEXT NOT NULL, name TEXT NOT NULL, key TEXT NOT NULL REFERENCES conversations(channel_key),
 grant_id TEXT NOT NULL, device TEXT NOT NULL DEFAULT '',
 owner TEXT UNIQUE REFERENCES conversations(channel_key), generation TEXT NOT NULL,
 PRIMARY KEY(scope,name), UNIQUE(key,grant_id));
CREATE TABLE IF NOT EXISTS session_migration(version INTEGER PRIMARY KEY);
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

// Import exactly once, including other installations sharing this database.
// Only the current grant gets an active binding. Multiple old BOX choices
// require explicit selection. Never infer a destination from row order.
func (s *runtimeSession) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	inserted, err := tx.Exec("INSERT OR IGNORE INTO session_migration VALUES(1)")
	if err != nil {
		return err
	}
	n, err := inserted.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	// A pre-upgrade connect may have reached the service before its reply
	// was saved. Its original native route is also its retry key.
	if _, err = tx.Exec(`UPDATE runtime_actions SET data=json_set(data,'$.Key',route)
 WHERE finished=0 AND json_type(data,'$.Key') IS NULL`); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT c.origin,c.installation,c.fingerprint,c.namespace,c.channel_key,h.grant_id,
 CASE WHEN count(*)=1 THEN min(h.device_id) ELSE '' END
 FROM conversations c JOIN channels h USING(channel_key) JOIN runtime_profile p ON p.origin=c.origin
 WHERE json_extract(CAST(p.data AS TEXT),'$.ID')=c.installation AND json_extract(CAST(p.data AS TEXT),'$.Token.GrantID')=h.grant_id
 GROUP BY c.channel_key,h.grant_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var origin, installation, fingerprint, ns, key, grant, device string
		if err = rows.Scan(&origin, &installation, &fingerprint, &ns, &key, &grant, &device); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO local_sessions VALUES(?,?,?,?,?,?,?)", scope(origin, installation, fingerprint, ns, grant), NewOperationID(), key, grant, device, key, NewOperationID()); err != nil {
			return err
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

type localSession struct{ Name, Key, Device, Owner, Generation, Channel string }

const selectSession = `SELECT l.name,l.key,l.device,coalesce(l.owner,''),l.generation,coalesce(h.channel_id,'')
 FROM local_sessions l LEFT JOIN channels h ON h.channel_key=l.key AND h.grant_id=l.grant_id AND h.device_id=l.device `

type scanner interface{ Scan(...any) error }

func scanSession(row scanner) (localSession, error) {
	var v localSession
	err := row.Scan(&v.Name, &v.Key, &v.Device, &v.Owner, &v.Generation, &v.Channel)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return v, err
}

func (s *runtimeSession) active(route string) (localSession, error) {
	return scanSession(s.db.QueryRow(selectSession+"WHERE l.owner=? AND l.grant_id=?", route, s.p.Token.GrantID))
}

func (s *runtimeSession) challenge(v localSession, route, current string) string {
	mac := hmac.New(sha256.New, s.p.Key.Seed())
	data, _ := json.Marshal([]string{"transfer", s.origin, s.p.Token.GrantID, v.Key, v.Generation, route, current})
	mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Runtime serializes bounded steps across processes. Pin both the session
// and its generation across longer waits (consent, BOX selection, retries).
func (s *runtimeSession) resolve(ctx context.Context, a *runtimeAction) (RuntimeResult, error) {
	if a.Sent {
		if a.Key == "" {
			a.Key = a.Route
		}
		return nil, nil
	}
	var ns string
	if err := s.db.QueryRow("SELECT namespace FROM conversations WHERE channel_key=?", a.Route).Scan(&ns); err != nil {
		return nil, err
	}
	area := s.scope(ns)
	var v localSession
	var err error
	switch {
	case a.Key != "":
		v, err = scanSession(s.db.QueryRow(selectSession+"WHERE l.scope=? AND l.key=?", area, a.Key))
	case a.Name != "":
		v, err = scanSession(s.db.QueryRow(selectSession+"WHERE l.scope=? AND l.name=?", area, a.Name))
	default:
		v, err = s.active(a.Route)
	}
	if err != nil {
		return nil, err
	}
	if a.Generation != "" && a.Generation != v.Generation {
		return s.finish(a, outcome("request_conflict"))
	}
	if a.Action == "ping" {
		if v.Owner != a.Route || v.Channel == "" {
			return s.finish(a, outcome("connect_required"))
		}
		a.Key, a.Channel, a.Device, a.Generation = v.Key, v.Channel, v.Device, v.Generation
		return nil, nil
	}
	current, err := s.active(a.Route)
	if err != nil {
		return nil, err
	}
	challenge := s.challenge(v, a.Route, current.Generation)
	if a.Transfer != "" && (v.Owner == "" || v.Owner == a.Route || !hmac.Equal([]byte(a.Transfer), []byte(challenge))) {
		return s.finish(a, outcome("request_conflict"))
	}
	if v.Key == "" {
		name := a.Name
		if name == "" {
			name = NewOperationID()
		}
		// Synthetic namespaces cannot alias a host address (always JSON).
		key := a.Key
		if key == "" {
			key, err = (RouteAddress{s.origin, s.p.ID, s.fingerprint, "session:" + area, name}).Key(ctx, s.db, true)
		}
		if err != nil {
			return nil, err
		}
		v = localSession{Name: name, Key: key, Generation: NewOperationID()}
		if _, err = s.db.Exec("INSERT INTO local_sessions(scope,name,key,grant_id,generation) VALUES(?,?,?,?,?)", area, name, key, a.Grant, v.Generation); err != nil {
			return nil, err
		}
	}
	if v.Owner != "" && v.Owner != a.Route && a.Transfer == "" {
		var native string
		if err = s.db.QueryRow("SELECT native FROM conversations WHERE channel_key=?", v.Owner).Scan(&native); err != nil {
			return nil, err
		}
		if ns != `["terminal","shell"]` || !s.expiredShell(native) {
			verified, err := s.verify(ctx, v)
			if err != nil {
				return nil, err
			}
			if verified["outcome"] != "connected" {
				if verified["outcome"] == "ok" {
					verified = outcome("request_conflict")
				}
				return s.finish(a, verified)
			}
			a.Key, a.Device, a.Channel = v.Key, v.Device, v.Channel
			return s.finish(a, RuntimeResult{"outcome": "transfer_required", "session": v.Name, "transfer": challenge})
		}
	}
	a.Key, a.Generation = v.Key, v.Generation
	if a.Device == "" {
		a.Device = v.Device
	}
	// Reopening an established session verifies the exact saved channel.
	// A reset or denial cannot silently register a replacement.
	if a.Device == v.Device {
		a.Channel = v.Channel
	}
	return nil, nil
}

func (s *runtimeSession) activate(ctx context.Context, a *runtimeAction, device *ChannelDevice) (RuntimeResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Both a fresh registration and a read-only restore can return after
	// the original local deadline. Neither may replace the active binding.
	if !time.Now().Before(a.Deadline) {
		if err = tx.Rollback(); err != nil {
			return nil, err
		}
		return s.finish(a, outcome("expired"))
	}
	if _, err = tx.Exec("UPDATE local_sessions SET owner=NULL,generation=? WHERE owner=? AND key<>?", NewOperationID(), a.Route, a.Key); err != nil {
		return nil, err
	}
	var name string
	err = tx.QueryRow(`UPDATE local_sessions SET owner=?,device=?,generation=?
 WHERE key=? AND grant_id=? AND generation=? RETURNING name`, a.Route, a.Device, NewOperationID(), a.Key, a.Grant, a.Generation).Scan(&name)
	if err != nil {
		return nil, err
	}
	a.Result = RuntimeResult{"outcome": "connected", "channelId": a.Channel, "device": device, "session": name, "requestId": a.ID}
	data, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec("UPDATE runtime_actions SET finished=1,data=? WHERE id=?", string(data), a.ID); err != nil {
		return nil, err
	}
	return a.Result, tx.Commit()
}
