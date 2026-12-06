package core

// This file reads profiles written before the service owned assignments.
// No normal command resolves a destination from these tables.
import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

type importedSession struct {
	sessionAddress
	GenerationKey string `json:"generationKey,omitempty"`
	SelectionKey  string `json:"selectionKey,omitempty"`
	ChannelID     string `json:"channelId"`
	DeviceID      string `json:"deviceId"`
}
type importRequest struct {
	Action          string            `json:"action"`
	RequestID       string            `json:"requestId"`
	SnapshotVersion int               `json:"snapshotVersion"`
	Assignments     []importedSession `json:"assignments"`
	Detached        []sessionAddress  `json:"detached"`
}

func (s *runtimeSession) hasTable(name string) (bool, error) {
	var exists bool
	err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", name).Scan(&exists)
	return exists, err
}

func reviewUpgrade() RuntimeResult {
	return RuntimeResult{"outcome": "migration_review_required", "message": "Не удалось сверить перенос сессий. Не отправляйте команду повторно. Сохраните профиль и обратитесь в поддержку для сверки назначений."}
}

// Only the requesting context can acknowledge an outstanding diagnostic.
// A missing result is ambiguous. Never re-send it or silently move its target.
func (s *runtimeSession) legacyWait(ctx context.Context, q RuntimeRequest, route string) (RuntimeResult, error) {
	if q.Action != "continue" && q.Action != "cancel" {
		return nil, nil
	}
	exists, err := s.hasTable("runtime_actions")
	if !exists || err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT id,data FROM runtime_actions WHERE route=? AND finished=0
 AND (?='' OR id=?) AND coalesce(json_extract(data,'$.Grant'),'') IN ('',?) ORDER BY rowid`, route, q.RequestID, q.RequestID, s.p.Token.GrantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var choices []pendingView
	var id string
	var data []byte
	for rows.Next() {
		if err = rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		choices = append(choices, pendingView{RequestID: id, Action: "previous", Outcome: "unfinished"})
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(choices) == 0 {
		return nil, nil
	}
	if len(choices) > 1 {
		return RuntimeResult{"outcome": "operation_required", "operations": choices}, nil
	}
	var a struct {
		Action, Device, Channel, Grant string
		Sent                           bool
	}
	if err = json.Unmarshal(data, &a); err != nil {
		return nil, err
	}
	result := RuntimeResult{"outcome": "cancelled", "requestId": id}
	if q.Action == "continue" {
		if a.Action != "ping" || !a.Sent || a.Grant != s.p.Token.GrantID {
			return RuntimeResult{"outcome": "migration_action_required", "requestId": id,
				"message": "Остался незавершённый запрос предыдущей версии. Для отказа от ожидания выполните nearic cancel --request-id " + id + " и снова подключитесь."}, nil
		}
		if auth, err := s.refresh(ctx); err != nil || auth["outcome"] != "authorized" {
			return auth, err
		}
		payload, _ := json.Marshal(map[string]string{"operation": "read_status_result", "requestId": id, "channelId": a.Channel, "deviceId": a.Device})
		req, err := s.signed(ctx, "/connector/v1/operation", payload)
		if err != nil {
			return nil, err
		}
		checked, err := NewChannelStatusTransport(s.client, a.Channel).DoStatus(req, id)
		if err != nil {
			return nil, err
		}
		result["outcome"] = string(checked.Outcome)
		result["channelId"] = a.Channel
		switch checked.Outcome {
		case StatusPending:
			result["retryAfterMs"] = checked.RetryAfterMS
			return result, nil
		case StatusRequestNotFound:
			return RuntimeResult{"outcome": "result_unknown", "requestId": id, "message": "Сервис не подтвердил итог. Повторной отправки не было. Если хотите прекратить ожидание, выполните nearic cancel --request-id " + id + "."}, nil
		case StatusAccessRevoked:
			return s.clearAccess("access_revoked")
		case StatusOK:
			result["firmwareVersion"], result["uptimeMs"] = checked.FirmwareVersion, checked.UptimeMS
		}
	} else if a.Sent {
		result["mayHaveStarted"] = true
		result["message"] = "Ожидание прекращено. BOX могла выполнить команду."
	}
	// Until consent, an older CLI can still reopen this operation.
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	_, err = s.db.Exec("UPDATE runtime_actions SET finished=1,data=json_set(data,'$.Result',json(?)) WHERE id=? AND route=?", string(encoded), id, route)
	return result, err
}

func (s *runtimeSession) legacyPending() (bool, error) {
	exists, err := s.hasTable("runtime_actions")
	if !exists || err != nil {
		return false, err
	}
	// An expired pre-dispatch chooser can no longer send anything. Sent
	// diagnostics and uncertain cancellations still require reconciliation.
	if _, err = s.db.Exec(`UPDATE runtime_actions SET finished=1,
 data=json_set(data,'$.Result',json_object('outcome','expired')) WHERE finished=0
 AND route IN (SELECT channel_key FROM conversations WHERE origin=? AND installation=? AND fingerprint=?)
 AND coalesce(json_extract(data,'$.Grant'),'') IN ('',?)
 AND json_extract(data,'$.Sent')=0 AND json_extract(data,'$.Cancelling')=0
 AND julianday(json_extract(data,'$.Deadline'))<=julianday(?)`,
		s.origin, s.p.ID, s.fingerprint, s.p.Token.GrantID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return false, err
	}
	var pending bool
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM runtime_actions a JOIN conversations c ON c.channel_key=a.route
 WHERE a.finished=0 AND c.origin=? AND c.installation=? AND c.fingerprint=?
 AND coalesce(json_extract(a.data,'$.Grant'),'') IN ('',?))`, s.origin, s.p.ID, s.fingerprint, s.p.Token.GrantID).Scan(&pending)
	return pending, err
}

