package oauth2_test

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/iglou.eu/goulc/hided"
	"gitlab.com/iglou.eu/goulc/http/client"
	"gitlab.com/iglou.eu/goulc/http/client/auth/oauth2"
)

// newTokenServer starts a TLS test server acting as a token endpoint,
// counting hits so tests can assert on the cache behavior.
func newTokenServer(
	t *testing.T, statusCode int, response string, hits *atomic.Int32,
) *httptest.Server {
	t.Helper()

	server := httptest.NewTLSServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)

			if r.Method != http.MethodPost {
				t.Errorf("Expected POST request, got %s", r.Method)
			}
			if ct := r.Header.Get("Content-Type"); ct !=
				"application/x-www-form-urlencoded" {
				t.Errorf("Expected Content-Type"+
					" application/x-www-form-urlencoded, got %s", ct)
			}

			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(response))
		}))
	t.Cleanup(server.Close)

	return server
}

// newTestCredentials wires a ClientCredentials on the given test server,
// trusting its self-signed certificate.
func newTestCredentials(
	t *testing.T, server *httptest.Server,
) *oauth2.ClientCredentials {
	t.Helper()

	httpClient, err := client.New(
		context.Background(), server.URL, nil, &client.Options{
			DisableHTTPS:     true,
			DisableTLSVerify: true,
			Timeout:          time.Minute,
		}, nil)
	if err != nil {
		t.Fatalf("Failed to create HTTP client: %v", err)
	}
	t.Cleanup(func() { _ = httpClient.Close() })

	config := oauth2.Config{
		ClientID:     "test-client",
		ClientSecret: hided.NewString("test-secret"),
		Endpoint: oauth2.Endpoint{
			URL:  server.URL,
			Auth: "/oauth/token",
		},
		Scopes: []string{"read", "write"},
	}

	cc, err := oauth2.NewClientCredentials(
		oauth2.ClientInHeader, config, slog.Default(), &httpClient)
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	return cc
}

func TestNewClientCredentials(t *testing.T) {
	logger := slog.Default()

	tests := []struct {
		name       string
		clientAuth oauth2.ClientCredentialsType
		config     oauth2.Config
		logger     *slog.Logger
		wantErr    bool
	}{
		{
			name:       "valid configuration with header auth",
			clientAuth: oauth2.ClientInHeader,
			config: oauth2.Config{
				ClientID:     "test-client",
				ClientSecret: hided.NewString("test-secret"),
				Endpoint: oauth2.Endpoint{
					URL:  "https://example.com",
					Auth: "/oauth/token",
				},
				Scopes: []string{"read", "write"},
			},
			logger:  logger,
			wantErr: false,
		},
		{
			name:       "valid configuration with body auth",
			clientAuth: oauth2.ClientInBody,
			config: oauth2.Config{
				ClientID:     "test-client",
				ClientSecret: hided.NewString("test-secret"),
				Endpoint: oauth2.Endpoint{
					URL:  "https://example.com",
					Auth: "/oauth/token",
				},
			},
			logger:  logger,
			wantErr: false,
		},
		{
			name:       "nil logger",
			clientAuth: oauth2.ClientInHeader,
			config: oauth2.Config{
				ClientID:     "test-client",
				ClientSecret: hided.NewString("test-secret"),
				Endpoint: oauth2.Endpoint{
					URL:  "https://example.com",
					Auth: "/oauth/token",
				},
			},
			logger:  nil,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := oauth2.NewClientCredentials(tt.clientAuth, tt.config, tt.logger, nil)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewClientCredentials() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && got == nil {
				t.Error("NewClientCredentials() returned nil but no error")
			}
		})
	}
}

func TestClientCredentials_Name(t *testing.T) {
	var cc oauth2.ClientCredentials
	if got := cc.Name(); got != oauth2.ClientCredentialsName {
		t.Errorf("Name() = %q, want %q", got, oauth2.ClientCredentialsName)
	}
}

