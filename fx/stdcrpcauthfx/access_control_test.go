package stdcrpcauthfx_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/advdv/stdgo/fx/stdcrpcauthfx"
	"github.com/advdv/stdgo/fx/stdcrpcauthfx/crpcauthtesting"
	internalv1 "github.com/advdv/stdgo/fx/stdcrpcauthfx/internal/v1"
	"github.com/advdv/stdgo/fx/stdzapfx"
	"github.com/advdv/stdgo/stdenvcfg"
	"github.com/lestrrat-go/jwx/v3/jwt"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func setup(tb testing.TB) *stdcrpcauthfx.AccessControl {
	tb.Helper()

	var deps struct {
		fx.In

		AccessControl *stdcrpcauthfx.AccessControl
	}

	app := fxtest.New(tb,
		stdzapfx.Fx(),
		stdzapfx.TestProvide(tb),
		stdenvcfg.ProvideExplicitEnvironment(map[string]string{
			"STDCRPCAUTH_TOKEN_ISSUER":   "https://cmplback-nonprod.eu.auth0.com/",
			"STDCRPCAUTH_TOKEN_AUDIENCE": "urn:sterndesk:cmplback:cmpltemporal:api",
		}),
		fx.Supply(fx.Annotate(
			jwt.ClockFunc(func() time.Time { return time.Unix(1776691700, 0) }),
			fx.As(new(jwt.Clock)),
		)),
		stdcrpcauthfx.Provide(),
		stdcrpcauthfx.ProtoExtensionScope(internalv1.E_RequiredPermission),
		fx.Populate(&deps),
	)
	app.RequireStart()
	tb.Cleanup(app.RequireStop)

	return deps.AccessControl
}

func readTestToken(tb testing.TB) string {
	tb.Helper()

	tokenBytes, err := os.ReadFile(filepath.Join("testdata", "m2m_token.jwt"))
	require.NoError(tb, err)

	return string(tokenBytes)
}

func TestWrapAuthenticated(t *testing.T) {
	t.Parallel()

	ac := setup(t)
	token := readTestToken(t)

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := stdcrpcauthfx.ClaimsFromContext(r.Context())
		fmt.Fprintf(w, "sub=%s scopes=%v", claims.Subject, claims.Scopes)
	})

	handler := ac.Wrap(inner)

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(
		context.Background(), http.MethodPost,
		"/fx.stdcrpcauthfx.internal.v1.SystemService/WhoAmI", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "sub=NyPg4cptuoPwgxRBtSf0Ln1Uaw8lwpLZ@clients")
	require.Contains(t, rec.Body.String(), "system:read")
}

