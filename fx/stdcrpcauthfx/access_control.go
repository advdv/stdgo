// Package stdcrpcauthfx provides ConnectRPC authentication and authorization via OIDC/JWKS.
package stdcrpcauthfx

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/authn"
	"github.com/advdv/stdgo/stdfx"
	"github.com/cockroachdb/errors"
	"github.com/lestrrat-go/httprc/v3"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/lestrrat-go/jwx/v3/jwt"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// Config holds the OIDC configuration read from environment variables.
type Config struct {
	TokenIssuer string `env:"TOKEN_ISSUER,required"`
	// TokenAudience is the aud claim every token must carry. Issuers that
	// add no aud by default can be configured to: WorkOS, for example, with
	// a JWT template that sets "aud".
	TokenAudience string `env:"TOKEN_AUDIENCE,required"`
	// TenantClaim is the JWT claim path from which to read an opaque tenant
	// identifier (e.g. "https://example.com/org_id" for an Auth0 namespaced
	// custom claim, or "tenant_id" for a flat claim). When empty, no tenant
	// is extracted and Claims.TenantID is left blank. The semantics of the
	// value are owned by the consuming application; this package treats it
	// as an opaque string.
	TenantClaim string `env:"TENANT_CLAIM"`
	// JWKSURL is where the signing keys are fetched from. When empty, it is
	// "<TokenIssuer>/.well-known/jwks.json". WorkOS, for example, serves them
	// at "https://<auth domain>/sso/jwks/<client ID>".
	JWKSURL string `env:"JWKS_URL"`
	// PassThroughNonJWT lets a request without a bearer token, or with one
	// that is not a JWT (such as an API key), through Wrap without claims and
	// without a scope check, for a later layer to authenticate. A bearer token
	// that is a JWT but fails verification is still rejected.
	PassThroughNonJWT bool `env:"PASS_THROUGH_NON_JWT"`
}

// Claims holds the authentication information extracted from a JWT.
type Claims struct {
	Subject string
	Scopes  []string
	// TenantID is the opaque tenant identifier read from the JWT claim path
	// configured via Config.TenantClaim. It is empty when TenantClaim is not
	// configured or the token does not carry the configured claim. The value
	// is treated as opaque by this package; the consuming application owns
	// its semantics (Auth0 org_id, Cognito custom:tenant, etc).
	TenantID string
}

// ClaimsFromContext retrieves the claims stored by the auth middleware.
func ClaimsFromContext(ctx context.Context) Claims {
	claims, _ := authn.GetInfo(ctx).(Claims)

	return claims
}

// ScopeResolver resolves the required scope for a ConnectRPC procedure.
type ScopeResolver interface {
	RequiredScope(procedure string) (string, error)
}

// protoExtensionScopeResolver resolves scopes by reading a string-typed protobuf
// method option extension and combining it with the lowercased service name.
type protoExtensionScopeResolver struct {
	ext protoreflect.ExtensionType
}

func (r *protoExtensionScopeResolver) RequiredScope(procedure string) (string, error) {
	fullName := strings.TrimPrefix(procedure, "/")
	fullName = strings.Replace(fullName, "/", ".", 1)

	desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(fullName))
	if err != nil {
		return "", errors.Wrapf(err, "find descriptor for %q", fullName)
	}

	methodDesc, ok := desc.(protoreflect.MethodDescriptor)
	if !ok {
		return "", errors.Newf("%q is not a method descriptor", fullName)
	}

	opts, ok := methodDesc.Options().(*descriptorpb.MethodOptions)
	if !ok || opts == nil {
		return "", errors.Newf("method %q has no options", fullName)
	}

	if !proto.HasExtension(opts, r.ext) {
		return "", errors.Newf("method %q is missing required scope extension", fullName)
	}

	permission, ok := proto.GetExtension(opts, r.ext).(string)
	if !ok {
		return "", errors.Newf("method %q: scope extension is not a string", fullName)
	}

	name := string(methodDesc.Parent().Name())
	name = strings.TrimSuffix(name, "Service")

	return strings.ToLower(name) + ":" + permission, nil
}

// ProtoExtensionScope returns an fx.Option that provides a ScopeResolver backed
// by the given protobuf method option extension type.
func ProtoExtensionScope(ext protoreflect.ExtensionType) fx.Option {
	return fx.Provide(func() ScopeResolver {
		return &protoExtensionScopeResolver{ext: ext}
	})
}

