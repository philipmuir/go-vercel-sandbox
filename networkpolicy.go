package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// NetworkPolicyMode selects one of the two blanket policies.
type NetworkPolicyMode string

const (
	NetworkAllowAll NetworkPolicyMode = "allow-all"
	NetworkDenyAll  NetworkPolicyMode = "deny-all"
)

// NetworkPolicy controls what a sandbox may reach over the network.
//
// Set Mode for a blanket policy, or leave it empty and list what is allowed:
// Allow for plain domains, Rules for domains with per-request rules, and
// Subnets for CIDR ranges. A policy with nothing allowed denies everything.
type NetworkPolicy struct {
	// Mode, when set, must be the only field set.
	Mode NetworkPolicyMode
	// Allow lists domains the sandbox may reach. Wildcards such as
	// "*.example.com" are accepted.
	Allow []string
	// Rules maps a domain to rules applied to requests for it. A domain with
	// rules is allowed; it need not also appear in Allow.
	Rules map[string][]NetworkPolicyRule
	// Subnets allows or denies CIDR ranges.
	Subnets *NetworkPolicySubnets
}

// AllowAll returns the policy that permits all traffic.
func AllowAll() *NetworkPolicy { return &NetworkPolicy{Mode: NetworkAllowAll} }

// DenyAll returns the policy that blocks all traffic.
func DenyAll() *NetworkPolicy { return &NetworkPolicy{Mode: NetworkDenyAll} }

// NetworkPolicySubnets lists CIDR ranges. Deny takes precedence over Allow.
type NetworkPolicySubnets struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// NetworkPolicyRule acts on requests to a domain. Exactly one of Transform,
// ForwardURL and Response must be set.
type NetworkPolicyRule struct {
	// Match limits the rule to matching requests. Nil matches every request.
	Match *NetworkPolicyMatch `json:"match,omitempty"`
	// Transform rewrites the request, for example to inject a secret header.
	Transform []NetworkTransformer `json:"transform,omitempty"`
	// ForwardURL sends the request to another URL.
	ForwardURL string `json:"forwardURL,omitempty"`
	// Response answers the request directly without contacting the domain.
	Response *NetworkPolicyResponse `json:"response,omitempty"`
}

// NetworkTransformer changes a request before it leaves the sandbox.
type NetworkTransformer struct {
	// Headers are set on the request. Values read back from the API are
	// replaced with "<redacted>".
	Headers map[string]string `json:"headers,omitempty"`
}

// NetworkPolicyMatcher matches a string. Set one field.
type NetworkPolicyMatcher struct {
	Exact      string `json:"exact,omitempty"`
	StartsWith string `json:"startsWith,omitempty"`
	Regex      string `json:"regex,omitempty"`
}

// NetworkPolicyKeyValueMatcher matches a header or query-string entry.
type NetworkPolicyKeyValueMatcher struct {
	Key   *NetworkPolicyMatcher `json:"key,omitempty"`
	Value *NetworkPolicyMatcher `json:"value,omitempty"`
}

// NetworkPolicyMatch selects the requests a rule applies to.
type NetworkPolicyMatch struct {
	Path        *NetworkPolicyMatcher          `json:"path,omitempty"`
	Method      []string                       `json:"method,omitempty"`
	QueryString []NetworkPolicyKeyValueMatcher `json:"queryString,omitempty"`
	Headers     []NetworkPolicyKeyValueMatcher `json:"headers,omitempty"`
}

// NetworkPolicyResponse is a canned response for a rule.
type NetworkPolicyResponse struct {
	StatusCode int               `json:"statusCode"`
	Headers    map[string]string `json:"headers,omitempty"`
	// Body requires ContentType.
	Body        *string `json:"body,omitempty"`
	ContentType string  `json:"contentType,omitempty"`
}

// MarshalJSON encodes the policy in the form the API accepts in requests.
func (p NetworkPolicy) MarshalJSON() ([]byte, error) {
	if p.Mode != "" {
		return json.Marshal(map[string]string{"mode": string(p.Mode)})
	}
	out := map[string]any{}
	switch {
	case p.Rules != nil:
		allow := make(map[string][]NetworkPolicyRule, len(p.Rules)+len(p.Allow))
		for _, domain := range p.Allow {
			allow[domain] = []NetworkPolicyRule{}
		}
		for domain, rules := range p.Rules {
			if rules == nil {
				rules = []NetworkPolicyRule{}
			}
			allow[domain] = rules
		}
		out["allow"] = allow
	case p.Allow != nil:
		out["allow"] = p.Allow
	}
	if p.Subnets != nil {
		out["subnets"] = p.Subnets
	}
	return json.Marshal(out)
}

