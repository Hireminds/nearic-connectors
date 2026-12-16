package core

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

type RuntimeRequest struct {
	ShellPID int       `json:"-"`
	Title    string    `json:"title,omitempty"`
	Question *Question `json:"question,omitempty"`
	// Native delivery receipts cannot be supplied through the CLI or MCP.
	Native        bool   `json:"-"`
	AnswerID      string `json:"-"`
	Resolution    string `json:"-"`
	Session       string `json:"session,omitempty"`
	Transfer      string `json:"transfer,omitempty"`
	Platform      string `json:"platform"`
	Profile       string `json:"profile"`
	Conversation  string `json:"conversation"`
	Action        string `json:"action"`
	DeviceID      string `json:"deviceId,omitempty"`
	RequestID     string `json:"requestId,omitempty"`
	VoiceProgress string `json:"voiceProgress,omitempty"`
	MidWorkPolicy string `json:"midWorkPolicy,omitempty"`
	WakeWordID    string `json:"wakeWordId,omitempty"`
}

type RuntimeResult map[string]any

func outcome(name string) RuntimeResult { return RuntimeResult{"outcome": name} }

type Runtime struct {
	origin string
	client *http.Client
}

func NewRuntime(origin string, client *http.Client) (*Runtime, error) {
	u, err := url.Parse(origin)
	if err != nil || !validHTTPSURL(u) || origin != "https://"+u.Host {
		return nil, errors.New("invalid Nearic origin")
	}
	return &Runtime{origin, newConnectorHTTPClient(client)}, nil
}

type runtimeProfile struct {
	ID, KeyID string
	Key       ed25519.PrivateKey
	Pending   *runtimeLogin
	Token     DeviceAccessToken
	Expires   time.Time
	Rotation  string
}

type runtimeSession struct {
	*Runtime
	db                  *sql.DB
	p                   runtimeProfile
	public, fingerprint string
}

const runtimeSchema = `
CREATE TABLE IF NOT EXISTS runtime_profile(origin TEXT PRIMARY KEY, data BLOB NOT NULL);
`

// Only a single bounded step holds this lock. Browser waits and polling delays
// happen in callers, so a closed client never owns a pending authorization.
func (r *Runtime) run(ctx context.Context, req RuntimeRequest, login bool) RuntimeResult {
	dir, err := privateRouteDirectory()
	if err != nil {
		return profileFailure("directory", err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "runtime.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return profileFailure("lock", err)
	}
	defer lock.Close()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || waitForPoll(ctx, 25*time.Millisecond) != nil {
			return outcome("temporarily_unavailable")
		}
	}
	db, err := OpenRoutes(ctx)
	if err != nil {
		return profileFailure("database", err)
	}
	defer db.Close()
	s := runtimeSession{Runtime: r, db: db}
	if err = s.load(ctx); err != nil {
		return profileFailure("load_or_migrate", err)
	}
	if req.Platform == "terminal" && !s.registerShell(req.Conversation, req.ShellPID) {
		return outcome("context_unverified")
	}
	if req.Action == "logout" {
		result, err := s.clearAccess("logged_out")
		if err != nil {
			return profileFailure("logout", err)
		}
		return result
	}
	if pending := s.p.Pending; pending != nil && !time.Now().Before(pending.Prompt.ExpiresAt) {
		reason := "authorization_expired"
		if pending.ExchangeUncertain {
			reason = "check_owner_access"
		}
		if _, err = s.endLogin(reason); err != nil {
			return profileFailure("expired_authorization", err)
		}
		if pending.ExchangeUncertain {
			return s.ownerNotice()
		}
	}
	recovered, err := s.expireAndRecover(ctx)
	if err != nil {
		return outcome("temporarily_unavailable")
	}
	if recovered["outcome"] == "check_owner_access" {
		return s.ownerNotice()
	}
	var result RuntimeResult
	if login {
		// Explicit login must discover revocation even while the cached token is young.
		s.p.Expires = time.Time{}
		result, err = s.ensureAccess(ctx)
	} else {
		result, err = s.action(ctx, req)
	}
	if err != nil {
		return outcome("temporarily_unavailable")
	}
	if result["outcome"] == "check_owner_access" {
		return s.ownerNotice()
	}
	return result
}

