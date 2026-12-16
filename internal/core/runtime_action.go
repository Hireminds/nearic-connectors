package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"time"
)

// Only pre-consent work and sends without a confirmed response need local
// recovery. Once the service has answered it owns any continuation.
type attempt struct {
	ID, Route, Action, Name, Transfer, Device, Grant, Title string
	VoiceProgress, MidWorkPolicy, WakeWordID                string
	Sent, Cancelling                                        bool
	Ended                                                   string
}

func (s *runtimeSession) remember(a attempt) error {
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO session_attempts(id,route,data,expires) VALUES(?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET data=excluded.data`, a.ID, a.Route, string(data), time.Now().Add(10*time.Minute).Unix())
	return err
}

func (s *runtimeSession) forget(id string) error {
	_, err := s.db.Exec("DELETE FROM session_attempts WHERE id=?", id)
	return err
}

func (s *runtimeSession) attempts(route, id string) ([]attempt, error) {
	rows, err := s.db.Query(`SELECT data FROM session_attempts WHERE route=? AND (?='' OR id=?) ORDER BY rowid`, route, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []attempt
	for rows.Next() {
		var data string
		var a attempt
		if err = rows.Scan(&data); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(data), &a); err != nil {
			return nil, err
		}
		list = append(list, a)
	}
	return list, rows.Err()
}

func (s *runtimeSession) action(ctx context.Context, q RuntimeRequest) (RuntimeResult, error) {
	var ns, route string
	if q.Conversation != "" {
		namespace, _ := json.Marshal([]string{q.Platform, q.Profile})
		ns = string(namespace)
		address := RouteAddress{s.origin, s.p.ID, s.fingerprint, ns, q.Conversation}
		var err error
		route, err = address.Key(ctx, s.db, q.RequestID == "")
		if errors.Is(err, sql.ErrNoRows) {
			return outcome("request_not_found"), nil
		}
		if err != nil {
			return nil, err
		}
	}
	if q.Action == "ask" || q.Action == "askResult" || q.Action == "resolveQuestion" {
		return s.questionAction(ctx, ns, route, q)
	}
	if s.p.Token.Scope == oldScope {
		if result, err := s.legacyWait(ctx, q, route); err != nil || result != nil {
			return result, err
		}
	}
	if q.Action == "status" || q.Action == "sessions" {
		if s.p.Token.GrantID == "" {
			result := RuntimeResult{"outcome": q.Action, "signedIn": false}
			if q.Action == "status" {
				addStatus(result, ns)
			} else {
				result["sessions"] = []RuntimeResult{}
			}
			return result, nil
		}
		if s.p.Token.Scope == oldScope {
			return upgradeNotice(), nil
		}
		return s.send(ctx, ns, route, sessionRequest{Action: q.Action}, nil)
	}
	attempts, err := s.attempts(route, q.RequestID)
	if err != nil {
		return nil, err
	}
	fresh := q.RequestID == "" && q.Action != "continue" && q.Action != "cancel"
	var candidates []attempt
	var ended string
	for _, a := range attempts {
		if a.Ended != "" && q.RequestID == "" {
			ended = a.Ended
			continue
		}
		if fresh && (a.Action != q.Action || a.Title != q.Title || a.Name != q.Session || a.Transfer != q.Transfer || a.Device != q.DeviceID ||
			a.VoiceProgress != q.VoiceProgress || a.MidWorkPolicy != q.MidWorkPolicy || a.WakeWordID != q.WakeWordID) {
			continue
		}
		candidates = append(candidates, a)
	}
	if len(candidates) > 1 {
		var choices []pendingView
		for _, a := range candidates {
			choices = append(choices, pendingView{a.ID, a.Action, "unfinished"})
		}
		return chooseOperation(choices), nil
	}
	if len(candidates) == 1 {
		a := candidates[0]
		if a.Ended != "" {
			return outcome(a.Ended), nil
		}
		if a.Grant != "" && a.Grant != s.p.Token.GrantID {
			return outcome("access_revoked"), nil
		}
		differentAction := q.Action != "continue" && q.Action != "cancel" &&
			(q.Action != a.Action || q.Title != a.Title || q.Session != a.Name || q.Transfer != a.Transfer ||
				q.VoiceProgress != a.VoiceProgress || q.MidWorkPolicy != a.MidWorkPolicy || q.WakeWordID != a.WakeWordID)
		if differentAction || (q.DeviceID != "" && a.Device != "" && q.DeviceID != a.Device) {
			return outcome("request_conflict"), nil
		}
		if !a.Sent {
			if q.Action == "cancel" {
				return s.cancelLogin(ctx, a)
			}
			if q.DeviceID != "" {
				a.Device = q.DeviceID
			}
			return s.start(ctx, ns, a)
		}
		if !fresh && q.RequestID == "" {
			// The local journal knows only about lost replies. The service can
			// also have other accepted choices. Never silently pick or cancel one.
			if choice, err := s.recoveryChoice(ctx, ns, route, a); err != nil || choice != nil {
				return choice, err
			}
		}
		// A lost response may hide a successful dispatch. Read the exact original
		// operation even when the active destination has since changed.
		action := "continue"
		if q.Action == "cancel" {
			action = "cancel"
		}
		return s.send(ctx, ns, route, sessionRequest{Action: action, RequestID: a.ID, DeviceID: q.DeviceID}, &a)
	}
	if fresh {
		if q.Action != "connect" && s.p.Token.GrantID == "" {
			return outcome("authentication_required"), nil
		}
		if q.Action != "connect" && s.p.Token.Scope == oldScope {
			return upgradeNotice(), nil
		}
		return s.start(ctx, ns, attempt{
			ID: NewOperationID(), Route: route, Action: q.Action, Device: q.DeviceID, Name: q.Session, Title: q.Title, Transfer: q.Transfer,
			VoiceProgress: q.VoiceProgress, MidWorkPolicy: q.MidWorkPolicy, WakeWordID: q.WakeWordID,
		})
	}
	if s.p.Token.GrantID == "" {
		if ended != "" {
			return outcome(ended), nil
		}
		return outcome("request_not_found"), nil
	}
	if s.p.Token.Scope == oldScope {
		return upgradeNotice(), nil
	}
	action := "continue"
	switch q.Action {
	case "connect":
		// Selection is mutable. Only an explicit continuation may choose a BOX
		// for an accepted operation whose original action is known to the service.
		if q.DeviceID != "" || q.Session != "" || q.Title != "" || q.Transfer != "" {
			return outcome("request_conflict"), nil
		}
	case "cancel":
		action = "cancel"
	case "ping":
		action = "readPing"
	}
	return s.send(ctx, ns, route, sessionRequest{Action: action, RequestID: q.RequestID, DeviceID: q.DeviceID}, nil)
}

// An unqualified continue is a read on the service. Only use it for discovery
// after an interrupted send. A completed operation can be missing from that
// list, so always include the original local recovery handle.
func (s *runtimeSession) recoveryChoice(ctx context.Context, ns, route string, a attempt) (RuntimeResult, error) {
	remote, err := s.send(ctx, ns, route, sessionRequest{Action: "continue"}, nil)
	if err != nil {
		return nil, err
	}
	var choices []pendingView
	switch remote["outcome"] {
	case "operation_required":
		choices, _ = remote["operations"].([]pendingView)
	case "request_not_found":
		return nil, nil
	default:
		id, _ := remote["requestId"].(string)
		if id == "" {
			return remote, nil
		}
		if id == a.ID {
			return nil, nil
		}
		action := "continue"
		if remote["outcome"] == "transfer_required" {
			action = "connect"
		}
		if remote["outcome"] == "pending" {
			action = "ping"
		}
		choices = []pendingView{{id, action, remote["outcome"].(string)}}
	}
	for _, op := range choices {
		if op.RequestID == a.ID {
			return remote, nil
		}
	}
	choices = append(choices, pendingView{a.ID, a.Action, "unconfirmed"})
	return chooseOperation(choices), nil
}

func chooseOperation(choices []pendingView) RuntimeResult {
	return RuntimeResult{"outcome": "operation_required", "operations": choices,
		"message": "Choose one requestId. For pending transfers, read each candidate by requestId to compare the session and destination BOX before asking for consent."}
}

func upgradeNotice() RuntimeResult {
	return RuntimeResult{"outcome": "upgrade_required", "message": "Для управления сессиями подтвердите доступ в браузере через nearic login. Действующие подключения сохранятся после подтверждения."}
}

func (s *runtimeSession) start(ctx context.Context, ns string, a attempt) (RuntimeResult, error) {
	q := sessionRequest{
		Action: a.Action, RequestID: a.ID, DeviceID: a.Device, Transfer: a.Transfer, Title: a.Title,
		VoiceProgress: a.VoiceProgress, MidWorkPolicy: a.MidWorkPolicy, WakeWordID: a.WakeWordID,
	}
	return s.send(ctx, ns, a.Route, q, &a)
}

func (s *runtimeSession) send(ctx context.Context, ns, route string, q sessionRequest, a *attempt) (RuntimeResult, error) {
	if a != nil && !a.Sent {
		if err := s.remember(*a); err != nil {
			return nil, err
		}
	}
	auth, err := s.ensureAccess(ctx)
	if err != nil {
		return nil, err
	}
	if auth["outcome"] != "authorized" {
		if a != nil && !a.Sent {
			switch auth["outcome"] {
			case "authorization_pending":
				auth["requestId"] = a.ID
			case "migration_action_required", "migration_review_required", "upgrade_required":
				if s.p.Token.Scope == runtimeScope {
					auth["requestId"] = a.ID
					break
				}
				if err = s.forget(a.ID); err != nil {
					return nil, err
				}
			}
		}
		return auth, nil
	}
	q.ContextKey = route
	if q.SourceKey, err = s.source(ns); err != nil {
		return nil, err
	}
	if a != nil && !a.Sent {
		if err = s.selectSession(ns, a.Name, &q); err != nil {
			return nil, err
		}
		a.Grant, a.Sent = s.p.Token.GrantID, true
		if err = s.remember(*a); err != nil {
			return nil, err
		}
	}
	body, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	v, err := s.postSessions(ctx, body)
	if err != nil {
		return unresolved(q.RequestID), nil
	}
	if a != nil && v.Outcome == "request_not_found" && (q.Action == "continue" || q.Action == "cancel") {
		// A missing receipt does not prove that a timed-out send never ran.
		if q.Action == "cancel" {
			return RuntimeResult{"outcome": "cancelled", "requestId": a.ID, "mayHaveStarted": true}, s.forget(a.ID)
		}
		return RuntimeResult{"outcome": "result_unknown", "requestId": a.ID, "message": "Итог запроса неизвестен. Повторной отправки не было. Чтобы прекратить ожидание, выполните nearic cancel --request-id " + a.ID + "."}, nil
	}
	// Recovery reads use only an operation ID. Also check the original intent
	// before offering (or automatically accepting for a closed shell) a move.
	if v.Outcome == "transfer_required" && a != nil {
		expected := sessionRequest{}
		if err = s.selectSession(ns, a.Name, &expected); err != nil {
			return nil, err
		}
		if !matchesSelection(expected, v) || (a.Device != "" && a.Device != v.DeviceID) {
			return unresolved(a.ID), nil
		}
	}
	result, err := s.present(ns, q, v)
	if errors.Is(err, errSessionResponse) {
		return unresolved(q.RequestID), nil
	}
	if err != nil {
		return nil, err
	}
	if a != nil {
		if err = s.forget(a.ID); err != nil {
			return unresolved(a.ID), nil
		}
		if v.Outcome == "transfer_required" && a.Action == "connect" && a.Transfer == "" && a.Name != "" && s.closedShell(ns, v.PreviousContextKey) {
			// The server rechecks the versions bound into this particular challenge.
			return s.start(ctx, ns, attempt{ID: NewOperationID(), Route: route, Action: "connect", Name: a.Name, Title: a.Title, Transfer: v.Transfer, Device: v.DeviceID})
		}
	}
	return result, nil
}

// Preserve the recovery handle even when the transport succeeded but the
// response could not be correlated to this operation.
func unresolved(id string) RuntimeResult {
	r := outcome("temporarily_unavailable")
	if id != "" {
		r["requestId"] = id
		r["message"] = "Не удалось подтвердить ответ. Продолжите исходный запрос через nearic continue --request-id " + id + ". Повторно отправлять команду не нужно."
	}
	return r
}

func (s *runtimeSession) expireAndRecover(ctx context.Context) (RuntimeResult, error) {
	if _, err := s.db.Exec("DELETE FROM session_attempts WHERE expires<=?", time.Now().Unix()); err != nil {
		return nil, err
	}
	// Resolve a lost cancellation before any subsequent exchange can consume
	// the code or another chat can attach a request to that login.
	var data string
	err := s.db.QueryRow(`SELECT data FROM session_attempts WHERE json_extract(data,'$.Cancelling')=1
 AND route IN (SELECT channel_key FROM conversations WHERE origin=? AND installation=?)`, s.origin, s.p.ID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a attempt
	if err = json.Unmarshal([]byte(data), &a); err != nil {
		return nil, err
	}
	return s.cancelLogin(ctx, a)
}

func (s *runtimeSession) cancelLogin(ctx context.Context, a attempt) (RuntimeResult, error) {
	var waiting int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM session_attempts WHERE id<>? AND json_extract(data,'$.Ended')=''
 AND route IN (SELECT channel_key FROM conversations WHERE origin=? AND installation=?)`, a.ID, s.origin, s.p.ID).Scan(&waiting)
	if err != nil {
		return nil, err
	}
	reason := "cancelled"
	if pending := s.p.Pending; pending != nil && waiting == 0 {
		a.Cancelling = true
		if err = s.remember(a); err != nil {
			return nil, err
		}
		client, err := s.oauth(pending.ID)
		if err != nil {
			return nil, err
		}
		var response struct{ Outcome, Error string }
		status, err := client.postToken(ctx, url.Values{"client_id": {runtimeClient}, "grant_type": {"urn:nearic:grant-type:cancel_device_code"}, "device_code": {pending.Code}}, &response)
		if err != nil {
			return nil, err
		}
		switch {
		case status == 200 && response.Outcome == "cancelled":
		case status == 400 && (response.Error == "expired_token" || response.Error == "access_denied"):
		case status == 400 && response.Error == "invalid_grant":
			reason = "check_owner_access"
		default:
			return nil, ErrInvalidDeviceAuthorizationResponse
		}
		s.p.Pending = nil
		if err = s.save(); err != nil {
			return nil, err
		}
	}
	a.Cancelling = false
	a.Ended = reason
	return RuntimeResult{"outcome": reason, "requestId": a.ID}, s.remember(a)
}