func TestWrapMissingToken(t *testing.T) {
	t.Parallel()

	ac := setup(t)

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := ac.Wrap(inner)

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(
		context.Background(), http.MethodPost,
		"/fx.stdcrpcauthfx.internal.v1.SystemService/WhoAmI", nil)

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestWrapInvalidToken(t *testing.T) {
	t.Parallel()

	ac := setup(t)

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := ac.Wrap(inner)

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(
		context.Background(), http.MethodPost,
		"/fx.stdcrpcauthfx.internal.v1.SystemService/WhoAmI", nil)
	req.Header.Set("Authorization", "Bearer invalid-token")

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestWrapNonProcedurePassesThrough(t *testing.T) {
	t.Parallel()

	ac := setup(t)
	token := readTestToken(t)

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := ac.Wrap(inner)

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/healthz", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
}

func setupLocal(tb testing.TB) (*stdcrpcauthfx.AccessControl, *crpcauthtesting.TokenSigner) {
	tb.Helper()

	return setupLocalWithEnv(tb, nil)
}

func setupLocalWithEnv(
	tb testing.TB, extraEnv map[string]string,
) (*stdcrpcauthfx.AccessControl, *crpcauthtesting.TokenSigner) {
	tb.Helper()

	// keep the signer's tenant-claim path in lockstep with whatever the
	// fx-supplied env tells the production middleware to read.
	serverURL, signer := crpcauthtesting.NewJWKSServer(tb, extraEnv["STDCRPCAUTH_TENANT_CLAIM"])

	env := map[string]string{
		"STDCRPCAUTH_TOKEN_ISSUER":   serverURL,
		"STDCRPCAUTH_TOKEN_AUDIENCE": crpcauthtesting.TestAudience,
	}
	maps.Copy(env, extraEnv)

	var deps struct {
		fx.In

		AccessControl *stdcrpcauthfx.AccessControl
	}

	app := fxtest.New(tb,
		stdzapfx.Fx(),
		stdzapfx.TestProvide(tb),
		stdenvcfg.ProvideExplicitEnvironment(env),
		fx.Supply(fx.Annotate(
			crpcauthtesting.Clock(),
			fx.As(new(jwt.Clock)),
		)),
		stdcrpcauthfx.Provide(),
		stdcrpcauthfx.ProtoExtensionScope(internalv1.E_RequiredPermission),
		fx.Populate(&deps),
	)
	app.RequireStart()
	tb.Cleanup(app.RequireStop)

	return deps.AccessControl, signer
}

func TestWrapPermissionsClaim(t *testing.T) {
	t.Parallel()

	ac, signer := setupLocal(t)
	token := signer.SignWithPermissions(t, "auth0|user123", []string{"system:read"})

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := stdcrpcauthfx.ClaimsFromContext(r.Context())
		fmt.Fprintf(w, "sub=%s scopes=%v", claims.Subject, claims.Scopes)
	})

	handler := ac.Wrap(inner)

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(
		context.Background(), http.MethodPost,
		"/fx.stdcrpcauthfx.internal.v1.SystemService/WhoAmI", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "sub=auth0|user123")
	require.Contains(t, rec.Body.String(), "system:read")
}

func TestWrapPermissionsClaimInsufficientScope(t *testing.T) {
	t.Parallel()

	ac, signer := setupLocal(t)
	token := signer.SignWithPermissions(t, "auth0|user123", []string{"other:write"})

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := ac.Wrap(inner)

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(
		context.Background(), http.MethodPost,
		"/fx.stdcrpcauthfx.internal.v1.SystemService/WhoAmI", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestWrapM2MTokenNoDuplicateScopes(t *testing.T) {
	t.Parallel()

	ac, signer := setupLocal(t)
	// Simulates an Auth0 m2m token where the same scope appears in both
	// the "scope" string claim and the "permissions" array claim.
	token := signer.SignWithScopeAndPermissions(t,
		"227e0I19bqG0IwK6QAWHWb0xOvLJnMmV@clients",
		[]string{"system:read"},
		[]string{"system:read"})

	var captured stdcrpcauthfx.Claims
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = stdcrpcauthfx.ClaimsFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	handler := ac.Wrap(inner)

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(
		context.Background(), http.MethodPost,
		"/fx.stdcrpcauthfx.internal.v1.SystemService/WhoAmI", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"system:read"}, captured.Scopes,
		"scope appearing in both 'scope' and 'permissions' must not be duplicated")
}

func TestClaimsFromContextEmpty(t *testing.T) {
	t.Parallel()

	claims := stdcrpcauthfx.ClaimsFromContext(t.Context())

	require.Empty(t, claims.Subject)
	require.Empty(t, claims.Scopes)
	require.Empty(t, claims.TenantID)
}

// captureClaims runs an authenticated request through ac.Wrap and returns the
// claims observed by the inner handler.
func captureClaims(
	t *testing.T, ac *stdcrpcauthfx.AccessControl, token string,
) (int, stdcrpcauthfx.Claims) {
	t.Helper()

	var captured stdcrpcauthfx.Claims
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = stdcrpcauthfx.ClaimsFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodPost,
		"/fx.stdcrpcauthfx.internal.v1.SystemService/WhoAmI", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	ac.Wrap(inner).ServeHTTP(rec, req)

	return rec.Code, captured
}

const testTenantClaim = "https://example.com/org_id"

func TestWrapTenantIDExtracted(t *testing.T) {
	t.Parallel()

	ac, signer := setupLocalWithEnv(t, map[string]string{
		"STDCRPCAUTH_TENANT_CLAIM": testTenantClaim,
	})
	token := signer.SignWithClaims(t, "auth0|user123", []string{"system:read"},
		map[string]any{testTenantClaim: "org_ABC123"})

	code, claims := captureClaims(t, ac, token)

	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "org_ABC123", claims.TenantID)
	require.Equal(t, "auth0|user123", claims.Subject)
	require.Equal(t, []string{"system:read"}, claims.Scopes)
}

