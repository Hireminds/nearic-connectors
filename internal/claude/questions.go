package claude

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

type questionHook struct {
	Event    string                     `json:"hook_event_name"`
	Session  string                     `json:"session_id"`
	Turn     string                     `json:"turn_id"`
	Agent    string                     `json:"agent_id"`
	Tool     string                     `json:"tool_name"`
	Call     string                     `json:"tool_use_id"`
	Input    map[string]json.RawMessage `json:"tool_input"`
	Response json.RawMessage            `json:"tool_response"`
}

type questionInput struct {
	Question    string                                `json:"question"`
	Header      string                                `json:"header"`
	MultiSelect bool                                  `json:"multiSelect"`
	Options     []struct{ Label, Description string } `json:"options"`
}

// Unknown kinds of prompts (including masked or approval fields) stay in the
// host. Only the ordinary AskUserQuestion choice form has an exact inverse.
var restrictedPrompt = regexp.MustCompile(`(?i)(password|passphrase|secret|token|api.?key|private.?key|credential|one.?time.?code|permission|approve|парол|секрет|токен|ключ.?доступа|разреши|подтверд|код.?подтверждения)`)

func (h questionHook) question() *core.Question {
	raw := h.Input["questions"]
	var form []questionInput
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if h.Input["answers"] != nil || decoder.Decode(&form) != nil || len(form) != 1 ||
		len(form[0].Options) < 2 || len(form[0].Options) > 4 || restrictedPrompt.Match(raw) {
		return nil
	}
	for field := range h.Input {
		if field != "questions" && field != "metadata" {
			return nil
		}
	}
	q := &core.Question{Title: form[0].Question, Context: form[0].Header, Multiple: form[0].MultiSelect}
	labels := map[string]bool{}
	for i, o := range form[0].Options {
		if strings.TrimSpace(o.Label) == "" || labels[o.Label] || (q.Multiple && strings.Contains(o.Label, ",")) {
			return nil
		}
		labels[o.Label] = true
		q.Options = append(q.Options, core.QuestionOption{ID: strconv.Itoa(i + 1), Label: o.Label, Description: o.Description})
	}
	return q
}

func answerText(q *core.Question, a *core.QuestionAnswer) string {
	if len(a.OptionIDs) == 0 {
		return a.Text
	}
	if len(a.OptionIDs) > 1 && !q.Multiple {
		return ""
	}
	seen := map[string]bool{}
	var labels []string
	for _, id := range a.OptionIDs {
		index, err := strconv.Atoi(id)
		if err != nil || index < 1 || index > len(q.Options) || id != q.Options[index-1].ID || seen[id] {
			return ""
		}
		seen[id] = true
		labels = append(labels, q.Options[index-1].Label)
	}
	return strings.Join(labels, ", ")
}

