//go:build linux || darwin

package codex

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

const keyName = "signer.pem"

var (
	opaqueID        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	route           = regexp.MustCompile(`^(/[A-Za-z0-9_~.-]+)+$`)
	bearerToken     = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
	userCode        = regexp.MustCompile(`^[A-Za-z0-9 -]{1,32}$`)
	errInstallation = errors.New("installation unavailable or unsafe")
)

type installationConfig struct {
	CodexExecutable  string `json:"codexExecutable"`
	Origin           string `json:"origin"`
	DeviceCodePath   string `json:"deviceCodePath"`
	TokenPath        string `json:"tokenPath"`
	RegistrationPath string `json:"registrationPath"`
	OperationPath    string `json:"operationPath"`
	OwnerIntentPath  string `json:"ownerIntentPath"`
	ClientID         string `json:"clientId"`
	Scope            string `json:"scope"`
	InstallationID   string `json:"installationId"`
	KeyID            string `json:"keyId"`

	ChannelHostExecutable string      `json:"channelHostExecutable,omitempty"`
	AgentHosts            []agentHost `json:"agentHosts,omitempty"`
}

type installation struct {
	installationConfig
	dir string
}

func openInstallation(dir string) (*installation, error) {
	dir, err := canonicalPath(dir)
	if err != nil {
		return nil, errInstallation
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() || !private(info, 0700) {
		return nil, errInstallation
	}
	inst := &installation{dir: dir}
	if err := inst.readJSON("installation.json", &inst.installationConfig); err != nil {
		return nil, errInstallation
	}
	if err := inst.validate(); err != nil {
		return nil, err
	}
	return inst, nil
}

func (inst *installation) validate() error {
	origin, err := url.Parse(inst.Origin)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || inst.Origin != "https://"+origin.Host ||
		!opaqueID.MatchString(inst.InstallationID) || !opaqueID.MatchString(inst.KeyID) ||
		!opaqueID.MatchString(inst.ClientID) || strings.TrimSpace(inst.Scope) == "" {
		return errInstallation
	}
	for _, path := range []string{inst.DeviceCodePath, inst.TokenPath, inst.RegistrationPath, inst.OperationPath,
		strings.ReplaceAll(inst.OwnerIntentPath, "{intentId}", "id")} {
		if !route.MatchString(path) || filepath.Clean(path) != path {
			return errInstallation
		}
	}
	if strings.Count(inst.OwnerIntentPath, "{intentId}") != 1 ||
		(inst.OwnerIntentPath != "/{intentId}" && !strings.Contains(inst.OwnerIntentPath, "/{intentId}")) {
		return errInstallation
	}
	return nil
}

func canonicalPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func private(info os.FileInfo, permissions os.FileMode) bool {
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && owner.Uid == uint32(os.Geteuid()) && info.Mode().Perm() == permissions
}

func (inst *installation) readFile(name string) ([]byte, error) {
	info, err := os.Lstat(filepath.Join(inst.dir, name))
	if err != nil {
		return nil, err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !private(info, 0600) || !ok || owner.Nlink != 1 || info.Size() > 64<<10 {
		return nil, errInstallation
	}
	return os.ReadFile(filepath.Join(inst.dir, name))
}

func (inst *installation) readJSON(name string, output any) error {
	data, err := inst.readFile(name)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil {
		return errInstallation
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errInstallation
	}
	return nil
}

func (inst *installation) writeJSON(name string, value any) error {
	temp, err := os.CreateTemp(inst.dir, ".nearic-")
	if err != nil {
		return errInstallation
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if err := json.NewEncoder(temp).Encode(value); err != nil {
		return errInstallation
	}
	if err := temp.Sync(); err != nil {
		return errInstallation
	}
	if err := temp.Close(); err != nil {
		return errInstallation
	}
	if err := os.Rename(temp.Name(), filepath.Join(inst.dir, name)); err != nil {
		return errInstallation
	}
	return nil
}

func (inst *installation) lock() (func(), error) {
	file, err := os.OpenFile(filepath.Join(inst.dir, ".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, errInstallation
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, errors.New("installation busy")
	}
	return func() { file.Close() }, nil
}

func (inst *installation) identity() (ed25519.PrivateKey, []byte, string, error) {
	data, err := inst.readFile(keyName)
	if err != nil {
		return nil, nil, "", errInstallation
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, nil, "", errInstallation
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, nil, "", errInstallation
	}
	spki, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return nil, nil, "", errInstallation
	}
	fingerprint := sha256.Sum256(spki)
	return key, spki, base64.RawURLEncoding.EncodeToString(fingerprint[:]), nil
}

func (inst *installation) httpClient() (*http.Client, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	// An operator may provide a CA for the configured Nearic origin.
	if ca, err := inst.readFile("ca.pem"); err == nil {
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(ca) {
			return nil, errInstallation
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errInstallation
	}
	return &http.Client{
		Transport:     &http.Transport{TLSClientConfig: tlsConfig, DisableKeepAlives: true},
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

type grant struct {
	ID             string    `json:"grantId"`
	Token          string    `json:"accessToken"`
	Fingerprint    string    `json:"fingerprint"`
	Origin         string    `json:"origin"`
	InstallationID string    `json:"installationId"`
	KeyID          string    `json:"keyId"`
	ExpiresAt      time.Time `json:"expiresAt"`
}

func (inst *installation) loadGrant(fingerprint string) (grant, bool) {
	var access grant
	err := inst.readJSON("grant.json", &access)
	return access, err == nil && access.Fingerprint == fingerprint &&
		access.Origin == inst.Origin && access.InstallationID == inst.InstallationID && access.KeyID == inst.KeyID &&
		opaqueID.MatchString(access.ID) && bearerToken.MatchString(access.Token) && time.Now().Before(access.ExpiresAt)
}

func (inst *installation) login(ctx context.Context, out io.Writer) error {
	unlock, err := inst.lock()
	if err != nil {
		return err
	}
	defer unlock()
	key, _, fingerprint, err := inst.identity()
	if err != nil {
		return err
	}
	httpClient, err := inst.httpClient()
	if err != nil {
		return err
	}
	auth, err := core.NewDeviceAuthorizationClient(core.DeviceAuthorizationConfig{
		AuthorizationEndpoint: inst.Origin + inst.DeviceCodePath, TokenEndpoint: inst.Origin + inst.TokenPath,
		ClientID: inst.ClientID, Scope: inst.Scope, InstallationKeyFingerprint: fingerprint,
	}, httpClient)
	if err != nil {
		return errors.New("invalid Nearic OAuth configuration")
	}
	access, err := inst.authorize(ctx, out, auth)
	if err != nil {
		return err
	}
	if access.TokenType != "Bearer" || !opaqueID.MatchString(access.GrantID) || !bearerToken.MatchString(access.AccessToken) ||
		access.ExpiresIn <= 0 || !sameScopes(inst.Scope, access.Scope) {
		return errors.New("invalid Nearic grant")
	}
	newGrant := grant{ID: access.GrantID, Token: access.AccessToken, Fingerprint: fingerprint,
		Origin: inst.Origin, InstallationID: inst.InstallationID, KeyID: inst.KeyID, ExpiresAt: time.Now().Add(access.ExpiresIn)}
	if err := inst.register(ctx, httpClient, key, newGrant); err != nil {
		return err
	}
	if err := inst.writeJSON("grant.json", newGrant); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "Подключение Nearic авторизовано.")
	return err
}

func (inst *installation) authorize(ctx context.Context, out io.Writer, auth *core.DeviceAuthorizationClient) (core.DeviceAccessToken, error) {
	started, err := auth.Start(ctx)
	if err != nil {
		return core.DeviceAccessToken{}, errors.New("could not begin Nearic device authorization")
	}
	prompt := started.Prompt()
	if !userCode.MatchString(prompt.UserCode) || !atOrigin(prompt.VerificationURI, inst.Origin) ||
		(prompt.VerificationURIComplete != "" && !atOrigin(prompt.VerificationURIComplete, inst.Origin)) {
		return core.DeviceAccessToken{}, errors.New("Nearic OAuth verification origin mismatch")
	}
	if prompt.VerificationURIComplete != "" {
		fmt.Fprintf(out, "Откройте на другом компьютере %s (код подтверждения %s)\n",
			prompt.VerificationURIComplete, prompt.UserCode)
	} else {
		fmt.Fprintf(out, "Откройте на другом компьютере %s и введите код %s\n", prompt.VerificationURI, prompt.UserCode)
	}
	access, err := started.Wait(ctx)
	switch {
	case errors.Is(err, core.ErrDeviceAuthorizationDenied):
		return core.DeviceAccessToken{}, errors.New("access_denied")
	case errors.Is(err, core.ErrDeviceAuthorizationExpired):
		return core.DeviceAccessToken{}, errors.New("expired_token")
	case ctx.Err() != nil:
		return core.DeviceAccessToken{}, ctx.Err()
	case err != nil:
		return core.DeviceAccessToken{}, errors.New("Nearic OAuth token exchange failed")
	}
	return access, nil
}

// OwnerLogin uses the installation's device authorization flow independently
// of which agent hosts have been enrolled on this machine.
func OwnerLogin(ctx context.Context, out io.Writer, directory string) error {
	inst, err := openInstallation(directory)
	if err != nil {
		return err
	}
	return inst.login(ctx, out)
}

func sameScopes(expected, granted string) bool {
	required := map[string]bool{}
	for _, scope := range strings.Fields(expected) {
		required[scope] = true
	}
	for _, scope := range strings.Fields(granted) {
		if !required[scope] {
			return false
		}
		delete(required, scope)
	}
	return len(required) == 0
}

func atOrigin(value, origin string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.User == nil && parsed.Fragment == "" && parsed.Scheme+"://"+parsed.Host == origin
}

func (inst *installation) register(ctx context.Context, client *http.Client, key ed25519.PrivateKey, access grant) error {
	var reply struct{ Outcome, GrantID, InstallationID, KeyID string }
	body, err := json.Marshal(map[string]string{"installationId": inst.InstallationID, "keyId": inst.KeyID, "keyFingerprint": access.Fingerprint})
	if err != nil {
		return err
	}
	request, err := inst.signed(ctx, inst.RegistrationPath, body, key, access.Token)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return errors.New("could not register Nearic installation")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&reply) != nil ||
		reply.Outcome != "ok" || reply.GrantID != access.ID || reply.InstallationID != inst.InstallationID || reply.KeyID != inst.KeyID {
		return errors.New("Nearic installation registration refused")
	}
	return nil
}

func (inst *installation) signed(ctx context.Context, path string, body []byte, key ed25519.PrivateKey, token string) (*http.Request, error) {
	return inst.sign(ctx, inst.Origin+path, "application/json", body, key, token)
}

func (inst *installation) sign(ctx context.Context, endpoint, contentType string, body []byte, key ed25519.PrivateKey, token string) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errInstallation
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(body)
	contentDigest := "sha-256=:" + base64.StdEncoding.EncodeToString(digest[:]) + ":"
	auth := "Bearer " + token
	now := time.Now().Unix()
	params := fmt.Sprintf(`("@method" "@target-uri" "content-digest" "content-type" "authorization");created=%d;expires=%d;nonce="%s";keyid="%s";tag="nearic-context-v1"`,
		now, now+60, base64.RawURLEncoding.EncodeToString(nonce[:]), inst.KeyID)
	base := fmt.Sprintf("\"@method\": POST\n\"@target-uri\": %s\n\"content-digest\": %s\n\"content-type\": %s\n\"authorization\": %s\n\"@signature-params\": %s",
		request.URL.String(), contentDigest, contentType, auth, params)
	request.Header.Set("Authorization", auth)
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Content-Digest", contentDigest)
	request.Header.Set("Signature-Input", "sig1="+params)
	request.Header.Set("Signature", "sig1=:"+base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte(base)))+":")
	return request, nil
}