func TestWrapTenantIDMissingClaimWhenConfigured(t *testing.T) {
	t.Parallel()

	// TENANT_CLAIM is configured but the token does not carry the claim. This
	// must not fail authentication; TenantID is simply empty and the consumer
	// decides whether absent tenancy is acceptable for this procedure.
	ac, signer := setupLocalWithEnv(t, map[string]string{
		"STDCRPCAUTH_TENANT_CLAIM": testTenantClaim,
	})
	token := signer.Sign(t, "auth0|user123", []string{"system:read"})

	code, claims := captureClaims(t, ac, token)

	require.Equal(t, http.StatusOK, code)
	require.Empty(t, claims.TenantID)
}

func TestWrapTenantIDNotConfiguredIgnoresClaim(t *testing.T) {
	t.Parallel()

	// TENANT_CLAIM is unset. Even if the token carries something at the path
	// some other deployment uses, this deployment must not pick it up.
	ac, signer := setupLocal(t)
	token := signer.SignWithClaims(t, "auth0|user123", []string{"system:read"},
		map[string]any{testTenantClaim: "org_should_be_ignored"})

	code, claims := captureClaims(t, ac, token)

	require.Equal(t, http.StatusOK, code)
	require.Empty(t, claims.TenantID,
		"TenantID must be empty when TENANT_CLAIM is not configured")
}

func TestWrapTenantIDNonStringClaimIsIgnored(t *testing.T) {
	t.Parallel()

	// A claim of the wrong shape (here, an array) must not panic and must
	// leave TenantID empty rather than silently coercing.
	ac, signer := setupLocalWithEnv(t, map[string]string{
		"STDCRPCAUTH_TENANT_CLAIM": testTenantClaim,
	})
	token := signer.SignWithClaims(t, "auth0|user123", []string{"system:read"},
		map[string]any{testTenantClaim: []string{"not", "a", "string"}})

	code, claims := captureClaims(t, ac, token)

	require.Equal(t, http.StatusOK, code)
	require.Empty(t, claims.TenantID)
}

// setupWith starts AccessControl with env and opts on the test clock, without
// a ScopeResolver unless opts provide one.
func setupWith(tb testing.TB, env map[string]string, opts ...fx.Option) *stdcrpcauthfx.AccessControl {
	tb.Helper()

	var ac *stdcrpcauthfx.AccessControl

	app := fxtest.New(tb, append([]fx.Option{
		stdzapfx.Fx(),
		stdzapfx.TestProvide(tb),
		stdenvcfg.ProvideExplicitEnvironment(env),
		fx.Supply(fx.Annotate(crpcauthtesting.Clock(), fx.As(new(jwt.Clock)))),
		stdcrpcauthfx.Provide(),
		fx.Populate(&ac),
	}, opts...)...)
	app.RequireStart()
	tb.Cleanup(app.RequireStop)

	return ac
}