func TestClientCredentials_Update(t *testing.T) {
	tests := []struct {
		name           string
		mockResponse   string
		mockStatusCode int
		wantErr        error
	}{
		{
			name: "successful token acquisition",
			mockResponse: `{
				"access_token": "new-token",
				"token_type": "Bearer",
				"expires_in": 3600,
				"scope": "read write"
			}`,
			mockStatusCode: http.StatusOK,
		},
		{
			name:           "server error",
			mockResponse:   `{"error": "server_error", "error_description": "Internal error"}`,
			mockStatusCode: http.StatusInternalServerError,
			wantErr:        oauth2.ErrUnexpectedStatusCode,
		},
		{
			name:           "empty response",
			mockResponse:   "",
			mockStatusCode: http.StatusOK,
			wantErr:        oauth2.ErrEmptyBody,
		},
		{
			name:           "response without token",
			mockResponse:   `{"token_type": "Bearer", "expires_in": 3600}`,
			mockStatusCode: http.StatusOK,
			wantErr:        oauth2.ErrNoToken,
		},
		{
			// A quoted lifetime breaks RFC 6749 §5.1 (numerical values are
			// JSON numbers) and must fail the refresh instead of being
			// silently accepted
			name: "expires_in as a JSON string is rejected",
			mockResponse: `{
				"access_token": "new-token",
				"token_type": "Bearer",
				"expires_in": "3600"
			}`,
			mockStatusCode: http.StatusOK,
			wantErr:        client.ErrRequestFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var hits atomic.Int32
			server := newTokenServer(
				t, tt.mockStatusCode, tt.mockResponse, &hits)
			cc := newTestCredentials(t, server)

			before := time.Now()
			err := cc.Update()
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Update() error = %v, want %v", err, tt.wantErr)
			}

			if tt.wantErr != nil {
				return
			}

			// The acquired token must be cached with its real lifetime,
			// expires_in is expressed in seconds (RFC 6749 §5.1)
			if got := cc.Token.Token.Reveal(); got != "new-token" {
				t.Errorf("Update() token = %q, want %q", got, "new-token")
			}

			wantExpire := before.Add(3600 * time.Second)
			if cc.Token.ExpireAt.Before(wantExpire.Add(-time.Minute)) ||
				cc.Token.ExpireAt.After(wantExpire.Add(time.Minute)) {
				t.Errorf("Update() ExpireAt = %v, want about %v",
					cc.Token.ExpireAt, wantExpire)
			}
		})
	}
}

func TestClientCredentials_TokenCache(t *testing.T) {
	var hits atomic.Int32
	server := newTokenServer(t, http.StatusOK, `{
		"access_token": "cached-token",
		"token_type": "Bearer",
		"expires_in": 3600
	}`, &hits)
	cc := newTestCredentials(t, server)

	// A valid cached token must be served without any new HTTP fetch
	for i := 0; i < 2; i++ {
		if err := cc.Update(); err != nil {
			t.Fatalf("Update() call %d unexpected error: %v", i+1, err)
		}

		_, value, err := cc.Header(http.MethodGet, nil, nil)
		if err != nil {
			t.Fatalf("Header() call %d unexpected error: %v", i+1, err)
		}
		if want := "Bearer cached-token"; value != want {
			t.Errorf("Header() call %d value = %q, want %q", i+1, value, want)
		}
	}

	if got := hits.Load(); got != 1 {
		t.Errorf("token endpoint hits = %d, want 1", got)
	}
}

