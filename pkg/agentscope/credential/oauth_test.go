package credential

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newFastOAuthClient(t *testing.T, cfg *OAuthConfig) *OAuthClient {
	t.Helper()
	client, err := NewOAuthClient(cfg)
	if err != nil {
		t.Fatalf("NewOAuthClient: %v", err)
	}
	client.pollFloor = time.Millisecond
	client.slowDownStep = time.Millisecond
	return client
}

func TestNewOAuthClientValidation(t *testing.T) {
	if _, err := NewOAuthClient(&OAuthConfig{ClientID: "c", TokenURL: "u"}); err == nil {
		t.Error("expected error for missing provider")
	}
	if _, err := NewOAuthClient(&OAuthConfig{Provider: "p", TokenURL: "u"}); err == nil {
		t.Error("expected error for missing client ID")
	}
	if _, err := NewOAuthClient(&OAuthConfig{Provider: "p", ClientID: "c"}); err == nil {
		t.Error("expected error for missing token URL")
	}
	client := newFastOAuthClient(t, &OAuthConfig{Provider: "p", ClientID: "c", TokenURL: "http://127.0.0.1:0"})
	if _, err := client.RequestDeviceAuthorization(context.Background()); err == nil {
		t.Error("expected error when device authorization URL is unset")
	}
}

func TestOAuthDeviceFlowSuccess(t *testing.T) {
	deviceServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if r.PostFormValue("client_id") != "cid" || r.PostFormValue("scope") != "model.read model.write" {
			t.Errorf("device form = %v", r.PostForm)
		}
		_, _ = w.Write([]byte(`{
			"device_code": "dc-1", "user_code": "WXYZ-1234",
			"verification_uri": "https://example.com/device",
			"verification_uri_complete": "https://example.com/device?code=WXYZ-1234",
			"expires_in": 600, "interval": 0
		}`))
	}))
	defer deviceServer.Close()

	var tokenCalls atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := tokenCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if r.PostFormValue("grant_type") != deviceCodeGrantType ||
			r.PostFormValue("device_code") != "dc-1" || r.PostFormValue("client_id") != "cid" {
			t.Errorf("token form = %v", r.PostForm)
		}
		switch call {
		case 1:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error": "authorization_pending"}`))
		case 2:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error": "slow_down"}`))
		default:
			_, _ = w.Write([]byte(`{"access_token": "at-1", "refresh_token": "rt-1", "token_type": "Bearer", "expires_in": 3600, "scope": "model.read"}`))
		}
	}))
	defer tokenServer.Close()

	client := newFastOAuthClient(t, &OAuthConfig{
		Provider:               "openai",
		ClientID:               "cid",
		DeviceAuthorizationURL: deviceServer.URL,
		TokenURL:               tokenServer.URL,
		Scopes:                 []string{"model.read", "model.write"},
	})
	auth, err := client.RequestDeviceAuthorization(context.Background())
	if err != nil {
		t.Fatalf("RequestDeviceAuthorization: %v", err)
	}
	if auth.UserCode != "WXYZ-1234" || auth.VerificationURI != "https://example.com/device" ||
		auth.VerificationURIComplete == "" || auth.ExpiresIn != 600 {
		t.Errorf("device authorization = %+v", auth)
	}

	token, err := client.PollDeviceToken(context.Background(), auth)
	if err != nil {
		t.Fatalf("PollDeviceToken: %v", err)
	}
	if token.AccessToken != "at-1" || token.RefreshToken != "rt-1" || token.TokenType != "Bearer" || token.Scope != "model.read" {
		t.Errorf("token = %+v", token)
	}
	if token.Expiry.Before(time.Now().Add(3500*time.Second)) || token.Expiry.After(time.Now().Add(3700*time.Second)) {
		t.Errorf("expiry = %v", token.Expiry)
	}
	if tokenCalls.Load() != 3 {
		t.Errorf("expected 3 token calls (pending, slow_down, success), got %d", tokenCalls.Load())
	}
}