// serve sends a procedure request with the Authorization header auth, if any,
// through ac and returns the status and the claims the handler saw.
func serve(tb testing.TB, ac *stdcrpcauthfx.AccessControl, auth string) (int, stdcrpcauthfx.Claims) {
	tb.Helper()

	var claims stdcrpcauthfx.Claims

	handler := ac.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims = stdcrpcauthfx.ClaimsFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequestWithContext(tb.Context(), http.MethodPost,
		"/fx.stdcrpcauthfx.internal.v1.SystemService/WhoAmI", nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	return rec.Code, claims
}

// validUntil is an exp claim that the test clock sees as unexpired.
func validUntil() int64 {
	return crpcauthtesting.TestClockTime.Add(time.Hour).Unix()
}

func TestWrapJWKSURL(t *testing.T) {
	t.Parallel()

	jwksServer, signer := crpcauthtesting.NewJWKSServer(t, "")

	// The issuer serves no JWKS, so the app starts only when it uses JWKS_URL.
	const issuer = "https://issuer.invalid"

	ac := setupWith(t, map[string]string{
		"STDCRPCAUTH_TOKEN_ISSUER":   issuer,
		"STDCRPCAUTH_TOKEN_AUDIENCE": crpcauthtesting.TestAudience,
		"STDCRPCAUTH_JWKS_URL":       jwksServer + "/.well-known/jwks.json",
	})

	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		code, claims := serve(t, ac, "Bearer "+signer.SignRaw(t, map[string]any{
			"iss": issuer, "aud": crpcauthtesting.TestAudience, "sub": "user_01", "exp": validUntil(),
		}))
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, "user_01", claims.Subject)
	})

	t.Run("expired", func(t *testing.T) {
		t.Parallel()

		code, _ := serve(t, ac, "Bearer "+signer.SignRaw(t, map[string]any{
			"iss": issuer, "aud": crpcauthtesting.TestAudience, "sub": "user_01",
			"exp": crpcauthtesting.TestClockTime.Add(-time.Hour).Unix(),
		}))
		require.Equal(t, http.StatusUnauthorized, code)
	})

	t.Run("other issuer", func(t *testing.T) {
		t.Parallel()

		code, _ := serve(t, ac, "Bearer "+signer.SignRaw(t, map[string]any{
			"iss": "https://other.invalid", "aud": crpcauthtesting.TestAudience, "sub": "user_01", "exp": validUntil(),
		}))
		require.Equal(t, http.StatusUnauthorized, code)
	})
}

func TestNewRequiresAudience(t *testing.T) {
	t.Parallel()

	app := fx.New(
		fx.NopLogger,
		stdzapfx.Fx(),
		stdzapfx.TestProvide(t),
		stdenvcfg.ProvideExplicitEnvironment(map[string]string{
			"STDCRPCAUTH_TOKEN_ISSUER": "https://issuer.invalid",
		}),
		stdcrpcauthfx.Provide(),
		fx.Invoke(func(*stdcrpcauthfx.AccessControl) {}),
	)
	require.ErrorContains(t, app.Err(), "TOKEN_AUDIENCE")
}

func TestWrapAudienceEnforced(t *testing.T) {
	t.Parallel()

	jwksServer, signer := crpcauthtesting.NewJWKSServer(t, "")

	var obs *observer.ObservedLogs

	ac := setupWith(t, map[string]string{
		"STDCRPCAUTH_TOKEN_ISSUER":   jwksServer,
		"STDCRPCAUTH_TOKEN_AUDIENCE": crpcauthtesting.TestAudience,
	}, fx.Populate(&obs))

	for name, tc := range map[string]struct {
		iss, aud string
		mismatch bool // logged as an audience mismatch
	}{
		"no aud":                 {iss: jwksServer, mismatch: true},
		"other aud":              {iss: jwksServer, aud: "urn:other", mismatch: true},
		"other iss and aud":      {iss: "https://other.invalid", aud: "urn:other"},
		"other iss, matched aud": {iss: "https://other.invalid", aud: crpcauthtesting.TestAudience},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			claims := map[string]any{"iss": tc.iss, "sub": name, "exp": validUntil()}
			if tc.aud != "" {
				claims["aud"] = tc.aud
			}

			code, _ := serve(t, ac, "Bearer "+signer.SignRaw(t, claims))
			require.Equal(t, http.StatusUnauthorized, code)

			logged := obs.FilterMessage("token audience mismatch").FilterField(zap.String("subject", name))
			if tc.mismatch {
				require.Equal(t, 1, logged.Len())
			} else {
				require.Zero(t, logged.Len())
			}
		})
	}
}

