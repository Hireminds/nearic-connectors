package core

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type SessionVoiceView struct {
	SessionID          string `json:"sessionId"`
	VoiceProgress      string `json:"voiceProgress"`
	MidWorkPolicy      string `json:"midWorkPolicy"`
	ProgressCooldownMs int    `json:"progressCooldownMs"`
	UpdatedBy          string `json:"updatedBy"`
}

type DeviceVoiceView struct {
	DeviceID          string  `json:"deviceId"`
	DesiredWordID     string  `json:"desiredWordId"`
	ReportedWordID    *string `json:"reportedWordId,omitempty"`
	ReportedSha256Hex *string `json:"reportedSha256Hex,omitempty"`
	ActivationMode    string  `json:"activationMode"`
	FollowUpWindowMs  int     `json:"followUpWindowMs"`
}

type DesiredWakeWordView struct {
	WordID      string `json:"wordId"`
	DisplayName string `json:"displayName"`
	Version     string `json:"version"`
	Sha256      string `json:"sha256,omitempty"`
}

type WakeWordCatalogView struct {
	WordID          string `json:"wordId"`
	DisplayName     string `json:"displayName"`
	Version         string `json:"version"`
	Sha256Hex       string `json:"sha256Hex"`
	SizeBytes       int    `json:"sizeBytes"`
	ThresholdScaled int    `json:"thresholdScaled"`
	IsDefault       bool   `json:"isDefault"`
}

func validateVoiceSettingsRequest(q RuntimeRequest) bool {
	ctrl := VoiceSessionControl{
		RequestID:     q.RequestID,
		DeviceID:      q.DeviceID,
		VoiceProgress: VoiceProgressMode(q.VoiceProgress),
		MidWorkPolicy: MidWorkPolicy(q.MidWorkPolicy),
		WakeWordID:    q.WakeWordID,
	}
	return ctrl.Validate() == nil
}

func presentVoiceSettings(v sessionReply, result RuntimeResult) (RuntimeResult, error) {
	if v.RequestID == "" || !channelUUID.MatchString(v.DeviceID) {
		return nil, errSessionResponse
	}
	result["deviceId"] = v.DeviceID
	if v.VoiceWakeCapable != nil {
		result["voiceWakeCapable"] = *v.VoiceWakeCapable
	} else {
		result["voiceWakeCapable"] = false
	}
	if v.BoxVoiceOnline != nil {
		result["boxVoiceOnline"] = *v.BoxVoiceOnline
	}
	if v.SessionVoice != nil {
		if !ValidVoiceProgressMode(VoiceProgressMode(v.SessionVoice.VoiceProgress)) ||
			!ValidMidWorkPolicy(MidWorkPolicy(v.SessionVoice.MidWorkPolicy)) {
			return nil, errSessionResponse
		}
		result["sessionVoice"] = v.SessionVoice
	}
	if v.DeviceVoice != nil {
		result["deviceVoice"] = v.DeviceVoice
	}
	if v.DesiredWakeWord != nil {
		if !ValidWakeWordID(v.DesiredWakeWord.WordID) {
			return nil, errSessionResponse
		}
		result["desiredWakeWord"] = v.DesiredWakeWord
	}
	if len(v.WakeWords) > 0 {
		result["wakeWords"] = v.WakeWords
	}
	return result, nil
}

// VoiceBridgeTLSConfig extracts any custom RootCAs configured on Runtime's HTTP transport.
func (r *Runtime) VoiceBridgeTLSConfig() *tls.Config {
	if r.client == nil {
		return nil
	}
	if tr, ok := r.client.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
		return tr.TLSClientConfig.Clone()
	}
	return nil
}

// VoiceBridgeEndpoint converts https://<host> to wss://<host>/connector/v1/voice/bridge.
func (r *Runtime) VoiceBridgeEndpoint() string {
	if strings.HasPrefix(r.origin, "https://") {
		return "wss://" + strings.TrimPrefix(r.origin, "https://") + ConnectorVoiceWSPath
	}
	if strings.HasPrefix(r.origin, "http://") {
		return "ws://" + strings.TrimPrefix(r.origin, "http://") + ConnectorVoiceWSPath
	}
	return r.origin + ConnectorVoiceWSPath
}