func TestOAuthDeviceFlowTerminalErrors(t *testing.T) {
	cases := []struct {
		payload string
		want    error
	}{
		{`{"error": "access_denied", "error_description": "user said no"}`, ErrAccessDenied},
		{`{"error": "expired_token"}`, ErrDeviceCodeExpired},
	}
	for _, tc := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(tc.payload))
		}))
		client := newFastOAuthClient(t, &OAuthConfig{Provider: "p", ClientID: "c", TokenURL: server.URL})
		_, err := client.PollDeviceToken(context.Background(), &DeviceAuthorization{DeviceCode: "dc", ExpiresIn: 60})
		if !errors.Is(err, tc.want) {
			t.Errorf("payload %s: err = %v, want %v", tc.payload, err, tc.want)
		}
		server.Close()
	}
}

func TestOAuthDeviceFlowUnknownErrorAndMissingToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error": "invalid_client", "error_description": "bad client"}`))
	}))
	defer server.Close()
	client := newFastOAuthClient(t, &OAuthConfig{Provider: "p", ClientID: "c", TokenURL: server.URL})
	_, err := client.PollDeviceToken(context.Background(), &DeviceAuthorization{DeviceCode: "dc", ExpiresIn: 60})
	var oauthErr *OAuthError
	if !errors.As(err, &oauthErr) || oauthErr.Code != "invalid_client" {
		t.Fatalf("expected OAuthError invalid_client, got %v", err)
	}

	emptyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token_type": "Bearer"}`))
	}))
	defer emptyServer.Close()
	client = newFastOAuthClient(t, &OAuthConfig{Provider: "p", ClientID: "c", TokenURL: emptyServer.URL})
	if _, err := client.PollDeviceToken(context.Background(), &DeviceAuthorization{DeviceCode: "dc", ExpiresIn: 60}); err == nil {
		t.Fatal("expected error for missing access_token")
	}
	if _, err := client.PollDeviceToken(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil authorization")
	}
}

func TestOAuthDeviceFlowDeadlineAndCancel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error": "authorization_pending"}`))
	}))
	defer server.Close()
	client := newFastOAuthClient(t, &OAuthConfig{Provider: "p", ClientID: "c", TokenURL: server.URL})

	_, err := client.PollDeviceToken(context.Background(), &DeviceAuthorization{DeviceCode: "dc", ExpiresIn: 1, Interval: 0})
	if !errors.Is(err, ErrDeviceCodeExpired) {
		t.Fatalf("expected deadline expiry, got %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = client.PollDeviceToken(ctx, &DeviceAuthorization{DeviceCode: "dc", ExpiresIn: 600})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline, got %v", err)
	}
}

func TestOAuthRefresh(t *testing.T) {
	var gotForm map[string][]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		gotForm = r.PostForm
		if r.PostFormValue("refresh_token") == "rotate-me" {
			_, _ = w.Write([]byte(`{"access_token": "at-2", "refresh_token": "rt-2", "expires_in": 60}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token": "at-2", "expires_in": 60}`))
	}))
	defer server.Close()

	client := newFastOAuthClient(t, &OAuthConfig{Provider: "p", ClientID: "cid", TokenURL: server.URL})
	token, err := client.Refresh(context.Background(), "rt-1")
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if gotForm["grant_type"][0] != "refresh_token" || gotForm["refresh_token"][0] != "rt-1" || gotForm["client_id"][0] != "cid" {
		t.Errorf("refresh form = %v", gotForm)
	}
	if token.AccessToken != "at-2" || token.RefreshToken != "rt-1" {
		t.Errorf("non-rotating refresh should keep refresh token: %+v", token)
	}

	rotated, err := client.Refresh(context.Background(), "rotate-me")
	if err != nil {
		t.Fatalf("Refresh rotation: %v", err)
	}
	if rotated.RefreshToken != "rt-2" {
		t.Errorf("rotated refresh token lost: %+v", rotated)
	}
	if _, err := client.Refresh(context.Background(), ""); err == nil {
		t.Error("expected error for empty refresh token")
	}
}

func TestOAuthNonJSONErrorStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("upstream exploded"))
	}))
	defer server.Close()
	client := newFastOAuthClient(t, &OAuthConfig{Provider: "p", ClientID: "c", TokenURL: server.URL})
	_, err := client.Refresh(context.Background(), "rt")
	if err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("expected status error, got %v", err)
	}
}