// ProvideValidator returns an fx.Option that provides the jwt.Validator that
// constructor builds, which every token must pass besides the signature,
// issuer, audience, and expiry checks, such as a check of an issuer-specific
// claim.
func ProvideValidator(constructor any) fx.Option {
	return fx.Provide(fx.Annotate(constructor,
		fx.As(new(jwt.Validator)),
		fx.ResultTags(`group:"stdcrpcauth.validators"`)))
}

// AccessControl holds all auth state: JWKS cache, config, and the authn middleware.
type AccessControl struct {
	config        Config
	logs          *zap.Logger
	cancel        context.CancelFunc
	clock         jwt.Clock
	scopeResolver ScopeResolver
	validators    []jwt.Validator

	tokens struct {
		set jwk.CachedSet
	}

	middleware *authn.Middleware
}

// Wrap returns an HTTP handler that authenticates and authorizes requests.
// Without a ScopeResolver, it checks no scopes, and only authenticates.
func (ac *AccessControl) Wrap(handler http.Handler) http.Handler {
	return ac.middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		passedThrough := ac.config.PassThroughNonJWT && authn.GetInfo(r.Context()) == nil

		procedure, ok := authn.InferProcedure(r.URL)
		if !ok || ac.scopeResolver == nil || passedThrough {
			handler.ServeHTTP(w, r)

			return
		}

		requiredScope, err := ac.scopeResolver.RequiredScope(procedure)
		if err != nil {
			ac.logs.Error("failed to look up required scope", zap.String("procedure", procedure), zap.Error(err))
			http.Error(w, "internal error", http.StatusInternalServerError)

			return
		}

		claims := ClaimsFromContext(r.Context())
		if !slices.Contains(claims.Scopes, requiredScope) {
			ac.logs.Warn("insufficient scope",
				zap.String("procedure", procedure),
				zap.String("required", requiredScope),
				zap.Strings("provided", claims.Scopes))
			http.Error(w, "insufficient scope", http.StatusForbidden)

			return
		}

		handler.ServeHTTP(w, r)
	}))
}

// Start initializes the JWKS cache and fetches the initial key set.
func (ac *AccessControl) Start(ctx context.Context) (err error) {
	jwksURL := ac.config.JWKSURL
	if jwksURL == "" {
		jwksURL = strings.TrimSuffix(ac.config.TokenIssuer, "/") + "/.well-known/jwks.json"
	}

	cacheCtx, cancel := context.WithCancel(context.Background())

	defer func() {
		if err != nil {
			cancel()
		}
	}()

	//nolint:contextcheck // cacheCtx is intentionally detached from the start context
	cache, err := jwk.NewCache(cacheCtx, httprc.NewClient())
	if err != nil {
		return errors.Wrap(err, "create JWKS cache")
	}

	err = cache.Register(ctx, jwksURL)
	if err != nil {
		return errors.Wrapf(err, "register JWKS URL %q", jwksURL)
	}

	resource, err := cache.LookupResource(ctx, jwksURL)
	if err != nil {
		return errors.Wrapf(err, "lookup JWKS resource %q", jwksURL)
	}

	ac.tokens.set = jwk.NewCachedSet(resource)
	ac.cancel = cancel

	ac.logs.Info("JWKS cache initialized",
		zap.String("jwks_url", jwksURL),
		zap.String("issuer", ac.config.TokenIssuer),
		zap.String("audience", ac.config.TokenAudience))

	return nil
}

// Stop cancels the JWKS cache background refresh.
func (ac *AccessControl) Stop(_ context.Context) error {
	ac.cancel()

	return nil
}

// looksLikeJWT reports whether token has a JWS compact form's three non-empty parts.
func looksLikeJWT(token string) bool {
	parts := strings.Split(token, ".")

	return len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != ""
}

