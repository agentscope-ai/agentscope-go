package credential

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OAuth support for the credential package: RFC 8628 device authorization
// flow, RFC 6749 refresh-token grant, and a Credential implementation whose
// API key is a refreshable access token.
//
// Endpoint contract (documented, not live-verified):
//   - Device authorization: POST form (client_id, scope) to
//     DeviceAuthorizationURL; JSON response {device_code, user_code,
//     verification_uri, verification_uri_complete, expires_in, interval}.
//   - Token: POST form to TokenURL. Device grant uses
//     grant_type=urn:ietf:params:oauth:grant-type:device_code with device_code
//     and client_id; refresh uses grant_type=refresh_token with refresh_token
//     and client_id. JSON response {access_token, token_type, expires_in,
//     refresh_token, scope}; errors use {error, error_description} where error
//     may be authorization_pending, slow_down, expired_token or access_denied.
//
// Live OAuth providers have NOT been exercised; tests use httptest-mocked
// token endpoints only. Refresh tokens can be persisted through
// storage.CredentialRecord.Data via OAuthToken.MapData / OAuthTokenFromData,
// or through a SecureStore via SaveOAuthToken / LoadOAuthToken.

// Sentinel errors for device-flow terminal states.
var (
	ErrAccessDenied      = errors.New("credential: user denied the authorization request")
	ErrDeviceCodeExpired = errors.New("credential: device code expired")
)

const (
	deviceCodeGrantType   = "urn:ietf:params:oauth:grant-type:device_code"
	defaultPollInterval   = 5 * time.Second
	defaultSlowDownStep   = 5 * time.Second
	defaultDeviceLifetime = 10 * time.Minute
)

// OAuthConfig configures an OAuth client for one provider.
type OAuthConfig struct {
	Provider               string   // credential provider name, e.g. "openai"
	ClientID               string   // OAuth client identifier
	DeviceAuthorizationURL string   // RFC 8628 device authorization endpoint
	TokenURL               string   // token endpoint (device + refresh grants)
	Scopes                 []string // requested scopes
	BaseURL                string   // model API base URL for the resulting credential
	HTTPClient             *http.Client
}

// DeviceAuthorization is the RFC 8628 device authorization response.
type DeviceAuthorization struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	ExpiresIn               int    `json:"expires_in"` // seconds; <= 0 uses 10 minutes
	Interval                int    `json:"interval"`   // poll interval seconds; <= 0 uses 5s
}

// OAuthToken is an access/refresh token pair. A zero Expiry means the token
// has no known expiry.
type OAuthToken struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	Expiry       time.Time `json:"expiry,omitempty"`
}

// OAuthError is an RFC 6749 token-endpoint error response.
type OAuthError struct {
	Code        string
	Description string
}

func (e *OAuthError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("credential: oauth error %s: %s", e.Code, e.Description)
	}
	return fmt.Sprintf("credential: oauth error %s", e.Code)
}

// OAuthClient talks to a provider's device-authorization and token endpoints.
// It is safe for concurrent use.
type OAuthClient struct {
	cfg    OAuthConfig
	client *http.Client

	pollFloor    time.Duration
	slowDownStep time.Duration
}

