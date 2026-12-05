package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

const (
	deviceCodeGrantType = "urn:ietf:params:oauth:grant-type:device_code"
	defaultPollInterval = 5 * time.Second
	slowDownIncrement   = 5 * time.Second
)

var (
	ErrInvalidDeviceAuthorizationConfig   = errors.New("invalid OAuth device authorization configuration")
	ErrInvalidDeviceAuthorizationResponse = errors.New("invalid OAuth device authorization response")
	ErrDeviceAuthorizationDenied          = errors.New("OAuth device authorization denied")
	ErrDeviceAuthorizationExpired         = errors.New("OAuth device authorization expired")
	ErrDeviceAuthorizationAlreadyPolled   = errors.New("OAuth device authorization already polled")
	ErrDeviceTokenTemporarilyUnavailable  = errors.New("OAuth device token endpoint temporarily unavailable")
)

// DeviceAuthorizationConfig supplies the OAuth endpoints for a public client.
type DeviceAuthorizationConfig struct {
	AuthorizationEndpoint string
	TokenEndpoint         string
	ClientID              string
	Scope                 string
	// InstallationKeyFingerprint is the optional unpadded base64url SHA-256
	// fingerprint of the installation's DER-encoded public SPKI.
	InstallationKeyFingerprint string
	// PrepareTokenRequest may sign the token form. It is called again for
	// every attempt. The authorization endpoint still uses the standard form.
	PrepareTokenRequest func(context.Context, string, url.Values) (*http.Request, error)
}

// DeviceAuthorizationClient starts device authorizations using the given provider.
type DeviceAuthorizationClient struct {
	client *http.Client
	config DeviceAuthorizationConfig
}

// DevicePrompt contains the information an adapter may show to the user.
type DevicePrompt struct {
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	ExpiresAt               time.Time
}

// DeviceAuthorization holds one pending authorization and its polling schedule.
// It must not be copied.
type DeviceAuthorization struct {
	client     *DeviceAuthorizationClient
	prompt     DevicePrompt
	deviceCode string
	interval   time.Duration
	polled     atomic.Bool
}

// DeviceAccessToken describes a successful token exchange. A zero ExpiresIn
// means the provider omitted the lifetime. GrantID is a Nearic extension.
type DeviceAccessToken struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresIn    time.Duration
	Scope        string
	GrantID      string
}

func NewDeviceAuthorizationClient(config DeviceAuthorizationConfig, client *http.Client) (*DeviceAuthorizationClient, error) {
	if strings.TrimSpace(config.ClientID) == "" ||
		!validDeviceAuthorizationURI(config.AuthorizationEndpoint) ||
		!validDeviceAuthorizationURI(config.TokenEndpoint) {
		return nil, ErrInvalidDeviceAuthorizationConfig
	}
	if config.InstallationKeyFingerprint != "" {
		fingerprint, err := base64.RawURLEncoding.Strict().DecodeString(config.InstallationKeyFingerprint)
		if err != nil || len(fingerprint) != sha256.Size ||
			base64.RawURLEncoding.EncodeToString(fingerprint) != config.InstallationKeyFingerprint {
			return nil, ErrInvalidDeviceAuthorizationConfig
		}
	}
	return &DeviceAuthorizationClient{client: newConnectorHTTPClient(client), config: config}, nil
}

// Start obtains a user prompt and a pending authorization from the provider.
func (client *DeviceAuthorizationClient) Start(ctx context.Context) (*DeviceAuthorization, error) {
	if client == nil || client.client == nil {
		return nil, ErrInvalidDeviceAuthorizationConfig
	}
	params := url.Values{"client_id": {client.config.ClientID}}
	if client.config.Scope != "" {
		params.Set("scope", client.config.Scope)
	}
	if client.config.InstallationKeyFingerprint != "" {
		params.Set("installation_key_fingerprint", client.config.InstallationKeyFingerprint)
	}
	return client.start(ctx, params, nil)
}