func TestWrapValidators(t *testing.T) {
	t.Parallel()

	jwksServer, signer := crpcauthtesting.NewJWKSServer(t, "")
	ac := setupWith(t, map[string]string{
		"STDCRPCAUTH_TOKEN_ISSUER":   jwksServer,
		"STDCRPCAUTH_TOKEN_AUDIENCE": crpcauthtesting.TestAudience,
	},
		stdcrpcauthfx.ProvideValidator(func() jwt.Validator { return jwt.ClaimValueIs("client_id", "c1") }),
		stdcrpcauthfx.ProvideValidator(func() jwt.Validator { return jwt.IsRequired("sid") }),
	)

	for name, tc := range map[string]struct {
		extra map[string]any
		code  int
	}{
		"passes every validator": {map[string]any{"client_id": "c1", "sid": "s1"}, http.StatusOK},
		"other client_id":        {map[string]any{"client_id": "c2", "sid": "s1"}, http.StatusUnauthorized},
		"no client_id":           {map[string]any{"sid": "s1"}, http.StatusUnauthorized},
		"no sid":                 {map[string]any{"client_id": "c1"}, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			claims := map[string]any{
				"iss": jwksServer, "aud": crpcauthtesting.TestAudience, "sub": "user_01", "exp": validUntil(),
			}
			maps.Copy(claims, tc.extra)

			code, _ := serve(t, ac, "Bearer "+signer.SignRaw(t, claims))
			require.Equal(t, tc.code, code)
		})
	}
}

func TestWrapPassThroughNonJWT(t *testing.T) {
	t.Parallel()

	jwksServer, signer := crpcauthtesting.NewJWKSServer(t, "")
	_, otherSigner := crpcauthtesting.NewJWKSServer(t, "")
	ac := setupWith(t, map[string]string{
		"STDCRPCAUTH_TOKEN_ISSUER":         jwksServer,
		"STDCRPCAUTH_TOKEN_AUDIENCE":       crpcauthtesting.TestAudience,
		"STDCRPCAUTH_PASS_THROUGH_NON_JWT": "true",
	})

	valid := map[string]any{"iss": jwksServer, "aud": crpcauthtesting.TestAudience, "sub": "user_01", "exp": validUntil()}

	for name, tc := range map[string]struct {
		auth    string
		code    int
		subject string
	}{
		"no header":            {"", http.StatusOK, ""},
		"API key":              {"Bearer ak_0193_ABCDEF", http.StatusOK, ""},
		"other scheme":         {"Basic dXNlcjpwYXNz", http.StatusOK, ""},
		"valid JWT":            {"Bearer " + signer.SignRaw(t, valid), http.StatusOK, "user_01"},
		"forged JWT":           {"Bearer aaa.bbb.ccc", http.StatusUnauthorized, ""},
		"JWT signed elsewhere": {"Bearer " + otherSigner.SignRaw(t, valid), http.StatusUnauthorized, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			code, claims := serve(t, ac, tc.auth)
			require.Equal(t, tc.code, code)
			require.Equal(t, tc.subject, claims.Subject)
		})
	}
}

func TestWrapPassThroughNonJWTWithScopes(t *testing.T) {
	t.Parallel()

	ac, signer := setupLocalWithEnv(t, map[string]string{
		"STDCRPCAUTH_PASS_THROUGH_NON_JWT": "true",
	})

	t.Run("no header skips the scope check", func(t *testing.T) {
		t.Parallel()

		code, claims := serve(t, ac, "")
		require.Equal(t, http.StatusOK, code)
		require.Empty(t, claims.Subject)
	})

	t.Run("JWT without the scope", func(t *testing.T) {
		t.Parallel()

		code, _ := serve(t, ac, "Bearer "+signer.Sign(t, "auth0|user123", []string{"other:write"}))
		require.Equal(t, http.StatusForbidden, code)
	})

	t.Run("JWT with the scope", func(t *testing.T) {
		t.Parallel()

		code, _ := serve(t, ac, "Bearer "+signer.Sign(t, "auth0|user123", []string{"system:read"}))
		require.Equal(t, http.StatusOK, code)
	})
}