// NewOAuthClient validates cfg and creates an OAuth client.
func NewOAuthClient(cfg *OAuthConfig) (*OAuthClient, error) {
	if cfg.Provider == "" {
		return nil, fmt.Errorf("credential: oauth provider is required")
	}
	if cfg.ClientID == "" {
		return nil, fmt.Errorf("credential: oauth client ID is required")
	}
	if cfg.TokenURL == "" {
		return nil, fmt.Errorf("credential: oauth token URL is required")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &OAuthClient{
		cfg:          *cfg,
		client:       client,
		pollFloor:    defaultPollInterval,
		slowDownStep: defaultSlowDownStep,
	}, nil
}

// RequestDeviceAuthorization starts the device flow. The caller shows
// UserCode and VerificationURI to the user, then calls PollDeviceToken.
func (c *OAuthClient) RequestDeviceAuthorization(ctx context.Context) (*DeviceAuthorization, error) {
	if c.cfg.DeviceAuthorizationURL == "" {
		return nil, fmt.Errorf("credential: device authorization URL is not configured")
	}
	form := url.Values{"client_id": {c.cfg.ClientID}}
	if len(c.cfg.Scopes) > 0 {
		form.Set("scope", strings.Join(c.cfg.Scopes, " "))
	}
	var auth DeviceAuthorization
	if err := c.postForm(ctx, c.cfg.DeviceAuthorizationURL, form, &auth); err != nil {
		return nil, err
	}
	if auth.DeviceCode == "" {
		return nil, fmt.Errorf("credential: device authorization response missing device_code")
	}
	return &auth, nil
}

// PollDeviceToken polls the token endpoint until the user authorizes, the
// device code expires, the user denies, or ctx is canceled. It honors the
// server poll interval and slow_down responses.
func (c *OAuthClient) PollDeviceToken(ctx context.Context, auth *DeviceAuthorization) (*OAuthToken, error) {
	if auth == nil || auth.DeviceCode == "" {
		return nil, fmt.Errorf("credential: device authorization is required")
	}
	interval := time.Duration(auth.Interval) * time.Second
	if interval <= 0 {
		interval = c.pollFloor
	}
	lifetime := time.Duration(auth.ExpiresIn) * time.Second
	if lifetime <= 0 {
		lifetime = defaultDeviceLifetime
	}
	deadline := time.Now().Add(lifetime)

	form := url.Values{
		"grant_type":  {deviceCodeGrantType},
		"device_code": {auth.DeviceCode},
		"client_id":   {c.cfg.ClientID},
	}
	for {
		if time.Now().After(deadline) {
			return nil, ErrDeviceCodeExpired
		}
		var wire oauthTokenResponse
		err := c.postForm(ctx, c.cfg.TokenURL, form, &wire)
		if err == nil {
			if wire.AccessToken == "" {
				return nil, fmt.Errorf("credential: token response missing access_token")
			}
			token := wire.token()
			return &token, nil
		}
		var oauthErr *OAuthError
		if !errors.As(err, &oauthErr) {
			return nil, err
		}
		switch oauthErr.Code {
		case "authorization_pending":
		case "slow_down":
			interval += c.slowDownStep
		case "expired_token":
			return nil, fmt.Errorf("%w: %s", ErrDeviceCodeExpired, oauthErr.Description)
		case "access_denied":
			return nil, fmt.Errorf("%w: %s", ErrAccessDenied, oauthErr.Description)
		default:
			return nil, err
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// Refresh exchanges a refresh token for a new access token. If the server
// does not rotate the refresh token, the previous one is kept.
func (c *OAuthClient) Refresh(ctx context.Context, refreshToken string) (*OAuthToken, error) {
	if refreshToken == "" {
		return nil, fmt.Errorf("credential: refresh token is required")
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {c.cfg.ClientID},
	}
	var wire oauthTokenResponse
	if err := c.postForm(ctx, c.cfg.TokenURL, form, &wire); err != nil {
		return nil, err
	}
	if wire.AccessToken == "" {
		return nil, fmt.Errorf("credential: token response missing access_token")
	}
	token := wire.token()
	if token.RefreshToken == "" {
		token.RefreshToken = refreshToken
	}
	return &token, nil
}

func (c *OAuthClient) postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("credential: new oauth request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("credential: oauth request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("credential: read oauth response: %w", err)
	}

	var errPayload struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &errPayload)
	if errPayload.Error != "" {
		return &OAuthError{Code: errPayload.Error, Description: errPayload.Description}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("credential: oauth endpoint status %d: %s", resp.StatusCode, truncateOAuthBody(body))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("credential: decode oauth response: %w", err)
	}
	return nil
}

func truncateOAuthBody(body []byte) string {
	const limit = 256
	if len(body) > limit {
		return string(body[:limit]) + "..."
	}
	return string(body)
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	ExpiresIn    int    `json:"expires_in"`
}

func (r oauthTokenResponse) token() OAuthToken {
	token := OAuthToken{
		AccessToken:  r.AccessToken,
		RefreshToken: r.RefreshToken,
		TokenType:    r.TokenType,
		Scope:        r.Scope,
	}
	if r.ExpiresIn > 0 {
		token.Expiry = time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)
	}
	return token
}

// OAuthCredential is a Credential whose API key is an OAuth access token.
// APIKey returns the currently held token without network access; call
// EnsureFresh before use to refresh an expired token. All methods are safe
// for concurrent use; concurrent EnsureFresh calls perform a single refresh.
type OAuthCredential struct {
	provider string
	baseURL  string
	client   *OAuthClient

	mu    sync.Mutex
	token OAuthToken
}

// NewOAuthCredential wraps an initial token as a Credential.
func NewOAuthCredential(client *OAuthClient, token *OAuthToken) (*OAuthCredential, error) {
	if client == nil {
		return nil, fmt.Errorf("credential: oauth client is required")
	}
	if token.AccessToken == "" {
		return nil, fmt.Errorf("credential: access token is required")
	}
	return &OAuthCredential{
		provider: client.cfg.Provider,
		baseURL:  client.cfg.BaseURL,
		client:   client,
		token:    *token,
	}, nil
}

func (c *OAuthCredential) Provider() string { return c.provider }

func (c *OAuthCredential) APIKey() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token.AccessToken
}

func (c *OAuthCredential) BaseURL() string { return c.baseURL }

// Token returns a snapshot of the currently held token.
func (c *OAuthCredential) Token() OAuthToken {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

// EnsureFresh refreshes the access token when it expires within skew. A zero
// Expiry is treated as unknown and never triggers a refresh.
func (c *OAuthCredential) EnsureFresh(ctx context.Context, skew time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token.Expiry.IsZero() || time.Now().Add(skew).Before(c.token.Expiry) {
		return nil
	}
	if c.token.RefreshToken == "" {
		return fmt.Errorf("credential: access token expired and no refresh token is available")
	}
	token, err := c.client.Refresh(ctx, c.token.RefreshToken)
	if err != nil {
		return err
	}
	c.token = *token
	return nil
}

// MapData converts the token to a string map suitable for
// storage.CredentialRecord.Data.
func (t *OAuthToken) MapData() map[string]string {
	data := map[string]string{"access_token": t.AccessToken}
	if t.RefreshToken != "" {
		data["refresh_token"] = t.RefreshToken
	}
	if t.TokenType != "" {
		data["token_type"] = t.TokenType
	}
	if t.Scope != "" {
		data["scope"] = t.Scope
	}
	if !t.Expiry.IsZero() {
		data["expiry"] = t.Expiry.UTC().Format(time.RFC3339)
	}
	return data
}

// OAuthTokenFromData restores a token from a string map such as
// storage.CredentialRecord.Data.
func OAuthTokenFromData(data map[string]string) (OAuthToken, error) {
	token := OAuthToken{
		AccessToken:  data["access_token"],
		RefreshToken: data["refresh_token"],
		TokenType:    data["token_type"],
		Scope:        data["scope"],
	}
	if token.AccessToken == "" {
		return OAuthToken{}, fmt.Errorf("credential: token data missing access_token")
	}
	if raw := data["expiry"]; raw != "" {
		expiry, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return OAuthToken{}, fmt.Errorf("credential: invalid token expiry %q: %w", raw, err)
		}
		token.Expiry = expiry
	}
	return token, nil
}
