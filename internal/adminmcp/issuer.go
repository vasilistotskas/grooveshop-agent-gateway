package adminmcp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/storefront"
)

// issuerScopesTTL is how long a pod keeps the staff issuer's scope list:
// a scope Django adds is asked for within it, with no gateway release.
const issuerScopesTTL = 5 * time.Minute

// StaffIssuer is Django's staff OAuth issuer on the platform's connect
// host (config StaffConnectHost): the authorization server /mcp/admin
// names, and the source of the scopes a client asks it for. Those are
// its RFC 8414 metadata's scopes_supported (Django's
// STAFF_CLIENT_SCOPES), read in the cluster and kept for
// issuerScopesTTL; the gateway holds no list of its own.
type StaffIssuer struct {
	dj   *django.Client
	host string

	mu      sync.Mutex
	scopes  []string
	expires time.Time
	flight  singleflight.Group
}

// NewStaffIssuer is the staff issuer served on connectHost.
func NewStaffIssuer(dj *django.Client, connectHost string) *StaffIssuer {
	return &StaffIssuer{dj: dj, host: connectHost}
}

// Origin is the issuer's URL, as /mcp/admin's metadata names it.
func (s *StaffIssuer) Origin() string {
	return storefront.Origin(s.host)
}

// offlineAccess is OpenID Connect's scope for a refresh token (OIDC Core
// 1.0, section 11). The issuer offers it, but a refresh token is no
// resource requirement, so a protected resource SHOULD NOT name it in its
// challenge or its scopes_supported; a client adds it itself when the
// issuer lists it (MCP 2026-07-28, basic/authorization, "Refresh Tokens").
const offlineAccess = "offline_access"

// errNoScopes: the issuer published no scope /mcp/admin can name, so a
// client would be sent to consent to nothing.
var errNoScopes = errors.New("adminmcp: the staff issuer publishes no scopes")

// Scopes are the scopes a staff client asks for to use /mcp/admin: the
// issuer's, in Django's order, less offlineAccess. Concurrent reads after
// the list expired share one fetch, which outlives a caller that gives up
// but ends at the shutdown cut.
func (s *StaffIssuer) Scopes(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	if s.scopes != nil && time.Now().Before(s.expires) {
		scopes := s.scopes
		s.mu.Unlock()
		return scopes, nil
	}
	s.mu.Unlock()
	v, err, _ := s.flight.Do("scopes", func() (any, error) {
		fetchCtx, stop := httpmw.UntilShutdown(context.WithoutCancel(ctx))
		defer stop()
		offered, err := s.dj.StaffIssuerScopes(fetchCtx, s.host)
		if err != nil {
			return nil, err
		}
		scopes := slices.DeleteFunc(offered, func(scope string) bool {
			return scope == offlineAccess
		})
		if len(scopes) == 0 {
			return nil, errNoScopes
		}
		s.mu.Lock()
		s.scopes, s.expires = scopes, time.Now().Add(issuerScopesTTL)
		s.mu.Unlock()
		return scopes, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]string), nil
}

// refuseWithoutScopes answers a request that needed the issuer's scopes
// when they could not be read: the store is unavailable for now.
func refuseWithoutScopes(
	w http.ResponseWriter, r *http.Request, log *slog.Logger, err error,
) {
	if !errors.Is(err, context.Canceled) {
		log.ErrorContext(r.Context(), "staff issuer scopes unavailable",
			slog.String(mcptool.KeyServer, mcptool.ServerAdmin),
			slog.String("error", err.Error()))
	}
	httpmw.WriteJSONError(w, http.StatusServiceUnavailable,
		"store temporarily unavailable")
}