func TestOAuthCredentialEnsureFresh(t *testing.T) {
	var refreshCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refreshCalls.Add(1)
		_, _ = w.Write([]byte(`{"access_token": "fresh", "refresh_token": "rt-new", "expires_in": 3600}`))
	}))
	defer server.Close()

	client := newFastOAuthClient(t, &OAuthConfig{Provider: "openai", ClientID: "c", TokenURL: server.URL, BaseURL: "https://api.example.com/v1"})
	cred, err := NewOAuthCredential(client, &OAuthToken{
		AccessToken:  "stale",
		RefreshToken: "rt-old",
		Expiry:       time.Now().Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("NewOAuthCredential: %v", err)
	}
	var _ Credential = cred
	if cred.Provider() != "openai" || cred.BaseURL() != "https://api.example.com/v1" || cred.APIKey() != "stale" {
		t.Errorf("credential accessors wrong: %s %s %s", cred.Provider(), cred.BaseURL(), cred.APIKey())
	}

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := cred.EnsureFresh(context.Background(), 30*time.Second); err != nil {
				t.Errorf("EnsureFresh: %v", err)
			}
		}()
	}
	wg.Wait()
	if refreshCalls.Load() != 1 {
		t.Errorf("concurrent EnsureFresh must single-flight: %d refresh calls", refreshCalls.Load())
	}
	if cred.APIKey() != "fresh" || cred.Token().RefreshToken != "rt-new" {
		t.Errorf("token not updated: %+v", cred.Token())
	}
	if err := cred.EnsureFresh(context.Background(), 0); err != nil {
		t.Fatalf("fresh token should not refresh: %v", err)
	}
	if refreshCalls.Load() != 1 {
		t.Errorf("fresh token triggered a refresh")
	}
}

func TestOAuthCredentialNoRefreshAndUnknownExpiry(t *testing.T) {
	client := newFastOAuthClient(t, &OAuthConfig{Provider: "p", ClientID: "c", TokenURL: "http://127.0.0.1:0"})
	expired, err := NewOAuthCredential(client, &OAuthToken{AccessToken: "a", Expiry: time.Now().Add(-time.Minute)})
	if err != nil {
		t.Fatalf("NewOAuthCredential: %v", err)
	}
	if err := expired.EnsureFresh(context.Background(), 0); err == nil {
		t.Error("expected error when expired without refresh token")
	}
	unknown, err := NewOAuthCredential(client, &OAuthToken{AccessToken: "a"})
	if err != nil {
		t.Fatalf("NewOAuthCredential: %v", err)
	}
	if err := unknown.EnsureFresh(context.Background(), time.Hour); err != nil {
		t.Errorf("zero expiry should never refresh: %v", err)
	}
	if _, err := NewOAuthCredential(nil, &OAuthToken{AccessToken: "a"}); err == nil {
		t.Error("expected error for nil client")
	}
	if _, err := NewOAuthCredential(client, &OAuthToken{}); err == nil {
		t.Error("expected error for empty access token")
	}
}

func TestOAuthTokenMapDataRoundTrip(t *testing.T) {
	expiry := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	token := OAuthToken{AccessToken: "a", RefreshToken: "r", TokenType: "Bearer", Scope: "s", Expiry: expiry}
	restored, err := OAuthTokenFromData(token.MapData())
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if restored.AccessToken != "a" || restored.RefreshToken != "r" || restored.TokenType != "Bearer" ||
		restored.Scope != "s" || !restored.Expiry.Equal(expiry) {
		t.Errorf("restored = %+v", restored)
	}

	minimal := OAuthToken{AccessToken: "a"}
	data := minimal.MapData()
	if _, ok := data["refresh_token"]; ok {
		t.Error("empty refresh token should be omitted")
	}
	if _, ok := data["expiry"]; ok {
		t.Error("zero expiry should be omitted")
	}
	if _, err := OAuthTokenFromData(map[string]string{}); err == nil {
		t.Error("expected error for missing access_token")
	}
	if _, err := OAuthTokenFromData(map[string]string{"access_token": "a", "expiry": "yesterday"}); err == nil {
		t.Error("expected error for invalid expiry")
	}
}
