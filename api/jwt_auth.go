package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// JWTAuth lets a request through when somebody has signed in, and puts who it
// is into its context. Until there is a first user it only lets the setup
// through (see withOpenMode).
func JWTAuth(us *UserStore) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isPublicCapabilitiesRequest(r) || isDataPlaneBlobRequest(r) || hasClaims(r) {
				next.ServeHTTP(w, r)
				return
			}
			// A count that cannot be established is not zero: answering
			// "unconfigured" to a database outage would drop authentication
			// on a live system.
			users, err := us.UserCountErr()
			switch {
			case err != nil:
				refuseForOutage(w, err)
			case users == 0:
				serveOpenMode(next, w, r)
			case authenticatesItself(r):
				next.ServeHTTP(w, r)
			case strings.HasPrefix(r.URL.Path, "/api/invites/"):
				next.ServeHTTP(w, r.WithContext(us.contextWithOptionalClaims(r)))
			case isWebSocket(r) && !webSocketOriginAllowed(r):
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin not allowed"})
			default:
				us.serveSignedIn(next, w, r)
			}
		})
	}
}

// hasClaims reports whether something before JWTAuth has authenticated the
// request: a static API key (APIKeyAuth). That is a complete identity, which
// no user has to exist for either.
func hasClaims(r *http.Request) bool { return r.Context().Value("claims") != nil }

// serveOpenMode answers a request on a server without users. It marks what it
// lets through as deliberately unauthenticated: HasPermission used to infer
// that from the absence of claims, which is also what a request that never met
// this middleware looks like, so a server started without JWTAuth answered
// permission-gated routes to anyone.
func serveOpenMode(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") && !strings.HasPrefix(r.URL.Path, "/api/auth/") {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "system requires initial setup — create an admin user first"})
		return
	}
	next.ServeHTTP(w, r.WithContext(withOpenMode(r.Context())))
}

// authenticatesItself reports whether the request needs no session: it is not
// for the API, it is how somebody gets a session, or its handler has another
// way to know who sent it.
func authenticatesItself(r *http.Request) bool {
	path := r.URL.Path
	switch path {
	case "/api/auth/login", "/api/auth/logout", "/api/auth/setup", "/api/auth/signup", "/api/auth/methods":
		return true
	}
	return !strings.HasPrefix(path, "/api/") ||
		strings.HasPrefix(path, "/api/auth/oauth/") || // redirects of a sign-in
		strings.HasPrefix(path, "/api/workers/") || // the token of a work pool
		strings.HasPrefix(path, "/api/samples/") || // public
		isWebhookTriggerRequest(r) // a token of its own
}

func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// webSocketOriginAllowed checks the page that opens a socket against
// BROKOLI_CORS_ORIGINS, which a browser does not do for sockets.
func webSocketOriginAllowed(r *http.Request) bool {
	origin, allowed := r.Header.Get("Origin"), os.Getenv("BROKOLI_CORS_ORIGINS")
	if origin == "" || allowed == "" || allowed == "*" {
		return true
	}
	return slices.ContainsFunc(strings.Split(allowed, ","), func(o string) bool {
		return strings.TrimSpace(o) == origin
	})
}

// serveSignedIn lets the request through as the one whose token it carries.
func (us *UserStore) serveSignedIn(next http.Handler, w http.ResponseWriter, r *http.Request) {
	claims, err := us.authenticate(requestToken(r))
	switch {
	case errors.Is(err, errSessionUnavailable):
		refuseForOutage(w, err)
	case err != nil:
		oauthAuthenticate(w, r)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
	default:
		next.ServeHTTP(w, r.WithContext(contextSignedIn(r.Context(), claims)))
	}
}

// refuseForOutage refuses a request because the database could not say who
// sent it. A 401 would sign the person out.
func refuseForOutage(w http.ResponseWriter, err error) {
	log.Printf("auth: refusing request: %v", err)
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "authentication is temporarily unavailable"})
}

// requestToken returns the token of the Authorization header, or else of the
// session cookie, or "".
func requestToken(r *http.Request) string {
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && token != "" {
		return token
	}
	if cookie, err := r.Cookie("brokoli_session"); err == nil {
		return cookie.Value
	}
	return ""
}

// The refusals of a token, in the words that the client gets.
var (
	errNoToken      = errors.New("authentication required")
	errBadToken     = errors.New("invalid token")
	errAgentToken   = errors.New("invalid, expired or revoked agent token")
	errAccessToken  = errors.New("invalid, expired or revoked access token")
	errNotOAuthUser = errors.New("not an enabled person, or not an enabled agent of theirs")
)

// authenticate returns the claims of a token of any kind. Its error is either
// errSessionUnavailable or a refusal.
func (us *UserStore) authenticate(token string) (*jwt.MapClaims, error) {
	switch {
	case token == "":
		return nil, errNoToken
	case strings.HasPrefix(token, AgentTokenPrefix):
		return us.agentTokenClaims(token)
	case strings.HasPrefix(token, OAuthAccessTokenPrefix):
		return us.oauthTokenClaims(token)
	}
	return us.authenticateSession(token)
}

// authenticateSession is authenticate for a session, or for a token that only
// an extension knows.
func (us *UserStore) authenticateSession(token string) (*jwt.MapClaims, error) {
	claims, err := us.parseSession(token)
	if err == nil {
		return claims, nil
	}
	if BearerTokenResolverFunc != nil {
		if claims, ok := BearerTokenResolverFunc(token); ok && claims != nil {
			return claims, nil
		}
	}
	if errors.Is(err, errSessionUnavailable) {
		return nil, err
	}
	return nil, errBadToken
}

// contextSignedIn puts claims into the context, and their organization, which
// keeps the data of tenants apart. Claims from before they named one get it.
func contextSignedIn(ctx context.Context, claims *jwt.MapClaims) context.Context {
	orgID, _ := (*claims)["org_id"].(string)
	if orgID == "" && OrgResolverFunc != nil {
		if sub, ok := (*claims)["sub"].(string); ok {
			orgID = OrgResolverFunc(sub)
		}
	}
	ctx = contextWithClaims(ctx, claims)
	if orgID != "" {
		(*claims)["org_id"] = orgID
		ctx = context.WithValue(ctx, OrgIDContextKey{}, orgID)
	}
	return ctx
}

// contextWithOptionalClaims attaches a session to a request that does not
// require one: an invite can be read by somebody without an account, but who
// accepts it matters. People who sign in with GitHub or Google have no password
// to fall back on, so without this they could not accept one at all.
//
// A session that is not good counts as none, because the page must keep working
// for somebody whose old session has expired.
func (us *UserStore) contextWithOptionalClaims(r *http.Request) context.Context {
	token := requestToken(r)
	if token == "" {
		return r.Context()
	}
	claims, err := us.authenticateSession(token)
	if err != nil {
		return r.Context()
	}
	return contextSignedIn(r.Context(), claims)
}
