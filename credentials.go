package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Credentials identify the caller to the Vercel API.
type Credentials struct {
	// Token is a Vercel OIDC token or a personal access token.
	Token string
	// TeamID is the team that owns the sandboxes.
	TeamID string
	// ProjectID is the project sandbox operations are associated with.
	ProjectID string
}

// tokenRefreshBuffer is how close to expiry an OIDC token is re-read from the
// environment.
const tokenRefreshBuffer = 5 * time.Minute

type oidcClaims struct {
	OwnerID   string   `json:"owner_id"`
	ProjectID string   `json:"project_id"`
	Exp       *float64 `json:"exp"`
}

// decodeOIDC reads the claims of a Vercel OIDC token without verifying it.
// It reports false for anything that is not a JWT carrying an owner_id.
func decodeOIDC(token string) (oidcClaims, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return oidcClaims{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return oidcClaims{}, false
	}
	var claims oidcClaims
	if json.Unmarshal(payload, &claims) != nil || claims.OwnerID == "" {
		return oidcClaims{}, false
	}
	return claims, true
}

func (c oidcClaims) expiry() time.Time {
	if c.Exp == nil {
		return time.Time{}
	}
	return time.Unix(int64(*c.Exp), 0)
}

// resolveCredentials picks credentials in this order: explicit, then
// VERCEL_OIDC_TOKEN, then VERCEL_TOKEN with VERCEL_ORG_ID (or VERCEL_TEAM_ID)
// and VERCEL_PROJECT_ID.
func resolveCredentials(explicit *Credentials, hasAuthHeaders bool, getenv func(string) string) (Credentials, error) {
	if explicit != nil && *explicit != (Credentials{}) {
		var missing []string
		if explicit.Token == "" && !hasAuthHeaders {
			missing = append(missing, "Token")
		}
		if explicit.TeamID == "" {
			missing = append(missing, "TeamID")
		}
		if explicit.ProjectID == "" {
			missing = append(missing, "ProjectID")
		}
		if len(missing) > 0 {
			return Credentials{}, fmt.Errorf("sandbox: missing credentials to access the Vercel API: %s", strings.Join(missing, ", "))
		}
		return *explicit, nil
	}

	if token := getenv("VERCEL_OIDC_TOKEN"); token != "" {
		claims, ok := decodeOIDC(token)
		if !ok || claims.ProjectID == "" {
			return Credentials{}, fmt.Errorf("sandbox: invalid VERCEL_OIDC_TOKEN: expected a JWT with owner_id and project_id claims")
		}
		return Credentials{Token: token, TeamID: claims.OwnerID, ProjectID: claims.ProjectID}, nil
	}

	token := getenv("VERCEL_TOKEN")
	teamID := getenv("VERCEL_ORG_ID")
	if teamID == "" {
		teamID = getenv("VERCEL_TEAM_ID")
	}
	projectID := getenv("VERCEL_PROJECT_ID")
	if token != "" && teamID != "" && projectID != "" {
		return Credentials{Token: token, TeamID: teamID, ProjectID: projectID}, nil
	}

	return Credentials{}, fmt.Errorf("%w: pass Credentials, set VERCEL_OIDC_TOKEN (run `vercel link` then `vercel env pull`), "+
		"or set VERCEL_TOKEN, VERCEL_ORG_ID and VERCEL_PROJECT_ID", ErrNoCredentials)
}

// tokenSource holds the token and team in use. When the token is an OIDC
// token close to expiry it re-reads VERCEL_OIDC_TOKEN, so a process whose
// environment is refreshed keeps working.
type tokenSource struct {
	mu      sync.Mutex
	token   string
	teamID  string
	isOIDC  bool
	expires time.Time // zero when unknown
	getenv  func(string) string
	now     func() time.Time
}

func newTokenSource(creds Credentials, useOIDC bool, getenv func(string) string) *tokenSource {
	ts := &tokenSource{token: creds.Token, teamID: creds.TeamID, getenv: getenv, now: time.Now}
	if !useOIDC {
		return ts
	}
	if claims, ok := decodeOIDC(creds.Token); ok {
		ts.isOIDC = true
		ts.teamID = claims.OwnerID
		ts.expires = claims.expiry()
	}
	return ts
}

// current returns the token and team to use for the next request.
func (ts *tokenSource) current() (token, teamID string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.isOIDC && (ts.expires.IsZero() || ts.expires.Sub(ts.now()) <= tokenRefreshBuffer) {
		if fresh := ts.getenv("VERCEL_OIDC_TOKEN"); fresh != "" && fresh != ts.token {
			if claims, ok := decodeOIDC(fresh); ok {
				ts.token = fresh
				ts.teamID = claims.OwnerID
				ts.expires = claims.expiry()
			}
		}
	}
	return ts.token, ts.teamID
}