func questionDigest(v ...any) string {
	b, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// Claude runs the hooks in independent processes. Persist only opaque call
// keys and answer fingerprints, never original questions, answers or host IDs.
const questionCalls = `CREATE TABLE IF NOT EXISTS claude_calls (
	call TEXT PRIMARY KEY, form TEXT NOT NULL, request TEXT NOT NULL UNIQUE,
	expires INTEGER NOT NULL, claimed INTEGER NOT NULL DEFAULT 0,
	answer TEXT NOT NULL DEFAULT '', digest TEXT NOT NULL DEFAULT ''
)`

type questionRuntime func(context.Context, core.RuntimeRequest) core.RuntimeResult

// QuestionHook returns no decision for an unsupported, unaddressed or stale
// invocation. In particular a failed Nearic lookup must never deny a host tool.
func QuestionHook(ctx context.Context, in io.Reader, out io.Writer, profile string, handle questionRuntime) {
	var h questionHook
	d := json.NewDecoder(io.LimitReader(in, 65536))
	if d.Decode(&h) != nil || d.Decode(new(any)) != io.EOF || profile == "" || h.Tool != "AskUserQuestion" || !core.ValidClaudeConversationID(h.Session) || h.Agent != "" || h.Call == "" && h.Event != "PermissionRequest" {
		return
	}
	call := questionDigest(profile, h.Session, h.Call)
	db, err := core.OpenRoutes(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, questionCalls); err != nil {
		return
	}
	now := time.Now().Unix()
	if _, err = db.ExecContext(ctx, "DELETE FROM claude_calls WHERE expires<?", now); err != nil {
		return
	}
	req := core.RuntimeRequest{Platform: "claude", Profile: profile, Conversation: h.Session, Native: true}
	if h.Event == "PostToolUse" || h.Event == "PostToolUseFailure" {
		// Keep a short-lived tombstone: a repeated event must not recreate
		// the same question or deliver a second response.
		var digest string
		err = db.QueryRowContext(ctx, `UPDATE claude_calls SET claimed=2 WHERE call=? AND claimed=1 RETURNING request, answer, digest`, call).Scan(&req.RequestID, &req.AnswerID, &digest)
		if err != nil {
			return
		}
		req.Action = "resolveQuestion"
		req.Resolution = "closed"
		var response struct {
			Answers map[string]string `json:"answers"`
		}
		if req.AnswerID != "" && h.Event == "PostToolUse" && json.Unmarshal(h.Response, &response) == nil && digest == questionDigest(response.Answers) {
			req.Resolution = "accepted"
		} else {
			req.AnswerID = ""
		}
		handle(ctx, req)
		return
	}
	req.Question = h.question()
	if req.Question == nil {
		return
	}
	question := req.Question
	form := questionDigest(profile, h.Session, h.Turn, question)
	switch h.Event {
	case "PreToolUse":
		_, err = db.ExecContext(ctx, `INSERT INTO claude_calls(call,form,request,expires) VALUES(?,?,?,?) ON CONFLICT(call) DO NOTHING`, call, form, core.NewOperationID(), now+300)
		// The interactive UI races PermissionRequest. A Nearic --print
		// worker instead needs the answer directly on its PreToolUse call.
		if err != nil || os.Getenv(channelDisableEnv) != "off" {
			return
		}
	case "PermissionRequest":
	default:
		return
	}
	// PermissionRequest normally lacks tool_use_id. Correlate only a unique
	// recent PreToolUse of this form in the exact same conversation. Parallel
	// identical prompts are ambiguous even if one has already been claimed.
	err = db.QueryRowContext(ctx, `UPDATE claude_calls SET claimed=1 WHERE form=? AND claimed=0 AND expires>=? AND
		((?<>'' AND call=?) OR (?='' AND (SELECT count(*) FROM claude_calls WHERE form=? AND claimed<2)=1))
		RETURNING request`, form, now+270, h.Call, call, h.Call, form).Scan(&req.RequestID)
	if err != nil {
		return
	}
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	req.Action = "ask"
	cleanupNeeded := false
	for {
		res := handle(wait, req)
		if res["outcome"] == "pending" || res["outcome"] == "answered" || res["outcome"] == "result_unknown" {
			cleanupNeeded = true
		}
		if res["outcome"] == "answered" {
			a, ok := res["answer"].(*core.QuestionAnswer)
			if !ok || a == nil || wait.Err() != nil {
				break
			}
			answer := answerText(question, a)
			if strings.TrimSpace(answer) == "" {
				break
			}
			// Reserve the exact attempt before handing it over. A lost response
			// or a crash after stdout must never replay the answer. PostToolUse
			// upgrades this state only once the original call is confirmed.
			reserve := req
			reserve.Action, reserve.Question = "resolveQuestion", nil
			reserve.Resolution, reserve.AnswerID = "unknown", a.AnswerID
			if handle(wait, reserve)["outcome"] != "unknown" || wait.Err() != nil {
				break
			}
			answers := map[string]string{question.Title: answer}
			saved, err := db.ExecContext(wait, `UPDATE claude_calls SET answer=?, digest=? WHERE request=? AND claimed=1 AND answer=''`, a.AnswerID, questionDigest(answers), req.RequestID)
			if err != nil {
				break
			}
			if n, err := saved.RowsAffected(); err != nil || n != 1 {
				return
			}
			h.Input["answers"], _ = json.Marshal(answers)
			decision := map[string]any{"hookEventName": h.Event}
			if h.Event == "PermissionRequest" {
				decision["decision"] = map[string]any{"behavior": "allow", "updatedInput": h.Input}
			} else {
				decision["permissionDecision"] = "allow"
				decision["updatedInput"] = h.Input
			}
			_ = json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": decision})
			return
		}
		if res["outcome"] != "pending" || wait.Err() != nil {
			break
		}
		select {
		case <-wait.Done():
		case <-time.After(time.Second):
		}
		if wait.Err() != nil {
			break
		}
		req.Action, req.Question = "askResult", nil
	}
	// The application still owns the original prompt. Retire only its Nearic
	// mirror when the hook times out, is interrupted, or cannot read a result.
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer stop()
	req.Action, req.Question, req.Resolution = "resolveQuestion", nil, "closed"
	if r, err := db.ExecContext(cleanup, `UPDATE claude_calls SET claimed=2 WHERE request=? AND claimed=1`, req.RequestID); err == nil {
		if n, _ := r.RowsAffected(); n == 1 && cleanupNeeded {
			handle(cleanup, req)
		}
	}
}