func (client *DeviceAuthorizationClient) start(ctx context.Context, params url.Values, signed *http.Request) (*DeviceAuthorization, error) {
	var response struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int64  `json:"expires_in"`
		Interval                *int64 `json:"interval"`
		Error                   string `json:"error"`
	}
	var status int
	var err error
	if signed != nil {
		status, err = client.doForm(signed, &response, false)
	} else {
		status, err = client.postForm(ctx, client.config.AuthorizationEndpoint, params, &response)
	}
	if err != nil {
		return nil, fmt.Errorf("start OAuth device authorization: %w", err)
	}
	if status != http.StatusOK || response.Error != "" {
		return nil, fmt.Errorf("%w: device authorization endpoint HTTP %d", ErrInvalidDeviceAuthorizationResponse, status)
	}
	lifetime, validLifetime := positiveSeconds(response.ExpiresIn)
	if !validLifetime || strings.TrimSpace(response.DeviceCode) == "" ||
		strings.TrimSpace(response.UserCode) == "" || strings.ContainsAny(response.UserCode, "\r\n") ||
		!validDeviceAuthorizationURI(response.VerificationURI) ||
		(response.VerificationURIComplete != "" && !validDeviceAuthorizationURI(response.VerificationURIComplete)) {
		return nil, fmt.Errorf("%w: invalid device prompt", ErrInvalidDeviceAuthorizationResponse)
	}
	interval := defaultPollInterval
	if response.Interval != nil {
		var valid bool
		interval, valid = positiveSeconds(*response.Interval)
		if !valid {
			return nil, fmt.Errorf("%w: invalid polling interval", ErrInvalidDeviceAuthorizationResponse)
		}
	}
	return &DeviceAuthorization{
		client: client, deviceCode: response.DeviceCode, interval: interval,
		prompt: DevicePrompt{
			UserCode: response.UserCode, VerificationURI: response.VerificationURI,
			VerificationURIComplete: response.VerificationURIComplete, ExpiresAt: time.Now().Add(lifetime),
		},
	}, nil
}

func (authorization *DeviceAuthorization) Prompt() DevicePrompt {
	return authorization.prompt
}

// Wait runs the polling loop for one authorization and returns a token or
// the terminal error. Start creates a fresh authorization for a retry.
func (authorization *DeviceAuthorization) Wait(ctx context.Context) (DeviceAccessToken, error) {
	return authorization.wait(ctx, waitForPoll)
}

func (authorization *DeviceAuthorization) wait(
	ctx context.Context, wait func(context.Context, time.Duration) error,
) (DeviceAccessToken, error) {
	if authorization == nil || authorization.client == nil {
		return DeviceAccessToken{}, ErrInvalidDeviceAuthorizationConfig
	}
	if !authorization.polled.CompareAndSwap(false, true) {
		return DeviceAccessToken{}, ErrDeviceAuthorizationAlreadyPolled
	}
	ctx, cancel := context.WithDeadlineCause(ctx, authorization.prompt.ExpiresAt, ErrDeviceAuthorizationExpired)
	defer cancel()

	client := authorization.client
	params := url.Values{
		"grant_type":  {deviceCodeGrantType},
		"device_code": {authorization.deviceCode},
		"client_id":   {client.config.ClientID},
	}
	authorization.deviceCode = ""
	interval := authorization.interval
	for {
		if err := wait(ctx, interval); err != nil {
			return DeviceAccessToken{}, err
		}
		if cause := context.Cause(ctx); cause != nil {
			return DeviceAccessToken{}, cause
		}
		var response deviceTokenResponse
		status, err := client.postToken(ctx, params, &response)
		if cause := context.Cause(ctx); cause != nil {
			return DeviceAccessToken{}, cause
		}
		if err != nil {
			var timeout net.Error
			if (errors.As(err, &timeout) && timeout.Timeout()) || errors.Is(err, ErrDeviceTokenTemporarilyUnavailable) {
				interval = delayedPoll(interval, interval)
				continue
			}
			return DeviceAccessToken{}, fmt.Errorf("poll OAuth device authorization: %w", err)
		}
		if status == http.StatusOK && response.Error == "" {
			return client.parseToken(response)
		}
		if status >= 400 && status < 500 {
			switch response.Error {
			case "authorization_pending":
				continue
			case "slow_down":
				interval = delayedPoll(interval, slowDownIncrement)
				continue
			case "access_denied", "invalid_grant":
				return DeviceAccessToken{}, ErrDeviceAuthorizationDenied
			case "expired_token":
				return DeviceAccessToken{}, ErrDeviceAuthorizationExpired
			}
		}
		return DeviceAccessToken{}, fmt.Errorf("%w: token endpoint HTTP %d", ErrInvalidDeviceAuthorizationResponse, status)
	}
}

type deviceTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    *int64 `json:"expires_in"`
	Scope        string `json:"scope"`
	GrantID      string `json:"grantId"`
	Error        string `json:"error"`
}

