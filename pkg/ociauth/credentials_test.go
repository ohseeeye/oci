package ociauth

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseAuthorization(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	t.Run("empty and whitespace return SchemeNone", func(t *testing.T) {
		for _, header := range []string{"", "   ", "\t"} {
			creds, err := ParseAuthorization(header)
			require.NoError(t, err)
			require.Equal(t, Credentials{Scheme: SchemeNone}, creds)
		}
	})

	t.Run("basic credentials", func(t *testing.T) {
		tests := []struct {
			name     string
			header   string
			wantUser string
			wantPass string
		}{
			{"standard", "Basic " + b64("alice:s3cr3t"), "alice", "s3cr3t"},
			{"lowercase scheme", "basic " + b64("alice:s3cr3t"), "alice", "s3cr3t"},
			{"uppercase scheme", "BASIC " + b64("alice:s3cr3t"), "alice", "s3cr3t"},
			{"password containing colons", "Basic " + b64("alice:p:a:s:s"), "alice", "p:a:s:s"},
			{"empty password", "Basic " + b64("alice:"), "alice", ""},
			{"empty username", "Basic " + b64(":token-only"), "", "token-only"},
			{"extra spaces between scheme and value", "Basic   " + b64("alice:secret"), "alice", "secret"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				creds, err := ParseAuthorization(tc.header)
				require.NoError(t, err)
				require.Equal(t, Credentials{
					Scheme:   SchemeBasic,
					Username: tc.wantUser,
					Password: tc.wantPass,
				}, creds)
			})
		}
	})

	t.Run("bearer credentials", func(t *testing.T) {
		tests := []struct {
			name      string
			header    string
			wantToken string
		}{
			{"standard jwt", "Bearer eyJhbGciOi.eyJzdWIiOi.sig-123_+/=", "eyJhbGciOi.eyJzdWIiOi.sig-123_+/="},
			{"lowercase scheme", "bearer my-token", "my-token"},
			{"extra spaces", "Bearer   my-token  ", "my-token"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				creds, err := ParseAuthorization(tc.header)
				require.NoError(t, err)
				require.Equal(t, Credentials{
					Scheme: SchemeBearer,
					Token:  tc.wantToken,
				}, creds)
			})
		}
	})

	t.Run("invalid headers fail", func(t *testing.T) {
		invalid := []struct {
			name   string
			header string
		}{
			{"scheme only", "Basic"},
			{"scheme with trailing spaces", "Basic   "},
			{"bad base64", "Basic not-valid-base64!!!"},
			{"missing colon in basic", "Basic " + b64("aliceonly")},
			{"whitespace inside basic payload", "Basic " + b64("a:b") + " extra"},
			{"newline inside basic payload", "Basic " + b64("a:b")[:2] + "\n" + b64("a:b")[2:]},
			{"bearer empty", "Bearer"},
			{"bearer with space", "Bearer tok en"},
			{"bearer with control char", "Bearer tok\x00en"},
			{"unsupported scheme", "Digest username=alice"},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParseAuthorization(tc.header)
				require.Error(t, err)
			})
		}
	})
}

func TestParseRequestAuthorization(t *testing.T) {
	creds, err := ParseRequestAuthorization(nil)
	require.NoError(t, err)
	require.Equal(t, SchemeNone, creds.Scheme)

	req := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	creds, err = ParseRequestAuthorization(req)
	require.NoError(t, err)
	require.Equal(t, SchemeNone, creds.Scheme)

	req.SetBasicAuth("alice", "pa:ss")
	creds, err = ParseRequestAuthorization(req)
	require.NoError(t, err)
	require.Equal(t, Credentials{Scheme: SchemeBasic, Username: "alice", Password: "pa:ss"}, creds)

	req = httptest.NewRequest(http.MethodGet, "/v2/", nil)
	req.Header.Set("Authorization", "Bearer abc.def")
	creds, err = ParseRequestAuthorization(req)
	require.NoError(t, err)
	require.Equal(t, Credentials{Scheme: SchemeBearer, Token: "abc.def"}, creds)

	// Multiple Authorization headers are rejected to avoid ambiguity.
	req.Header.Add("Authorization", "Bearer other")
	_, err = ParseRequestAuthorization(req)
	require.Error(t, err)
}

func TestBasicChallenge(t *testing.T) {
	got, err := BasicChallenge("my registry")
	require.NoError(t, err)
	require.Equal(t, `Basic realm="my registry"`, got)

	// Round-trip through the client challenge parser.
	parsed := parseWWWAuthenticate(got)
	require.NotNil(t, parsed)
	require.Equal(t, "basic", parsed.scheme)
	require.Equal(t, "my registry", parsed.params["realm"])

	for _, bad := range []string{"", `bad"quote`, `bad\slash`, "bad\nline", "bad\rline", "bad\x00nul"} {
		_, err := BasicChallenge(bad)
		require.Error(t, err, "realm %q should be rejected", bad)
	}
}

func TestBearerChallenge(t *testing.T) {
	scope := ParseScope("repository:team/app:pull,push")
	got, err := BearerChallenge(BearerChallengeParams{
		Realm:            "https://auth.example.test/token",
		Service:          "registry.example.test",
		Scope:            scope,
		Error:            "insufficient_scope",
		ErrorDescription: "push access required",
	})
	require.NoError(t, err)
	require.Equal(t,
		`Bearer realm="https://auth.example.test/token",service="registry.example.test",scope="repository:team/app:pull,push",error="insufficient_scope",error_description="push access required"`,
		got,
	)

	// Round-trip through the client challenge parser.
	parsed := parseWWWAuthenticate(got)
	require.NotNil(t, parsed)
	require.Equal(t, "bearer", parsed.scheme)
	require.Equal(t, "https://auth.example.test/token", parsed.params["realm"])
	require.Equal(t, "registry.example.test", parsed.params["service"])
	require.Equal(t, "repository:team/app:pull,push", parsed.params["scope"])
	require.Equal(t, "insufficient_scope", parsed.params["error"])
	require.Equal(t, "push access required", parsed.params["error_description"])

	// Realm-only challenge omits optional parameters.
	minimal, err := BearerChallenge(BearerChallengeParams{Realm: "https://auth.example.test/token"})
	require.NoError(t, err)
	require.Equal(t, `Bearer realm="https://auth.example.test/token"`, minimal)

	// Validation errors.
	invalidParams := []BearerChallengeParams{
		{},
		{Realm: `https://auth.example.test/"bad`},
		{Realm: "https://auth.example.test/token", Service: "bad\nservice"},
		{Realm: "https://auth.example.test/token", Error: `bad\err`},
		{Realm: "https://auth.example.test/token", ErrorDescription: "bad\x00desc"},
	}
	for _, p := range invalidParams {
		_, err := BearerChallenge(p)
		require.Error(t, err)
	}
}