// authenticate is the authn.AuthFunc that verifies the JWT and extracts claims.
func (ac *AccessControl) authenticate(_ context.Context, req *http.Request) (any, error) {
	token, ok := authn.BearerToken(req)
	if ac.config.PassThroughNonJWT && (!ok || !looksLikeJWT(token)) {
		return nil, nil //nolint:nilnil // authn passes nil info through without claims
	}
	if !ok {
		return nil, authn.Errorf("missing bearer token")
	}

	opts := []jwt.ParseOption{
		jwt.WithKeySet(ac.tokens.set),
		jwt.WithIssuer(ac.config.TokenIssuer),
		jwt.WithAudience(ac.config.TokenAudience),
		jwt.WithClock(ac.clock),
	}
	for _, v := range ac.validators {
		opts = append(opts, jwt.WithValidator(v))
	}

	tok, err := jwt.Parse([]byte(token), opts...)
	if errors.Is(err, jwt.InvalidAudienceError()) {
		// A validly signed token for another audience may be a replay attempt,
		// so it is logged apart from other failures. The signature is verified
		// before claims are validated, so reading them unverified is safe here.
		fields := []zap.Field{zap.Error(err), zap.String("expected_audience", ac.config.TokenAudience)}
		if raw, perr := jwt.ParseInsecure([]byte(token)); perr == nil {
			iss, _ := raw.Issuer()
			aud, _ := raw.Audience()
			sub, _ := raw.Subject()
			fields = append(fields, zap.String("issuer", iss), zap.Strings("audience", aud), zap.String("subject", sub))
		}

		ac.logs.Warn("token audience mismatch", fields...)

		return nil, authn.Errorf("invalid token: %v", err)
	}
	if err != nil {
		ac.logs.Warn("JWT validation failed", zap.Error(err))

		return nil, authn.Errorf("invalid token: %v", err)
	}

	var scopeStr string

	_ = tok.Get("scope", &scopeStr)

	scopes := strings.Fields(scopeStr)

	var rawPermissions any
	if err := tok.Get("permissions", &rawPermissions); err == nil {
		if perms, ok := rawPermissions.([]any); ok {
			for _, p := range perms {
				if s, ok := p.(string); ok {
					scopes = append(scopes, s)
				}
			}
		}
	}
	scopes = uniqStrings(scopes)

	sub, _ := tok.Subject()

	var tenantID string
	if ac.config.TenantClaim != "" {
		// Best-effort: a missing claim is not an authentication error.
		// Whether absent tenancy is acceptable is a consumer decision.
		_ = tok.Get(ac.config.TenantClaim, &tenantID)
	}

	logFields := []zap.Field{
		zap.String("subject", sub),
		zap.Strings("scopes", scopes),
	}
	if tenantID != "" {
		logFields = append(logFields, zap.String("tenant_id", tenantID))
	}

	ac.logs.Info("authenticated request", logFields...)

	return Claims{Subject: sub, Scopes: scopes, TenantID: tenantID}, nil
}

// Params holds the dependencies for constructing AccessControl.
type Params struct {
	fx.In
	fx.Lifecycle

	Logs          *zap.Logger
	Config        Config
	ScopeResolver ScopeResolver   `optional:"true"`
	Clock         jwt.Clock       `optional:"true"`
	Validators    []jwt.Validator `group:"stdcrpcauth.validators"`
}

// Result holds the components produced by this module.
type Result struct {
	fx.Out

	AccessControl *AccessControl
}

// New constructs a new AccessControl and registers its lifecycle hooks.
func New(params Params) (Result, error) {
	clock := params.Clock
	if clock == nil {
		clock = jwt.ClockFunc(time.Now)
	}

	accessControl := &AccessControl{
		config:        params.Config,
		logs:          params.Logs,
		clock:         clock,
		scopeResolver: params.ScopeResolver,
		validators:    params.Validators,
	}

	accessControl.middleware = authn.NewMiddleware(accessControl.authenticate)

	params.Append(fx.Hook{
		OnStart: accessControl.Start,
		OnStop:  accessControl.Stop,
	})

	return Result{AccessControl: accessControl}, nil
}

// uniqStrings returns a new slice with duplicates removed, preserving the
// first occurrence order of each element.
func uniqStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))

	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}

		seen[s] = struct{}{}
		out = append(out, s)
	}

	return out
}

// Provide returns an fx.Option that wires the stdauth module with config from
// the environment. Like the other stdgo fx modules it reads its configuration
// from environment variables prefixed with STDCRPCAUTH_ (e.g.
// STDCRPCAUTH_TOKEN_ISSUER, STDCRPCAUTH_TOKEN_AUDIENCE, STDCRPCAUTH_TENANT_CLAIM,
// STDCRPCAUTH_JWKS_URL, STDCRPCAUTH_PASS_THROUGH_NON_JWT).
func Provide() fx.Option {
	return stdfx.ZapEnvCfgModule[Config]("stdcrpcauth", New)
}
