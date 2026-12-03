package sandbox

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUnknownEnumValuesAndFieldsPassThrough(t *testing.T) {
	raw := `{"id":"sess_9","status":"hibernating","stopReason":"evicted","region":"mars1",
		"timeout":90000,"createdAt":1700000000000,"somethingNew":{"a":1}}`
	var w wireSession
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		t.Fatalf("a response with unknown values must still decode: %v", err)
	}
	info := w.info()
	if info.Status != "hibernating" || info.StopReason != "evicted" || info.Region != "mars1" {
		t.Fatalf("unknown values were not preserved: %+v", info)
	}
	if info.Timeout != 90*time.Second {
		t.Fatalf("timeout=%v, want 90s", info.Timeout)
	}
	if !info.CreatedAt.Equal(time.UnixMilli(1700000000000)) {
		t.Fatalf("createdAt=%v", info.CreatedAt)
	}
	if !info.StoppedAt.IsZero() {
		t.Fatalf("an absent timestamp must be the zero time, got %v", info.StoppedAt)
	}
}

func TestSandboxInfoDecoding(t *testing.T) {
	raw := `{"name":"box","persistent":true,"status":"stopped","currentSessionId":"s",
		"createdAt":1,"updatedAt":2,"snapshotExpiration":0,
		"keepLastSnapshots":{"count":3,"expiration":60000,"deleteEvicted":true},
		"mounts":{"/a":{"drive":"d1","mode":"read-only"},"/b":{"drive":"d2"},"/c":{"drive":"d3","mode":"snapshot"}}}`
	var w wireSandbox
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		t.Fatal(err)
	}
	info := w.info()
	if info.SnapshotExpiration == nil || *info.SnapshotExpiration != 0 {
		t.Fatalf("a snapshot expiration of zero must be distinguishable from unset, got %v", info.SnapshotExpiration)
	}
	k := info.KeepLastSnapshots
	if k == nil || k.Count != 3 || *k.Expiration != time.Minute || !*k.DeleteEvicted {
		t.Fatalf("keepLastSnapshots=%+v", k)
	}
	want := map[string]Mount{
		"/a": {Drive: "d1", Mode: MountSnapshot},
		"/b": {Drive: "d2", Mode: MountReadWrite},
		"/c": {Drive: "d3", Mode: MountSnapshot},
	}
	if !reflect.DeepEqual(info.Mounts, want) {
		t.Fatalf("mounts=%+v, want %+v", info.Mounts, want)
	}
}