// BuildSignedVoiceWSHeaders constructs Ed25519-signed HTTP Upgrade headers for /connector/v1/voice/bridge
// using the local installation profile in SQLite without exposing the private key outside Go.
func (r *Runtime) BuildSignedVoiceWSHeaders(ctx context.Context, endpoint string, forceRefresh bool) (map[string]string, error) {
	if strings.TrimSpace(endpoint) == "" {
		endpoint = r.VoiceBridgeEndpoint()
	}
	auth, err := r.LoadVoiceBridgeAuth(ctx, forceRefresh)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	httpScheme := "https"
	if strings.EqualFold(u.Scheme, "ws") || strings.EqualFold(u.Scheme, "http") {
		httpScheme = "http"
	}
	path := u.EscapedPath()
	if path == "" || path == "/" {
		path = ConnectorVoiceWSPath
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	out := make(map[string]string, 5)
	if len(auth.PrivateKey) == ed25519.PrivateKeySize && auth.KeyID != "" {
		signTarget := fmt.Sprintf("%s://%s%s", httpScheme, u.Host, path)
		signedReq, err := SignRequestWithMethod(ctx, http.MethodGet, signTarget, "application/json", nil, auth.PrivateKey, auth.KeyID, auth.BearerToken)
		if err != nil {
			return nil, err
		}
		for _, h := range []string{"Authorization", "Content-Type", "Content-Digest", "Signature-Input", "Signature"} {
			if val := signedReq.Header.Get(h); val != "" {
				out[h] = val
			}
		}
	} else if auth.BearerToken != "" {
		out["Authorization"] = "Bearer " + auth.BearerToken
	}
	return out, nil
}

// AcquireVoiceBridgeLock ensures at most one persistent voice-bridge daemon runs per platform on a profile.
func AcquireVoiceBridgeLock(platform string) (*os.File, error) {
	dir, err := privateRouteDirectory()
	if err != nil {
		return nil, err
	}
	norm := normalizePlatformKey(platform)
	name := "voice-bridge"
	if norm != "" && norm != "auto" {
		name += "-" + norm
	}
	lockPath := filepath.Join(dir, name+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("nearic voice-bridge is already running for this profile")
	}
	return f, nil
}

// UnresolvedVoiceRoute identifies a local SQLite conversation route whose
// server session status could not be confirmed due to a transient error.
type UnresolvedVoiceRoute struct {
	SourceKey  string
	ContextKey string
	Platform   string
}

// VoiceBridgeStateSnapshot carries authenticated credentials, confirmed active
// session bindings, and any local routes whose status lookup failed transiently.
type VoiceBridgeStateSnapshot struct {
	Auth             VoiceBridgeAuth
	Bindings         []BridgeSessionBinding
	UnresolvedRoutes []UnresolvedVoiceRoute
}

// LoadVoiceBridgeAuth refreshes or loads installation credentials under runtime.lock
// without querying individual session routes over HTTP.
func (r *Runtime) LoadVoiceBridgeAuth(ctx context.Context, forceRefresh bool) (VoiceBridgeAuth, error) {
	snap, err := r.loadVoiceBridgeSnapshot(ctx, "auto", forceRefresh, false)
	return snap.Auth, err
}

// LoadVoiceBridgeState authenticates using the local installation profile and enumerates bound sessions for the target platform.
func (r *Runtime) LoadVoiceBridgeState(ctx context.Context, platform string) (VoiceBridgeAuth, []BridgeSessionBinding, error) {
	return r.LoadVoiceBridgeStateWithOptions(ctx, platform, false)
}

// LoadVoiceBridgeStateWithOptions acquires runtime.lock to prevent single-use OAuth refresh token races,
// optionally forces an access-token refresh, and enumerates bound local sessions for the target platform.
func (r *Runtime) LoadVoiceBridgeStateWithOptions(
	ctx context.Context,
	platform string,
	forceRefresh bool,
) (VoiceBridgeAuth, []BridgeSessionBinding, error) {
	snap, err := r.LoadVoiceBridgeSnapshot(ctx, platform, forceRefresh)
	return snap.Auth, snap.Bindings, err
}

// LoadVoiceBridgeSnapshot authenticates and enumerates bound local sessions while
// recording routes that failed status lookup transiently so callers never mistake
// a network timeout for zero bound sessions.
func (r *Runtime) LoadVoiceBridgeSnapshot(
	ctx context.Context,
	platform string,
	forceRefresh bool,
) (VoiceBridgeStateSnapshot, error) {
	return r.loadVoiceBridgeSnapshot(ctx, platform, forceRefresh, true)
}

func (r *Runtime) loadVoiceBridgeSnapshot(
	ctx context.Context,
	platform string,
	forceRefresh bool,
	includeRoutes bool,
) (VoiceBridgeStateSnapshot, error) {
	dir, err := privateRouteDirectory()
	if err != nil {
		return VoiceBridgeStateSnapshot{}, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "runtime.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return VoiceBridgeStateSnapshot{}, err
	}
	defer lock.Close()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || waitForPoll(ctx, 25*time.Millisecond) != nil {
			return VoiceBridgeStateSnapshot{}, errors.New("profile lock temporarily unavailable")
		}
	}

	db, err := OpenRoutes(ctx)
	if err != nil {
		return VoiceBridgeStateSnapshot{}, err
	}
	defer db.Close()

	s := runtimeSession{Runtime: r, db: db}
	if err := s.load(ctx); err != nil {
		return VoiceBridgeStateSnapshot{}, err
	}
	if s.p.Token.GrantID == "" || s.p.Pending != nil || s.p.Token.Scope != runtimeScope {
		return VoiceBridgeStateSnapshot{}, ErrVoiceAuthRequired
	}
	if _, err := s.expireAndRecover(ctx); err != nil {
		return VoiceBridgeStateSnapshot{}, err
	}
	if forceRefresh {
		s.p.Expires = time.Time{}
	}
	authRes, err := s.refresh(ctx)
	if err != nil {
		return VoiceBridgeStateSnapshot{}, err
	}
	if authRes["outcome"] != "authorized" {
		if authRes["outcome"] == "access_revoked" {
			return VoiceBridgeStateSnapshot{}, ErrVoiceAuthRevoked
		}
		return VoiceBridgeStateSnapshot{}, ErrVoiceAuthRequired
	}
	if _, err := s.completeImport(ctx); err != nil {
		return VoiceBridgeStateSnapshot{}, err
	}

	snap := VoiceBridgeStateSnapshot{
		Auth: VoiceBridgeAuth{
			BearerToken: s.p.Token.AccessToken,
			PrivateKey:  s.p.Key,
			KeyID:       s.p.KeyID,
		},
	}
	if !includeRoutes {
		return snap, nil
	}

	normPlatform := normalizePlatformKey(platform)
	if normPlatform == "auto" {
		normPlatform = ""
	}
	localCandidates := ScanLocalConversations(normPlatform)
	projectDirByConv := make(map[string]string, len(localCandidates))
	platformByConv := make(map[string]string, len(localCandidates))
	for _, c := range localCandidates {
		convKey := strings.ToLower(c.ConversationID)
		if c.ProjectDir != "" {
			projectDirByConv[convKey] = c.ProjectDir
		}
		if c.Platform != "" {
			platformByConv[convKey] = c.Platform
		}
	}

	rows, err := db.QueryContext(ctx,
		`SELECT namespace, native, channel_key FROM conversations WHERE origin=? AND installation=? AND fingerprint=?`,
		s.origin, s.p.ID, s.fingerprint,
	)
	if err != nil {
		return snap, err
	}
	type localRoute struct {
		ns, native, contextKey, routePlatform string
	}
	var routes []localRoute
	for rows.Next() {
		var item localRoute
		if err := rows.Scan(&item.ns, &item.native, &item.contextKey); err != nil {
			rows.Close()
			return snap, err
		}
		var pair []string
		if json.Unmarshal([]byte(item.ns), &pair) == nil && len(pair) == 2 {
			item.routePlatform = normalizePlatformKey(pair[0])
			if normPlatform != "" && item.routePlatform != normPlatform {
				continue
			}
			if normPlatform == "" && item.routePlatform != "codex" && item.routePlatform != "claude" &&
				item.routePlatform != "terminal" && item.routePlatform != "portable" {
				continue
			}
		}
		routes = append(routes, item)
	}
	rows.Close()

	for _, rt := range routes {
		srcKey, err := s.source(rt.ns)
		if err != nil || srcKey == "" {
			continue
		}
		body, _ := json.Marshal(sessionRequest{
			sessionAddress: sessionAddress{SourceKey: srcKey, ContextKey: rt.contextKey},
			Action:         "status",
		})
		reply, err := s.postSessions(ctx, body)
		if err != nil {
			logRouteStatusError(rt.routePlatform, err)
			snap.UnresolvedRoutes = append(snap.UnresolvedRoutes, UnresolvedVoiceRoute{
				SourceKey:  srcKey,
				ContextKey: rt.contextKey,
				Platform:   rt.routePlatform,
			})
			continue
		}
		if reply.Outcome == "access_revoked" {
			_, _ = s.clearAccess("access_revoked")
			return VoiceBridgeStateSnapshot{}, ErrVoiceAuthRevoked
		}
		if reply.Outcome != "status" || reply.SessionID == "" {
			continue
		}
		convNorm := strings.ToLower(strings.TrimSpace(rt.native))
		resolvedPlat := rt.routePlatform
		if resolvedPlat == "" {
			resolvedPlat = platformByConv[convNorm]
		}
		snap.Bindings = append(snap.Bindings, BridgeSessionBinding{
			SessionID:      reply.SessionID,
			SourceKey:      srcKey,
			ContextKey:     rt.contextKey,
			ConversationID: rt.native,
			ProjectDir:     projectDirByConv[convNorm],
			Platform:       resolvedPlat,
			VoiceWakeCapable: resolvedPlat == "codex" || resolvedPlat == "claude" ||
				resolvedPlat == "terminal" || resolvedPlat == "portable",
		})
	}
	return snap, nil
}