func (response deviceTokenResponse) token(requestedScope string) (DeviceAccessToken, error) {
	if strings.TrimSpace(response.AccessToken) == "" || strings.TrimSpace(response.TokenType) == "" {
		return DeviceAccessToken{}, fmt.Errorf("%w: incomplete access token", ErrInvalidDeviceAuthorizationResponse)
	}
	token := DeviceAccessToken{
		AccessToken: response.AccessToken, RefreshToken: response.RefreshToken, TokenType: response.TokenType, GrantID: response.GrantID,
		Scope: response.Scope,
	}
	if token.Scope == "" {
		token.Scope = requestedScope
	}
	if response.ExpiresIn != nil {
		var valid bool
		token.ExpiresIn, valid = positiveSeconds(*response.ExpiresIn)
		if !valid {
			return DeviceAccessToken{}, fmt.Errorf("%w: invalid token lifetime", ErrInvalidDeviceAuthorizationResponse)
		}
	}
	return token, nil
}

// Refresh performs one key-bound refresh exchange. The caller persists the
// retry identity and controls further attempts with the same request factory.
func (client *DeviceAuthorizationClient) Refresh(ctx context.Context, secret string) (DeviceAccessToken, error) {
	if client == nil || client.config.PrepareTokenRequest == nil || strings.TrimSpace(secret) == "" {
		return DeviceAccessToken{}, ErrInvalidDeviceAuthorizationConfig
	}
	var response deviceTokenResponse
	status, err := client.postToken(ctx, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {client.config.ClientID}, "refresh_token": {secret},
	}, &response)
	if err != nil {
		return DeviceAccessToken{}, err
	}
	if status == http.StatusOK && response.Error == "" {
		return client.parseToken(response)
	}
	if status == http.StatusBadRequest && response.Error == "invalid_grant" {
		return DeviceAccessToken{}, ErrDeviceAuthorizationDenied
	}
	return DeviceAccessToken{}, fmt.Errorf("%w: token endpoint HTTP %d", ErrInvalidDeviceAuthorizationResponse, status)
}

func (client *DeviceAuthorizationClient) parseToken(response deviceTokenResponse) (DeviceAccessToken, error) {
	if client.config.PrepareTokenRequest != nil && response.Scope == "" {
		return DeviceAccessToken{}, fmt.Errorf("%w: missing token scope", ErrInvalidDeviceAuthorizationResponse)
	}
	return response.token(client.config.Scope)
}

func (client *DeviceAuthorizationClient) postToken(ctx context.Context, values url.Values, response any) (int, error) {
	if client.config.PrepareTokenRequest == nil {
		return client.postForm(ctx, client.config.TokenEndpoint, values, response)
	}
	req, err := client.config.PrepareTokenRequest(ctx, client.config.TokenEndpoint, values)
	if err != nil {
		return 0, err
	}
	status, err := client.doForm(req, response, true)
	var transport *url.Error
	if errors.As(err, &transport) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return 0, ErrDeviceTokenTemporarilyUnavailable
	}
	return status, err
}

func (client *DeviceAuthorizationClient) postForm(
	ctx context.Context, endpoint string, values url.Values, result any,
) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return client.doForm(request, result, false)
}

func (client *DeviceAuthorizationClient) doForm(request *http.Request, result any, retryServerErrors bool) (int, error) {
	request.Header.Set("Accept", "application/json")
	response, err := client.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()

	if retryServerErrors && response.StatusCode >= 500 {
		return 0, ErrDeviceTokenTemporarilyUnavailable
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return 0, fmt.Errorf("%w: redirect", ErrInvalidDeviceAuthorizationResponse)
	}
	body, err := readConnectorResponse(response.Body)
	if errors.Is(err, errConnectorResponseTooLarge) {
		return 0, fmt.Errorf("%w: response too large", ErrInvalidDeviceAuthorizationResponse)
	}
	if err != nil {
		return 0, err
	}
	if err := json.Unmarshal(body, result); err != nil {
		return 0, fmt.Errorf("%w: invalid JSON payload", ErrInvalidDeviceAuthorizationResponse)
	}
	return response.StatusCode, nil
}

func validDeviceAuthorizationURI(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && validHTTPSURL(parsed)
}

func positiveSeconds(seconds int64) (time.Duration, bool) {
	if seconds <= 0 || seconds > int64(math.MaxInt64)/int64(time.Second) {
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}

func delayedPoll(interval, increment time.Duration) time.Duration {
	if interval > time.Duration(math.MaxInt64)-increment {
		return time.Duration(math.MaxInt64)
	}
	return interval + increment
}

func waitForPoll(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return nil
	}
}
