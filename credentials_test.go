package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func jwt(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(payload) + "." + enc([]byte("sig"))
}

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolveCredentials(t *testing.T) {
	oidc := jwt(t, map[string]any{"owner_id": "team_oidc", "project_id": "prj_oidc", "exp": 4102444800})
	tests := []struct {
		name     string
		explicit *Credentials
		auth     bool
		env      map[string]string
		want     Credentials
		wantErr  string
		noCreds  bool
	}{
		{
			name:     "explicit wins over the environment",
			explicit: &Credentials{Token: "t", TeamID: "team", ProjectID: "prj"},
			env:      map[string]string{"VERCEL_OIDC_TOKEN": oidc},
			want:     Credentials{Token: "t", TeamID: "team", ProjectID: "prj"},
		},
		{
			name:     "partial explicit names what is missing",
			explicit: &Credentials{Token: "t"},
			wantErr:  "TeamID, ProjectID",
		},
		{
			name:     "token is optional with auth headers",
			explicit: &Credentials{TeamID: "team", ProjectID: "prj"},
			auth:     true,
			want:     Credentials{TeamID: "team", ProjectID: "prj"},
		},
		{
			name:     "token is required without auth headers",
			explicit: &Credentials{TeamID: "team", ProjectID: "prj"},
			wantErr:  "Token",
		},
		{
			name: "OIDC token supplies team and project",
			env:  map[string]string{"VERCEL_OIDC_TOKEN": oidc, "VERCEL_TOKEN": "pat", "VERCEL_ORG_ID": "o", "VERCEL_PROJECT_ID": "p"},
			want: Credentials{Token: oidc, TeamID: "team_oidc", ProjectID: "prj_oidc"},
		},
		{
			name:    "malformed OIDC token is rejected",
			env:     map[string]string{"VERCEL_OIDC_TOKEN": "not-a-jwt"},
			wantErr: "invalid VERCEL_OIDC_TOKEN",
		},
		{
			name: "access token with VERCEL_ORG_ID",
			env:  map[string]string{"VERCEL_TOKEN": "pat", "VERCEL_ORG_ID": "org", "VERCEL_PROJECT_ID": "prj"},
			want: Credentials{Token: "pat", TeamID: "org", ProjectID: "prj"},
		},
		{
			name: "access token with VERCEL_TEAM_ID",
			env:  map[string]string{"VERCEL_TOKEN": "pat", "VERCEL_TEAM_ID": "team", "VERCEL_PROJECT_ID": "prj"},
			want: Credentials{Token: "pat", TeamID: "team", ProjectID: "prj"},
		},
		{
			name:    "incomplete environment",
			env:     map[string]string{"VERCEL_TOKEN": "pat"},
			noCreds: true,
		},
		{name: "nothing at all", noCreds: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveCredentials(tt.explicit, tt.auth, env(tt.env))
			switch {
			case tt.noCreds:
				if !errors.Is(err, ErrNoCredentials) {
					t.Fatalf("got %v, want ErrNoCredentials", err)
				}
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got %v, want an error containing %q", err, tt.wantErr)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if got != tt.want {
					t.Fatalf("got %+v, want %+v", got, tt.want)
				}
			}
		})
	}
}

func TestTokenSourceRefreshesExpiringOIDCToken(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	old := jwt(t, map[string]any{"owner_id": "team_a", "project_id": "prj", "exp": now.Add(2 * time.Minute).Unix()})
	fresh := jwt(t, map[string]any{"owner_id": "team_b", "project_id": "prj", "exp": now.Add(time.Hour).Unix()})

	vars := map[string]string{"VERCEL_OIDC_TOKEN": old}
	ts := newTokenSource(Credentials{Token: old, TeamID: "ignored"}, true, env(vars))
	ts.now = func() time.Time { return now }

	if tok, team := ts.current(); tok != old || team != "team_a" {
		t.Fatalf("before refresh: token changed or team=%q, want the JWT's owner team_a", team)
	}
	vars["VERCEL_OIDC_TOKEN"] = fresh
	if tok, team := ts.current(); tok != fresh || team != "team_b" {
		t.Fatalf("after refresh: got team=%q, want the fresh token and team_b", team)
	}
}

func TestTokenSourceLeavesFreshAndPlainTokensAlone(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	valid := jwt(t, map[string]any{"owner_id": "team_a", "project_id": "prj", "exp": now.Add(time.Hour).Unix()})
	other := jwt(t, map[string]any{"owner_id": "team_b", "project_id": "prj", "exp": now.Add(2 * time.Hour).Unix()})

	ts := newTokenSource(Credentials{Token: valid, TeamID: "x"}, true, env(map[string]string{"VERCEL_OIDC_TOKEN": other}))
	ts.now = func() time.Time { return now }
	if tok, _ := ts.current(); tok != valid {
		t.Fatal("a token far from expiry must not be swapped")
	}

	plain := newTokenSource(Credentials{Token: "pat", TeamID: "team"}, true, env(map[string]string{"VERCEL_OIDC_TOKEN": other}))
	if tok, team := plain.current(); tok != "pat" || team != "team" {
		t.Fatalf("a personal access token must be used as given, got %q %q", tok, team)
	}
}