func TestNetworkPolicyRequestForms(t *testing.T) {
	body := "ok"
	tests := []struct {
		name   string
		policy *NetworkPolicy
		want   string
	}{
		{"allow all", AllowAll(), `{"mode":"allow-all"}`},
		{"deny all", DenyAll(), `{"mode":"deny-all"}`},
		{"domain list", &NetworkPolicy{Allow: []string{"a.com", "*.b.com"}}, `{"allow":["a.com","*.b.com"]}`},
		{"empty list denies everything", &NetworkPolicy{Allow: []string{}}, `{"allow":[]}`},
		{
			"subnets",
			&NetworkPolicy{Allow: []string{"a.com"}, Subnets: &NetworkPolicySubnets{Allow: []string{"10.0.0.0/8"}, Deny: []string{"10.1.0.0/16"}}},
			`{"allow":["a.com"],"subnets":{"allow":["10.0.0.0/8"],"deny":["10.1.0.0/16"]}}`,
		},
		{
			"rules, with plain domains folded in",
			&NetworkPolicy{
				Allow: []string{"plain.com"},
				Rules: map[string][]NetworkPolicyRule{
					"api.com": {{
						Match:     &NetworkPolicyMatch{Path: &NetworkPolicyMatcher{StartsWith: "/v1"}, Method: []string{"GET"}},
						Transform: []NetworkTransformer{{Headers: map[string]string{"Authorization": "Bearer x"}}},
					}},
					"fwd.com":  {{ForwardURL: "https://proxy.internal"}},
					"mock.com": {{Response: &NetworkPolicyResponse{StatusCode: 200, Body: &body, ContentType: "text/plain"}}},
				},
			},
			`{"allow":{"api.com":[{"match":{"path":{"startsWith":"/v1"},"method":["GET"]},"transform":[{"headers":{"Authorization":"Bearer x"}}]}],` +
				`"fwd.com":[{"forwardURL":"https://proxy.internal"}],` +
				`"mock.com":[{"response":{"statusCode":200,"body":"ok","contentType":"text/plain"}}],` +
				`"plain.com":[]}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.policy.Validate(); err != nil {
				t.Fatal(err)
			}
			if got := mustJSON(t, tt.policy); got != tt.want {
				t.Fatalf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestNetworkPolicyResponseForms(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want NetworkPolicy
	}{
		{"mode", `{"mode":"deny-all"}`, NetworkPolicy{Mode: NetworkDenyAll}},
		{"mode with extra fields", `{"mode":"allow-all","future":1}`, NetworkPolicy{Mode: NetworkAllowAll}},
		{"bare string", `"allow-all"`, NetworkPolicy{Mode: NetworkAllowAll}},
		{
			"legacy custom with domains and CIDRs",
			`{"mode":"custom","allowedDomains":["a.com"],"allowedCIDRs":["10.0.0.0/8"],"deniedCIDRs":["10.1.0.0/16"]}`,
			NetworkPolicy{Allow: []string{"a.com"}, Subnets: &NetworkPolicySubnets{Allow: []string{"10.0.0.0/8"}, Deny: []string{"10.1.0.0/16"}}},
		},
		{
			"legacy custom with rules redacts header values",
			`{"mode":"custom","allowedDomains":["a.com","api.com"],
			  "injectionRules":[{"domain":"api.com","headerNames":["Authorization"],"match":{"method":["GET"]}}],
			  "forwardRules":[{"domain":"fwd.com","forwardURL":"https://p"}]}`,
			NetworkPolicy{Rules: map[string][]NetworkPolicyRule{
				"a.com": {},
				"api.com": {{
					Match:     &NetworkPolicyMatch{Method: []string{"GET"}},
					Transform: []NetworkTransformer{{Headers: map[string]string{"Authorization": "<redacted>"}}},
				}},
				"fwd.com": {{ForwardURL: "https://p"}},
			}},
		},
		{"request form round trips", `{"allow":["a.com"]}`, NetworkPolicy{Allow: []string{"a.com"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got NetworkPolicy
			if err := json.Unmarshal([]byte(tt.raw), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestNetworkPolicyValidate(t *testing.T) {
	body := "x"
	rule := func(r NetworkPolicyRule) *NetworkPolicy {
		return &NetworkPolicy{Rules: map[string][]NetworkPolicyRule{"a.com": {r}}}
	}
	tests := []struct {
		name   string
		policy *NetworkPolicy
		want   string
	}{
		{"unknown mode", &NetworkPolicy{Mode: "custom"}, "unknown mode"},
		{"mode with allow", &NetworkPolicy{Mode: NetworkAllowAll, Allow: []string{"a.com"}}, "cannot be combined"},
		{"rule without an action", rule(NetworkPolicyRule{}), "must be provided"},
		{"rule with two actions", rule(NetworkPolicyRule{ForwardURL: "https://x", Transform: []NetworkTransformer{{}}}), "only one of"},
		{"status out of range", rule(NetworkPolicyRule{Response: &NetworkPolicyResponse{StatusCode: 100}}), "between 200 and 599"},
		{"body without content type", rule(NetworkPolicyRule{Response: &NetworkPolicyResponse{StatusCode: 200, Body: &body}}), "contentType must be provided"},
		{"body on 204", rule(NetworkPolicyRule{Response: &NetworkPolicyResponse{StatusCode: 204, Body: &body, ContentType: "text/plain"}}), "not allowed on status codes"},
		{"proxy-managed header", rule(NetworkPolicyRule{Response: &NetworkPolicyResponse{StatusCode: 200, Headers: map[string]string{"Content-Length": "1"}}}), "proxy-managed"},
		{"duplicate header names", rule(NetworkPolicyRule{Response: &NetworkPolicyResponse{StatusCode: 200, Headers: map[string]string{"X-A": "1", "x-a": "2"}}}), "duplicate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.policy.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

func TestParseNetworkPolicy(t *testing.T) {
	p, err := ParseNetworkPolicy([]byte(`"deny-all"`))
	if err != nil || p.Mode != NetworkDenyAll {
		t.Fatalf("got %+v, %v", p, err)
	}
	p, err = ParseNetworkPolicy([]byte(`{"allow":{"a.com":[{"forwardURL":"https://x"}]},"subnets":{"deny":["10.0.0.0/8"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Rules["a.com"][0].ForwardURL != "https://x" || p.Subnets.Deny[0] != "10.0.0.0/8" {
		t.Fatalf("got %+v", p)
	}
	for name, raw := range map[string]string{
		"unknown top-level key": `{"allow":["a.com"],"alow":[]}`,
		"unknown rule key":      `{"allow":{"a.com":[{"forwardURL":"https://x","retries":3}]}}`,
		"unknown mode string":   `"allow-some"`,
		"invalid rule":          `{"allow":{"a.com":[{}]}}`,
	} {
		if _, err := ParseNetworkPolicy([]byte(raw)); err == nil {
			t.Errorf("%s: want an error for %s", name, raw)
		}
	}
}

func TestPersistenceWire(t *testing.T) {
	for p, want := range map[Persistence]string{
		PersistenceDefault: "null", PersistenceOff: "false", PersistenceOn: "true", PersistenceProcesses: `"processes"`,
	} {
		if got := mustJSON(t, p.wire()); got != want {
			t.Errorf("%d: got %s, want %s", p, got, want)
		}
	}
}