// wirePolicy covers every form a policy takes on the wire: the request form
// (allow, subnets), and the response forms (mode, with the legacy "custom"
// fields).
type wirePolicy struct {
	Mode    string                `json:"mode"`
	Allow   json.RawMessage       `json:"allow"`
	Subnets *NetworkPolicySubnets `json:"subnets"`

	AllowedDomains []string `json:"allowedDomains"`
	AllowedCIDRs   []string `json:"allowedCIDRs"`
	DeniedCIDRs    []string `json:"deniedCIDRs"`
	InjectionRules []struct {
		Domain      string              `json:"domain"`
		HeaderNames []string            `json:"headerNames"`
		Match       *NetworkPolicyMatch `json:"match"`
	} `json:"injectionRules"`
	ForwardRules []struct {
		Domain     string              `json:"domain"`
		ForwardURL string              `json:"forwardURL"`
		Match      *NetworkPolicyMatch `json:"match"`
	} `json:"forwardRules"`
}

// UnmarshalJSON decodes any form the API returns, as well as the request
// form and the bare strings "allow-all" and "deny-all".
func (p *NetworkPolicy) UnmarshalJSON(b []byte) error {
	*p = NetworkPolicy{}
	var mode string
	if json.Unmarshal(b, &mode) == nil {
		p.Mode = NetworkPolicyMode(mode)
		return nil
	}
	var w wirePolicy
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	return p.fromWire(&w)
}

func (p *NetworkPolicy) fromWire(w *wirePolicy) error {
	if w.Mode == string(NetworkAllowAll) || w.Mode == string(NetworkDenyAll) {
		p.Mode = NetworkPolicyMode(w.Mode)
		return nil
	}

	// Request form.
	if len(w.Allow) > 0 && !bytes.Equal(bytes.TrimSpace(w.Allow), []byte("null")) {
		if err := json.Unmarshal(w.Allow, &p.Allow); err != nil {
			p.Allow = nil
			if err := json.Unmarshal(w.Allow, &p.Rules); err != nil {
				return fmt.Errorf("allow: expected a list of domains or a map of domain to rules")
			}
		}
	}
	p.Subnets = w.Subnets

	// Legacy "custom" response form.
	if w.AllowedCIDRs != nil || w.DeniedCIDRs != nil {
		p.Subnets = &NetworkPolicySubnets{Allow: w.AllowedCIDRs, Deny: w.DeniedCIDRs}
	}
	if len(w.InjectionRules) == 0 && len(w.ForwardRules) == 0 {
		if w.AllowedDomains != nil {
			p.Allow = w.AllowedDomains
		}
		return nil
	}
	// With per-request rules present, every allowed domain goes in Rules. The
	// API returns header names only, so values are filled with "<redacted>".
	p.Allow = nil
	p.Rules = make(map[string][]NetworkPolicyRule)
	for _, domain := range w.AllowedDomains {
		p.Rules[domain] = []NetworkPolicyRule{}
	}
	for _, r := range w.InjectionRules {
		headers := make(map[string]string, len(r.HeaderNames))
		for _, name := range r.HeaderNames {
			headers[name] = "<redacted>"
		}
		p.Rules[r.Domain] = append(p.Rules[r.Domain], NetworkPolicyRule{
			Match:     r.Match,
			Transform: []NetworkTransformer{{Headers: headers}},
		})
	}
	for _, r := range w.ForwardRules {
		p.Rules[r.Domain] = append(p.Rules[r.Domain], NetworkPolicyRule{Match: r.Match, ForwardURL: r.ForwardURL})
	}
	return nil
}

// NetworkPolicyError lists everything wrong with a network policy.
type NetworkPolicyError struct {
	Issues []string
}

func (e *NetworkPolicyError) Error() string {
	return "sandbox: invalid network policy:\n  " + strings.Join(e.Issues, "\n  ")
}

