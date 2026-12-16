package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

type QuestionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type Question struct {
	Title     string           `json:"title"`
	Context   string           `json:"context,omitempty"`
	Options   []QuestionOption `json:"options,omitempty"`
	AllowText *bool            `json:"allowText,omitempty"`
	Multiple  bool             `json:"multiple,omitempty"`
}

type QuestionAnswer struct {
	AnswerID  string   `json:"answerId"`
	OptionIDs []string `json:"optionIds,omitempty"`
	Text      string   `json:"text,omitempty"`
}

// The service's string limits use UTF-16 code units, including for emoji.
func literal(s string, limit int) bool {
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return false
	}
	for _, r := range s {
		limit--
		if r > 0xffff {
			limit--
		}
		if limit < 0 {
			return false
		}
	}
	return true
}

func validTitle(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && literal(s, 80) && strings.IndexFunc(s, unicode.IsControl) < 0
}

func (q *Question) valid() bool {
	if q == nil || strings.TrimSpace(q.Title) == "" || !literal(q.Title, 1024) || !literal(q.Context, 4096) || len(q.Options) > 24 || len(q.Options) == 0 && q.AllowText != nil && !*q.AllowText {
		return false
	}
	ids := map[string]bool{}
	for _, o := range q.Options {
		if strings.TrimSpace(o.ID) == "" || !literal(o.ID, 64) || !literal(o.Label, 256) || !literal(o.Description, 512) || strings.IndexFunc(o.ID, unicode.IsControl) >= 0 || ids[o.ID] || strings.TrimSpace(o.Label) == "" {
			return false
		}
		ids[o.ID] = true
	}
	var encoded bytes.Buffer
	e := json.NewEncoder(&encoded)
	e.SetEscapeHTML(false)
	return e.Encode(q) == nil && encoded.Len()-1 <= 16000
}

func ParseQuestion(raw []byte) (*Question, error) {
	var question Question
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if !utf8.Valid(raw) || d.Decode(&question) != nil || d.Decode(new(any)) != io.EOF || !question.valid() {
		return nil, errors.New("invalid question")
	}
	return &question, nil
}

func validQuestionRequest(q RuntimeRequest) bool {
	if q.Action != "resolveQuestion" && (q.Resolution != "" || q.AnswerID != "") {
		return false
	}
	if q.Action != "ask" && q.Question != nil {
		return false
	}
	switch q.Action {
	case "ask":
		return q.DeviceID == "" && q.Question.valid()
	case "askResult":
		return q.DeviceID == "" && q.RequestID != ""
	case "resolveQuestion":
		if !q.Native || q.DeviceID != "" || q.RequestID == "" || q.AnswerID != "" && !channelUUID.MatchString(q.AnswerID) {
			return false
		}
		switch q.Resolution {
		case "closed", "cancelled", "expired":
			return true
		case "accepted", "unknown", "rejected":
			return q.AnswerID != ""
		}
		return false
	}
	return !q.Native
}

// Questions are addressed by the current conversation and a stable request ID. A poll
// is a single signed read, so the installation lock is never held while the owner decides.
func (s *runtimeSession) questionAction(ctx context.Context, ns, route string, q RuntimeRequest) (RuntimeResult, error) {
	if s.p.Token.GrantID == "" {
		return outcome("authentication_required"), nil
	}
	if s.p.Token.Scope == oldScope {
		return upgradeNotice(), nil
	}
	auth, err := s.ensureAccess(ctx)
	if err != nil || auth["outcome"] != "authorized" {
		return auth, err
	}
	source, err := s.source(ns)
	if err != nil {
		return nil, err
	}
	id := q.RequestID
	if id == "" {
		id = NewOperationID()
	}
	body, err := json.Marshal(sessionRequest{sessionAddress: sessionAddress{SourceKey: source, ContextKey: route}, Action: q.Action, RequestID: id, Question: q.Question, Native: q.Native && q.Action == "ask", AnswerID: q.AnswerID, Resolution: q.Resolution})
	if err != nil {
		return nil, err
	}
	unknown := RuntimeResult{"outcome": "result_unknown", "questionId": id, "requestId": id}
	v, err := s.postSessions(ctx, body)
	if err != nil {
		return unknown, nil
	}
	switch v.Outcome {
	case "access_revoked", "authorization_required":
		return s.clearAccess("access_revoked")
	case "access_denied", "request_not_found", "request_conflict", "context_unverified", "authentication_required", "invalid_request", "connect_required", "unavailable":
		return outcome(v.Outcome), nil
	case "pending", "answered", "closed", "cancelled", "expired", "rejected", "accepted", "unknown", "delivered":
	default:
		return unknown, nil
	}
	if v.QuestionID != id {
		return unknown, nil
	}
	result := RuntimeResult{"outcome": v.Outcome, "questionId": id, "requestId": id}
	if v.Outcome == "answered" {
		a := v.Answer
		if a == nil || !channelUUID.MatchString(a.AnswerID) || (len(a.OptionIDs) == 0) == (strings.TrimSpace(a.Text) == "") {
			return unknown, nil
		}
		result["answer"] = a
	}
	return result, nil
}
