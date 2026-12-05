package core

import (
	"context"
	"encoding/json"
)

// Every disclosure of a BOX name or session requires fresh server evidence.
// A channel check neither pings the BOX nor creates a replacement channel.
func (s *runtimeSession) verify(ctx context.Context, v localSession) (RuntimeResult, error) {
	if s.p.Token.GrantID == "" {
		return outcome("access_revoked"), nil
	}
	auth, err := s.authorize(ctx)
	if err != nil || auth["outcome"] != "authorized" {
		return auth, err
	}
	key := v.Key
	if key == "" {
		key = NewOperationID()
	}
	checked, err := s.check(ctx, &runtimeAction{Key: key, Channel: v.Channel, Device: v.Device})
	if err != nil {
		return nil, err
	}
	if checked.Outcome == "access_revoked" {
		return s.clearAccess(checked.Outcome)
	}
	if checked.Outcome == "connected" {
		return RuntimeResult{"outcome": "connected", "session": v.Name, "deviceId": v.Device, "deviceName": checked.Device.Name}, nil
	}
	return outcome(checked.Outcome), nil
}

func (s *runtimeSession) manage(ctx context.Context, q RuntimeRequest, route string) (RuntimeResult, error) {
	if q.Action == "disconnect" {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err = tx.Exec("UPDATE local_sessions SET owner=NULL,generation=? WHERE owner=?", NewOperationID(), route); err != nil {
			return nil, err
		}
		if _, err = tx.Exec(`UPDATE runtime_actions SET finished=1,data=json_set(data,'$.Result',json_object('outcome','cancelled'))
 WHERE route=? AND finished=0 AND json_extract(data,'$.Sent')=0`, route); err != nil {
			return nil, err
		}
		return outcome("disconnected"), tx.Commit()
	}
	restore := "automatic"
	if q.Platform == "terminal" {
		restore = "shell"
	}
	result := RuntimeResult{"outcome": q.Action, "signedIn": false}
	list := []RuntimeResult{}
	if q.Action == "status" {
		result["restore"], result["availability"], result["inbound"] = restore, "unknown", "unsupported"
	} else {
		result["sessions"] = list
	}
	if s.p.Token.GrantID == "" {
		return result, nil
	}
	// Listing is independent of the caller's current BOX. A removed BOX
	// must not prevent discovery of other authorized sessions.
	var active localSession
	if q.Action == "status" {
		var err error
		active, err = s.active(route)
		if err != nil {
			return nil, err
		}
	}
	verified, err := s.verify(ctx, active)
	if err != nil || (verified["outcome"] != "connected" && verified["outcome"] != "ok") {
		return verified, err
	}
	result["signedIn"] = true
	if q.Action == "status" {
		if active.Key != "" {
			result["session"] = active.Name
			if active.Channel != "" {
				result["deviceId"], result["deviceName"] = active.Device, verified["deviceName"]
			}
		}
		return result, nil
	}
	ns, _ := json.Marshal([]string{q.Platform, q.Profile})
	rows, err := s.db.QueryContext(ctx, selectSession+"WHERE l.scope=? AND h.channel_id IS NOT NULL ORDER BY l.name", s.scope(string(ns)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []localSession
	for rows.Next() {
		v, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, v)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, v := range sessions {
		info, err := s.verify(ctx, v)
		if err != nil {
			return nil, err
		}
		if info["outcome"] == "access_denied" {
			continue
		}
		if info["outcome"] != "connected" {
			return info, nil
		}
		delete(info, "outcome")
		info["active"] = v.Owner != "" && v.Owner == route
		list = append(list, info)
	}
	result["sessions"] = list
	return result, nil
}