func (s *runtimeSession) originalContexts() (map[string]string, error) {
	// The address book spans grants. Never export an address known only to
	// another grant. An address without history can denote a deliberate
	// disconnect in old clients, so preserve it as detached.
	history := `SELECT channel_key,grant_id FROM channels`
	actions, err := s.hasTable("runtime_actions")
	if err != nil {
		return nil, err
	}
	if actions {
		history += ` UNION ALL SELECT route,json_extract(data,'$.Grant') FROM runtime_actions
 WHERE coalesce(json_extract(data,'$.Grant'),'')<>''`
	}
	named, err := s.hasTable("local_sessions")
	if err != nil {
		return nil, err
	}
	if named {
		history += ` UNION ALL SELECT owner,grant_id FROM local_sessions WHERE owner IS NOT NULL`
	}
	rows, err := s.db.Query(`WITH history(route,grant_id) AS (`+history+`)
 SELECT c.channel_key,c.namespace FROM conversations c WHERE origin=? AND installation=? AND fingerprint=?
 AND (NOT EXISTS (SELECT 1 FROM history h WHERE h.route=c.channel_key)
 OR EXISTS (SELECT 1 FROM history h WHERE h.route=c.channel_key AND h.grant_id=?))`, s.origin, s.p.ID, s.fingerprint, s.p.Token.GrantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var key, ns string
		if err = rows.Scan(&key, &ns); err != nil {
			return nil, err
		}
		if strings.HasPrefix(ns, "session:") {
			continue
		}
		var parts []string
		if json.Unmarshal([]byte(ns), &parts) == nil && len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			result[key] = ns
		}
	}
	return result, rows.Err()
}

type oldAssignment struct{ ns, name, owner, channel, device, generation string }