func TestClientCredentials_UpdateClosedClient(t *testing.T) {
	httpClient, err := client.New(
		context.Background(), "https://example.com", nil, nil, nil)
	if err != nil {
		t.Fatalf("client.New() unexpected error: %v", err)
	}
	if err := httpClient.Close(); err != nil {
		t.Fatalf("Close() unexpected error: %v", err)
	}

	cc, err := oauth2.NewClientCredentials(oauth2.ClientInHeader, oauth2.Config{
		ClientID:     "test-client",
		ClientSecret: hided.NewString("test-secret"),
		Endpoint: oauth2.Endpoint{
			URL:  "https://example.com",
			Auth: "/oauth/token",
		},
	}, nil, &httpClient)
	if err != nil {
		t.Fatalf("NewClientCredentials() unexpected error: %v", err)
	}

	// A refresh through a closed client must surface the closure
	// instead of panicking on the nil child
	if err := cc.Update(); !errors.Is(err, client.ErrClientClosed) {
		t.Errorf("Update() error = %v, want %v", err, client.ErrClientClosed)
	}

	// A clone of it carries no usable client and must report the same
	if err := cc.Clone().Update(); !errors.Is(err, client.ErrClientClosed) {
		t.Errorf("Clone().Update() error = %v, want %v",
			err, client.ErrClientClosed)
	}
}