func (r *Runtime) Login(ctx context.Context) RuntimeResult { return r.run(ctx, RuntimeRequest{}, true) }

// ValidClaudeConversationID validates a Claude Code or Cowork session identifier.
func ValidClaudeConversationID(v string) bool {
	if len(v) == 0 || len(v) > 256 || !utf8.ValidString(v) || strings.TrimSpace(v) != v {
		return false
	}
	if strings.HasPrefix(strings.ToLower(v), "toolu_") {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (r *Runtime) Handle(ctx context.Context, q RuntimeRequest) RuntimeResult {
	if (q.Title != "" && (q.Action != "connect" || !validTitle(q.Title))) || !validQuestionRequest(q) {
		return outcome("invalid_request")
	}
	if (q.Action == "status" || q.Action == "logout") && q.Platform == "" && q.Profile == "" && q.Conversation == "" {
		if q.Session != "" || q.Transfer != "" || q.RequestID != "" || q.DeviceID != "" {
			return outcome("invalid_request")
		}
		return r.run(ctx, q, false)
	}
	for _, v := range []string{q.Platform, q.Profile, q.Conversation} {
		if strings.TrimSpace(v) == "" || strings.ContainsRune(v, 0) {
			return outcome("context_unverified")
		}
	}
	if q.Platform == "codex" && !channelUUID.MatchString(q.Conversation) {
		return outcome("context_unverified")
	}
	if q.Platform == "claude" && !ValidClaudeConversationID(q.Conversation) {
		return outcome("context_unverified")
	}
	if q.Platform == "terminal" && (q.Profile != "shell" || !channelUUID.MatchString(q.Conversation)) {
		return outcome("context_unverified")
	}
	if !validName(q.Session) || q.Session != "" && q.Action != "connect" || q.Transfer != "" && (q.Session == "" || len(q.Transfer) > 128) {
		return outcome("invalid_request")
	}
	if (q.Action != "voiceSettings") && (q.VoiceProgress != "" || q.MidWorkPolicy != "" || q.WakeWordID != "") {
		return outcome("invalid_request")
	}
	switch q.Action {
	case "status", "sessions", "disconnect", "logout":
		if q.RequestID != "" || q.DeviceID != "" {
			return outcome("invalid_request")
		}
	case "connect", "ping", "continue", "cancel", "ask", "askResult", "resolveQuestion":
	case "voiceSettings":
		if !validateVoiceSettingsRequest(q) {
			return outcome("invalid_request")
		}
	default:
		return outcome("invalid_request")
	}
	if q.DeviceID != "" && !channelUUID.MatchString(q.DeviceID) || q.RequestID != "" && !channelUUID.MatchString(q.RequestID) {
		return outcome("invalid_request")
	}
	return r.run(ctx, q, false)
}

func (s *runtimeSession) save() error {
	data, err := json.Marshal(s.p)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("INSERT OR REPLACE INTO runtime_profile VALUES (?,?)", s.origin, data)
	return err
}

func newProfile() (runtimeProfile, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return runtimeProfile{}, err
	}
	return runtimeProfile{ID: NewOperationID(), KeyID: NewOperationID(), Key: key}, nil
}

func (s *runtimeSession) load(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, runtimeSchema+sessionSchema); err != nil {
		return err
	}
	var data []byte
	err := s.db.QueryRowContext(ctx, "SELECT data FROM runtime_profile WHERE origin=?", s.origin).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		s.p, err = newProfile()
		if err != nil {
			return err
		}

		if err = s.save(); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if json.Unmarshal(data, &s.p) != nil || len(s.p.Key) != ed25519.PrivateKeySize {
		return errUnsafeRoutes
	}
	der, err := x509.MarshalPKIXPublicKey(s.p.Key.Public())
	if err != nil {
		return err
	}
	digest := sha256.Sum256(der)
	s.public = base64.RawURLEncoding.EncodeToString(der)
	s.fingerprint = base64.RawURLEncoding.EncodeToString(digest[:])
	return nil
}
