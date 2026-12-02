//go:build linux || darwin

package codex

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

const (
	pingScope       = "nearic:channel:ping"
	pingGrantFile   = "ping-grant.json"
	refreshDeadline = 10 * time.Second
	refreshMargin   = time.Minute
)

type pingGrant struct {
	grant
	RefreshToken string `json:"refreshToken"`
	RotationID   string `json:"rotationId,omitempty"`
}

func PingLogin(ctx context.Context, out io.Writer, directory string) error {
	inst, err := openInstallation(directory)
	if err != nil {
		return err
	}
	return inst.pingLogin(ctx, out)
}

func (inst *installation) pingLogin(ctx context.Context, out io.Writer) error {
	unlockLogin, err := inst.lock()
	if err != nil {
		return err
	}
	defer unlockLogin()
	key, _, fingerprint, err := inst.identity()
	if err != nil {
		return err
	}
	client, err := inst.httpClient()
	if err != nil {
		return err
	}
	auth, err := inst.pingAuthorization(client, key, fingerprint, core.NewOperationID())
	if err != nil {
		return err
	}
	token, err := inst.authorize(ctx, out, auth)
	if err != nil {
		return err
	}
	access, err := inst.newPingGrant(token, fingerprint)
	if err != nil {
		return err
	}
	lockCtx, cancel := context.WithTimeout(ctx, refreshDeadline)
	defer cancel()
	unlock, err := inst.lockPingGrant(lockCtx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := inst.writePingGrant(access); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "Пинг Nearic доступен из всех разговоров этой установки.")
	return err
}

func (inst *installation) pingAuthorization(client *http.Client, key ed25519.PrivateKey, fingerprint, requestID string) (*core.DeviceAuthorizationClient, error) {
	return core.NewDeviceAuthorizationClient(core.DeviceAuthorizationConfig{
		AuthorizationEndpoint: inst.Origin + inst.DeviceCodePath, TokenEndpoint: inst.Origin + inst.TokenPath,
		ClientID: inst.ClientID, Scope: pingScope, InstallationKeyFingerprint: fingerprint,
		PrepareTokenRequest: func(ctx context.Context, endpoint string, params url.Values) (*http.Request, error) {
			secret := params.Get("refresh_token")
			if secret == "" {
				secret = params.Get("device_code")
			}
			if !bearerToken.MatchString(secret) {
				return nil, core.ErrInvalidDeviceAuthorizationResponse
			}
			params.Set("request_id", requestID)
			return inst.sign(ctx, endpoint, "application/x-www-form-urlencoded", []byte(params.Encode()), key, secret)
		},
	}, client)
}

func (inst *installation) newPingGrant(token core.DeviceAccessToken, fingerprint string) (pingGrant, error) {
	if token.TokenType != "Bearer" || token.Scope != pingScope || !opaqueID.MatchString(token.GrantID) ||
		!bearerToken.MatchString(token.AccessToken) || !bearerToken.MatchString(token.RefreshToken) ||
		token.AccessToken == token.RefreshToken || token.ExpiresIn <= 0 {
		return pingGrant{}, core.ErrInvalidDeviceAuthorizationResponse
	}
	return pingGrant{
		grant: grant{ID: token.GrantID, Token: token.AccessToken, Fingerprint: fingerprint,
			Origin: inst.Origin, InstallationID: inst.InstallationID, KeyID: inst.KeyID, ExpiresAt: time.Now().Add(token.ExpiresIn)},
		RefreshToken: token.RefreshToken,
	}, nil
}

func (inst *installation) loadPingGrant(fingerprint string) (pingGrant, error) {
	var access pingGrant
	if err := inst.readJSON(pingGrantFile, &access); err != nil {
		return pingGrant{}, err
	}
	if access.Fingerprint != fingerprint || access.Origin != inst.Origin ||
		access.InstallationID != inst.InstallationID || access.KeyID != inst.KeyID ||
		!opaqueID.MatchString(access.ID) || !bearerToken.MatchString(access.Token) ||
		!bearerToken.MatchString(access.RefreshToken) || access.ExpiresAt.IsZero() ||
		(access.RotationID != "" && !opaqueID.MatchString(access.RotationID)) {
		return pingGrant{}, errInstallation
	}
	return access, nil
}

// Keep request identity on disk before contacting the service. If a process
// exits mid-exchange, another conversation can safely resume the same rotation.
func (inst *installation) writePingGrant(access pingGrant) error {
	if err := inst.writeJSON(pingGrantFile, access); err != nil {
		return err
	}
	dir, err := os.Open(inst.dir)
	if err != nil {
		return errInstallation
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return errInstallation
	}
	return nil
}

func (inst *installation) lockPingGrant(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(inst.dir, ".ping-lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, errInstallation
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { file.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			file.Close()
			return nil, errInstallation
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (access pingGrant) ready() bool {
	return access.RotationID == "" && time.Until(access.ExpiresAt) > refreshMargin
}

func (inst *installation) pingAccess(ctx context.Context, client *http.Client, key ed25519.PrivateKey, fingerprint string) (grant, error) {
	access, err := inst.loadPingGrant(fingerprint)
	if err != nil || access.ready() {
		return access.grant, err
	}
	ctx, cancel := context.WithTimeout(ctx, refreshDeadline)
	defer cancel()
	unlock, err := inst.lockPingGrant(ctx)
	if err != nil {
		return grant{}, err
	}
	defer unlock()

	// Another process may already have saved the rotated grant while we waited.
	access, err = inst.loadPingGrant(fingerprint)
	if errors.Is(err, os.ErrNotExist) {
		return grant{}, errInstallation
	}
	if err != nil || access.ready() {
		return access.grant, err
	}
	if access.RotationID == "" {
		access.RotationID = core.NewOperationID()
		if err := inst.writePingGrant(access); err != nil {
			return grant{}, err
		}
	}
	auth, err := inst.pingAuthorization(client, key, fingerprint, access.RotationID)
	if err != nil {
		return grant{}, err
	}
	token, err := auth.Refresh(ctx, access.RefreshToken)
	if errors.Is(err, core.ErrDeviceTokenTemporarilyUnavailable) && ctx.Err() == nil {
		token, err = auth.Refresh(ctx, access.RefreshToken)
	}
	if err != nil {
		if ctx.Err() != nil {
			return grant{}, ctx.Err()
		}
		return grant{}, err
	}
	next, err := inst.newPingGrant(token, fingerprint)
	if err != nil || next.ID != access.ID || next.RefreshToken == access.RefreshToken {
		return grant{}, core.ErrInvalidDeviceAuthorizationResponse
	}
	if err := inst.writePingGrant(next); err != nil {
		return grant{}, err
	}
	return next.grant, nil
}