func (s *runtimeSession) previousAssignments(contexts map[string]string) ([]oldAssignment, error) {
	modern, err := s.hasTable("local_sessions")
	if err != nil {
		return nil, err
	}
	// A pre-named-session installation used the native conversation key as
	// its sole channel key. Multiple candidates require an owner decision.
	query := `SELECT c.namespace,'',c.channel_key,h.channel_id,h.device_id,'','' FROM conversations c JOIN channels h USING(channel_key)
 WHERE c.origin=? AND c.installation=? AND c.fingerprint=? AND h.grant_id=? ORDER BY c.channel_key,h.device_id`
	if modern {
		query = `SELECT c.namespace,l.name,coalesce(l.owner,''),coalesce(h.channel_id,''),l.device,l.scope,l.generation
  FROM local_sessions l JOIN conversations c ON c.channel_key=l.key
  LEFT JOIN channels h ON h.channel_key=l.key AND h.grant_id=l.grant_id AND h.device_id=l.device
  WHERE c.origin=? AND c.installation=? AND c.fingerprint=? AND l.grant_id=? ORDER BY l.key`
	}
	rows, err := s.db.Query(query, s.origin, s.p.ID, s.fingerprint, s.p.Token.GrantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []oldAssignment
	for rows.Next() {
		var a oldAssignment
		var area string
		if err = rows.Scan(&a.ns, &a.name, &a.owner, &a.channel, &a.device, &area, &a.generation); err != nil {
			return nil, err
		}
		if modern {
			var fields []string
			if json.Unmarshal([]byte(area), &fields) != nil || len(fields) != 5 || area != s.scope(fields[3]) {
				return nil, errUnsafeRoutes
			}
			if !channelUUID.MatchString(a.generation) {
				return nil, errUnsafeRoutes
			}
			if a.ns != fields[3] && a.ns != "session:"+area {
				return nil, errUnsafeRoutes
			}
			a.ns = fields[3]
			if a.owner == "" && a.device == "" && a.channel == "" {
				continue
			} // never connected
		}
		if a.owner != "" && contexts[a.owner] != a.ns {
			return nil, errUnsafeRoutes
		}
		list = append(list, a)
	}
	return list, rows.Err()
}

// Build a deterministic snapshot under the installation lock. The wire
// snapshot contains no native addresses, local names, keys or OAuth tokens.
func (s *runtimeSession) prepareImport() (RuntimeResult, error) {
	if pending, err := s.legacyPending(); err != nil {
		return nil, err
	} else if pending {
		return RuntimeResult{"outcome": "migration_action_required", "message": "До обновления завершите ожидание командой nearic continue в исходном разговоре. Для явного отказа от ожидания используйте nearic cancel там же."}, nil
	}
	scope := s.scope("")
	var id string
	var saved []byte
	err := s.db.QueryRow("SELECT request_id,snapshot FROM session_imports WHERE scope=?", scope).Scan(&id, &saved)
	if errors.Is(err, sql.ErrNoRows) {
		id = NewOperationID()
	} else if err != nil {
		return nil, err
	} else if len(saved) == 0 {
		return reviewUpgrade(), nil
	} else if s.p.Pending != nil && s.p.Pending.ExchangeUncertain {
		// The service may already have committed the upgrade.
		return nil, nil
	}
	contexts, err := s.originalContexts()
	if err != nil {
		return nil, err
	}
	old, err := s.previousAssignments(contexts)
	if errors.Is(err, errUnsafeRoutes) {
		return reviewUpgrade(), nil
	}
	if err != nil {
		return nil, err
	}
	req := importRequest{Action: "import", RequestID: id, SnapshotVersion: 1, Assignments: []importedSession{}, Detached: []sessionAddress{}}
	for _, a := range old {
		if a.owner != "" && contexts[a.owner] != a.ns || !channelUUID.MatchString(a.channel) || !channelUUID.MatchString(a.device) {
			return reviewUpgrade(), nil
		}
		source, err := s.source(a.ns)
		if err != nil {
			return nil, err
		}
		var selection string
		if a.name != "" {
			selection, err = s.alias(a.ns, a.name)
			if err != nil {
				return nil, err
			}
		} else {
			// The oldest layout has no user-visible alias. Allocate one opaque key
			// per channel solely for stable import.
			selection = a.channel
		}
		req.Assignments = append(req.Assignments, importedSession{sessionAddress: sessionAddress{source, a.owner}, GenerationKey: a.generation, SelectionKey: selection, ChannelID: a.channel, DeviceID: a.device})
		delete(contexts, a.owner)
	}
	for key, ns := range contexts {
		source, err := s.source(ns)
		if err != nil {
			return nil, err
		}
		req.Detached = append(req.Detached, sessionAddress{source, key})
	}
	sort.Slice(req.Detached, func(i, j int) bool { return req.Detached[i].ContextKey < req.Detached[j].ContextKey })
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(payload) > 1<<20 {
		return reviewUpgrade(), nil
	}
	// Until exchange starts, new conversations and refused approvals can
	// change the local snapshot. Freeze it before the first uncertain exchange.
	_, err = s.db.Exec(`INSERT INTO session_imports VALUES(?,?,?)
 ON CONFLICT(scope) DO UPDATE SET snapshot=excluded.snapshot`, scope, id, payload)
	return nil, err
}

func (s *runtimeSession) completeImport(ctx context.Context) (RuntimeResult, error) {
	scope := s.scope("")
	var id string
	var payload []byte
	err := s.db.QueryRow("SELECT request_id,snapshot FROM session_imports WHERE scope=?", scope).Scan(&id, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return outcome("authorized"), nil
	}
	if err != nil {
		return nil, err
	}
	if payload == nil {
		return outcome("authorized"), nil
	}
	reply, err := s.postSessions(ctx, payload)
	if err != nil {
		return nil, err
	}
	if reply.Outcome == "access_revoked" {
		return s.clearAccess("access_revoked")
	}
	if reply.Outcome != "imported" || reply.RequestID != id || reply.SnapshotVersion != 1 {
		return reviewUpgrade(), nil
	}
	// A lost acknowledgement repeats exactly the same import. Once confirmed,
	// retain only the receipt. Other grants and their older clients are untouched.
	if err = s.recordImport(scope, id); err != nil {
		return nil, err
	}
	return outcome("authorized"), nil
}

// Retire only the assignments and resolved operations belonging to this
// grant, atomically with the receipt. Keep host addresses, aliases and channels
// needed by compatible readers. Never remove another installation's data.
func (s *runtimeSession) recordImport(scope, id string) error {
	named, err := s.hasTable("local_sessions")
	if err != nil {
		return err
	}
	actions, err := s.hasTable("runtime_actions")
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.Exec("UPDATE session_imports SET snapshot=NULL WHERE scope=? AND request_id=? AND snapshot IS NOT NULL", scope, id)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		return errUnsafeRoutes
	}
	const addresses = `(SELECT channel_key FROM conversations WHERE origin=? AND installation=? AND fingerprint=?)`
	if named {
		if _, err = tx.Exec("DELETE FROM local_sessions WHERE grant_id=? AND key IN "+addresses, s.p.Token.GrantID, s.origin, s.p.ID, s.fingerprint); err != nil {
			return err
		}
	}
	if actions {
		if _, err = tx.Exec("DELETE FROM runtime_actions WHERE finished=1 AND json_extract(data,'$.Grant')=? AND route IN "+addresses, s.p.Token.GrantID, s.origin, s.p.ID, s.fingerprint); err != nil {
			return err
		}
	}
	return tx.Commit()
}