// Headers the proxy sets itself on a direct response.
var proxyManagedResponseHeaders = map[string]bool{
	"connection":        true,
	"content-length":    true,
	"transfer-encoding": true,
}

// Validate checks the policy the way the API would, so a bad rule fails
// before a request is sent. It returns a *[NetworkPolicyError] or nil.
func (p *NetworkPolicy) Validate() error {
	var issues []string
	switch p.Mode {
	case "":
	case NetworkAllowAll, NetworkDenyAll:
		if p.Allow != nil || p.Rules != nil || p.Subnets != nil {
			issues = append(issues, fmt.Sprintf("mode %q cannot be combined with allow, rules or subnets", p.Mode))
		}
	default:
		issues = append(issues, fmt.Sprintf("mode: unknown mode %q", p.Mode))
	}

	domains := make([]string, 0, len(p.Rules))
	for domain := range p.Rules {
		domains = append(domains, domain)
	}
	sort.Strings(domains)
	for _, domain := range domains {
		for i, rule := range p.Rules[domain] {
			at := fmt.Sprintf("allow[%q][%d]", domain, i)
			actions := 0
			if len(rule.Transform) > 0 {
				actions++
			}
			if rule.ForwardURL != "" {
				actions++
			}
			if rule.Response != nil {
				actions++
			}
			switch {
			case actions == 0:
				issues = append(issues, at+": transform, forwardURL, or response must be provided")
			case actions > 1:
				issues = append(issues, at+": only one of transform, forwardURL, or response can be used per rule")
			}
			if r := rule.Response; r != nil {
				issues = append(issues, validateDirectResponse(at+".response", r)...)
			}
		}
	}
	if len(issues) > 0 {
		return &NetworkPolicyError{Issues: issues}
	}
	return nil
}

func validateDirectResponse(at string, r *NetworkPolicyResponse) []string {
	var issues []string
	if r.StatusCode < 200 || r.StatusCode > 599 {
		issues = append(issues, at+".statusCode: must be between 200 and 599")
	}
	if r.Body != nil {
		if r.ContentType == "" {
			issues = append(issues, at+": contentType must be provided when body is set")
		}
		if r.StatusCode == 204 || r.StatusCode == 205 || r.StatusCode == 304 {
			issues = append(issues, at+": body is not allowed on status codes 204, 205, and 304")
		}
	}
	seen := make(map[string]bool, len(r.Headers))
	names := make([]string, 0, len(r.Headers))
	for name := range r.Headers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		lower := strings.ToLower(name)
		if proxyManagedResponseHeaders[lower] {
			issues = append(issues, at+".headers: cannot set proxy-managed headers")
		}
		if seen[lower] {
			issues = append(issues, at+".headers: cannot contain duplicate names")
		}
		seen[lower] = true
	}
	return issues
}

// ParseNetworkPolicy reads a policy from JSON: either the string "allow-all"
// or "deny-all", or an object with "allow" and "subnets". Unknown keys are
// rejected, and the result is validated.
func ParseNetworkPolicy(data []byte) (*NetworkPolicy, error) {
	var mode string
	if json.Unmarshal(data, &mode) == nil {
		if mode != string(NetworkAllowAll) && mode != string(NetworkDenyAll) {
			return nil, &NetworkPolicyError{Issues: []string{fmt.Sprintf("policy: expected \"allow-all\", \"deny-all\" or an object, got %q", mode)}}
		}
		return &NetworkPolicy{Mode: NetworkPolicyMode(mode)}, nil
	}

	var obj struct {
		Allow   json.RawMessage       `json:"allow"`
		Subnets *NetworkPolicySubnets `json:"subnets"`
	}
	if err := strictUnmarshal(data, &obj); err != nil {
		return nil, &NetworkPolicyError{Issues: []string{"policy: " + err.Error()}}
	}
	p := &NetworkPolicy{Subnets: obj.Subnets}
	if len(obj.Allow) > 0 && !bytes.Equal(bytes.TrimSpace(obj.Allow), []byte("null")) {
		if json.Unmarshal(obj.Allow, &p.Allow) != nil {
			p.Allow = nil
			if err := strictUnmarshal(obj.Allow, &p.Rules); err != nil {
				return nil, &NetworkPolicyError{Issues: []string{"allow: " + err.Error()}}
			}
		}
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

func strictUnmarshal(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New(strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}