func TestClientCredentials_ConcurrentUpdateHeader(t *testing.T) {
	var hits atomic.Int32
	// A zero lifetime forces a refresh on every Update, exercising
	// concurrent writes against concurrent Header reads
	server := newTokenServer(t, http.StatusOK, `{
		"access_token": "race-token",
		"token_type": "Bearer",
		"expires_in": 0
	}`, &hits)
	cc := newTestCredentials(t, server)

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)

		go func() {
			defer wg.Done()
			for range 25 {
				if err := cc.Update(); err != nil {
					t.Errorf("Update() unexpected error: %v", err)
					return
				}
			}
		}()

		go func() {
			defer wg.Done()
			for range 25 {
				if _, _, err := cc.Header(
					http.MethodGet, nil, nil); err != nil {
					t.Errorf("Header() unexpected error: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestClientCredentials_Header(t *testing.T) {
	logger := slog.Default()
	config := oauth2.Config{
		ClientID:     "test-client",
		ClientSecret: hided.NewString("test-secret"),
		Endpoint: oauth2.Endpoint{
			URL:  "https://example.com",
			Auth: "/oauth/token",
		},
	}

	cc, err := oauth2.NewClientCredentials(oauth2.ClientInHeader, config, logger, nil)
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	// Set up a mock token
	cc.Token = oauth2.TokenResponse{
		Token:     hided.NewString("test-token"),
		TokenType: "Bearer",
		ExpiresIn: 3600,
		ExpireAt:  time.Now().Add(time.Hour),
	}

	name, value, err := cc.Header(http.MethodGet, nil, nil)
	if err != nil {
		t.Errorf("Header() unexpected error: %v", err)
	}
	if name != oauth2.ClientCredentialsHeaderName {
		t.Errorf("Header() name = %v, want %v", name, oauth2.ClientCredentialsHeaderName)
	}
	expectedPrefix := oauth2.ClientCredentialsHeaderPrefix
	if value[:len(expectedPrefix)] != expectedPrefix {
		t.Errorf("Header() value prefix = %v, want %v", value[:len(expectedPrefix)], expectedPrefix)
	}
}

func TestClientCredentials_Clone(t *testing.T) {
	logger := slog.Default()
	config := oauth2.Config{
		ClientID:     "test-client",
		ClientSecret: hided.NewString("test-secret"),
		Endpoint: oauth2.Endpoint{
			URL:  "https://example.com",
			Auth: "/oauth/token",
		},
		Scopes: []string{"read", "write"},
	}

	original, err := oauth2.NewClientCredentials(oauth2.ClientInHeader, config, logger, nil)
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	clone := original.Clone()
	if clone == nil {
		t.Fatal("Clone() returned nil")
	}

	// Verify the clone is a different instance
	if clone == original {
		t.Error("Clone() returned the same instance")
	}

	// Verify the clone has the same type
	if _, ok := clone.(*oauth2.ClientCredentials); !ok {
		t.Error("Clone() returned wrong type")
	}
}

// tokenRequest is what the token endpoint received, captured so a test
// can check which client authentication method the request carried.
type tokenRequest struct {
	authorization string
	query         string
	form          url.Values
}

// TestClientCredentials_ClientAuth proves a token request carries exactly
// one client authentication method (RFC 6749 §2.3): HTTP Basic with
// form-encoded credentials by default, or the body parameters alone when
// ClientInBody is chosen (RFC 6749 §2.3.1).
func TestClientCredentials_ClientAuth(t *testing.T) {
	// The sample value of RFC 6749 Appendix B, whose encoded form the
	// RFC spells out byte by byte
	const (
		rawCredential     = " %&+£€"
		encodedCredential = "+%25%26%2B%C2%A3%E2%82%AC"
	)

	basic := func(id, secret string) string {
		return "Basic " + base64.StdEncoding.EncodeToString(
			[]byte(id+":"+secret))
	}
	grant := url.Values{
		"grant_type": {"client_credentials"},
		"scope":      {"read write"},
	}

	tests := []struct {
		name              string
		clientAuth        oauth2.ClientCredentialsType
		clientID          string
		clientSecret      string
		wantAuthorization string
		wantForm          url.Values
	}{
		{
			name:              "header auth sends Basic and no body credential",
			clientAuth:        oauth2.ClientInHeader,
			clientID:          "test-client",
			clientSecret:      "test-secret",
			wantAuthorization: basic("test-client", "test-secret"),
			wantForm:          grant,
		},
		{
			name:              "header auth form-encodes the credentials",
			clientAuth:        oauth2.ClientInHeader,
			clientID:          rawCredential,
			clientSecret:      rawCredential,
			wantAuthorization: basic(encodedCredential, encodedCredential),
			wantForm:          grant,
		},
		{
			name:         "body auth sends the parameters and no Basic header",
			clientAuth:   oauth2.ClientInBody,
			clientID:     "test-client",
			clientSecret: "test-secret",
			wantForm: url.Values{
				"grant_type":    {"client_credentials"},
				"scope":         {"read write"},
				"client_id":     {"test-client"},
				"client_secret": {"test-secret"},
			},
		},
		{
			name:              "unknown auth type falls back to Basic",
			clientAuth:        oauth2.ClientCredentialsType(42),
			clientID:          "test-client",
			clientSecret:      "test-secret",
			wantAuthorization: basic("test-client", "test-secret"),
			wantForm:          grant,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got atomic.Pointer[tokenRequest]
			server := httptest.NewTLSServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					if err := r.ParseForm(); err != nil {
						t.Errorf("ParseForm() unexpected error: %v", err)
					}
					got.Store(&tokenRequest{
						authorization: r.Header.Get("Authorization"),
						query:         r.URL.RawQuery,
						form:          r.PostForm,
					})

					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{
						"access_token": "new-token",
						"token_type": "Bearer",
						"expires_in": 3600
					}`))
				}))
			t.Cleanup(server.Close)

			// The token client is built on the first refresh, so the
			// credentials and method can still be swapped here
			cc := newTestCredentials(t, server)
			cc.ClientAuth = tt.clientAuth
			cc.Config.ClientID = tt.clientID
			cc.Config.ClientSecret = hided.NewString(tt.clientSecret)

			if err := cc.Update(); err != nil {
				t.Fatalf("Update() unexpected error: %v", err)
			}

			req := got.Load()
			if req == nil {
				t.Fatal("the token endpoint received no request")
			}
			if req.authorization != tt.wantAuthorization {
				t.Errorf("Authorization = %q, want %q",
					req.authorization, tt.wantAuthorization)
			}
			if !reflect.DeepEqual(req.form, tt.wantForm) {
				t.Errorf("form = %v, want %v", req.form, tt.wantForm)
			}
			// Credentials MUST NOT travel in the request URI
			// (RFC 6749 §2.3.1)
			if req.query != "" {
				t.Errorf("query = %q, want none", req.query)
			}
		})
	}
}
