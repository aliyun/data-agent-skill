package tenant

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibabacloud/data-agent-mcp-server/internal/config"
	"github.com/alibabacloud/data-agent-mcp-server/internal/session"
	credential "github.com/aliyun/credentials-go/credentials"
)

const (
	agentSalesToken    = "synthetic-sales-platform-token"
	agentSupportToken  = "synthetic-support-platform-token"
	agentPortalToken   = "synthetic-portal-platform-token"
	agentSalesSecret   = "synthetic-sales-signing-secret"
	agentSupportSecret = "synthetic-support-signing-secret"
)

func multiAgentTestConfig(t *testing.T) config.Config {
	t.Helper()
	return config.Config{
		SessionsDir: filepath.Join(t.TempDir(), "sessions"), HTTP: config.DefaultHTTP(),
		WorkspaceID: "shared-workspace", CustomAgentID: "shared-backend", Mode: "pro",
		Identity: config.Identity{
			Enabled: true, RequireIdentity: true, Namespace: "multi-tests", MaxTenants: 16,
			DefaultRole: &config.DefaultRole{RoleArn: "acs:ram::123456789012:role/synthetic-shared"},
			Agents: map[string]config.IdentityAgent{
				"sales": {
					AuthToken: agentSalesToken, Headers: config.IdentityHeaders{Token: "X-Aily-Token", User: "X-Aily-User", Email: "X-Aily-Email"},
					JWT: config.AgentJWT{JWT: config.JWT{Enabled: true, Secret: agentSalesSecret, Header: "X-Aily-JWT"}},
				},
				"support": {
					AuthToken: agentSupportToken, Headers: config.IdentityHeaders{Token: "x-aily-token", User: "x-aily-user", Email: "x-aily-email"},
					JWT: config.AgentJWT{JWT: config.JWT{Enabled: true, Secret: agentSupportSecret, Header: "x-aily-jwt"}},
				},
				"portal": {AuthToken: agentPortalToken, TokenFormat: "bearer", Headers: config.IdentityHeaders{Token: "Authorization", Email: "X-Portal-Email"}},
			},
		},
	}
}

func newMultiAgentTestRegistry(t *testing.T, cfg config.Config) *Registry {
	t.Helper()
	cfg.ApplyDefaults()
	if err := cfg.ValidateTransport("streamable-http"); err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(context.Background(), cfg, fakeProvider{})
	// No cloud calls or session restoration, even when a test calls Resolve.
	r.newProviderFn = func(string, string) (credential.Credential, error) { return fakeProvider{}, nil }
	r.restoreFn = func(context.Context, *session.Manager) {}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

func agentTestHeaders(token, user string) http.Header {
	return http.Header{"X-Aily-Token": {token}, "X-Aily-User": {user}}
}

func authenticateAgentTest(t *testing.T, r *Registry, headers http.Header) context.Context {
	t.Helper()
	ctx, err := r.Authenticate(WithIdentityHeaders(context.Background(), headers))
	if err != nil {
		t.Fatal(err)
	}
	if PrincipalFromContext(ctx) == nil {
		t.Fatal("authentication did not install a verified principal")
	}
	return ctx
}

func agentPrincipalDigest(namespace, upstream, mode, tenantID, agentID, kind, subject string) string {
	canonical, _ := json.Marshal([8]string{"principal-v3", namespace, upstream, mode, tenantID, agentID, kind, subject})
	return fmt.Sprintf("%x", sha256.Sum256(canonical))
}

func TestMultiAgentSelectionAndHeaderRejection(t *testing.T) {
	cfg := multiAgentTestConfig(t)
	r := newMultiAgentTestRegistry(t, cfg)
	var providers atomic.Int64
	r.newProviderFn = func(string, string) (credential.Credential, error) {
		providers.Add(1)
		return fakeProvider{}, nil
	}
	for _, tc := range []struct {
		name, upstream, user, email string
		headers                     http.Header
	}{
		{"sales", "sales", "same-user", "", agentTestHeaders(agentSalesToken, "same-user")},
		{"same-header-other-token", "support", "same-user", "", agentTestHeaders(agentSupportToken, "same-user")},
		{"bearer-email-only", "portal", "", "portal@example.test", http.Header{"authorization": {"bEaReR " + agentPortalToken}, "X-Portal-Email": {"portal@example.test"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := PrincipalFromContext(authenticateAgentTest(t, r, tc.headers))
			if p.UpstreamAgentID != tc.upstream || p.UserID != tc.user || p.Email != tc.email || p.AuthMode != "headers" {
				t.Fatalf("wrong selected identity: %+v", p)
			}
		})
	}

	for _, tc := range []struct {
		name        string
		mutate      func(http.Header)
		headerError bool
	}{
		{"missing-token", func(h http.Header) { h.Del("X-Aily-Token") }, false},
		{"empty-token", func(h http.Header) { h.Set("X-Aily-Token", "") }, false},
		{"wrong-token", func(h http.Header) { h.Set("X-Aily-Token", "synthetic-wrong-token") }, false},
		{"raw-does-not-strip-bearer", func(h http.Header) { h.Set("X-Aily-Token", "Bearer "+agentSalesToken) }, false},
		{"missing-user", func(h http.Header) { h.Del("X-Aily-User") }, false},
		{"other-profile-email-cannot-fill-user", func(h http.Header) { h.Del("X-Aily-User"); h.Set("X-Portal-Email", "other@example.test") }, false},
		{"ambiguous-two-matches", func(h http.Header) { h.Set("Authorization", "Bearer "+agentPortalToken) }, false},
		{"extra-invalid-authorization", func(h http.Header) { h.Set("Authorization", "invalid") }, true},
		{"extra-empty-authorization", func(h http.Header) { h["Authorization"] = []string{""} }, true},
		{"duplicate-token", func(h http.Header) { h.Add("X-Aily-Token", agentSalesToken) }, true},
		{"case-variant-duplicate", func(h http.Header) { h["x-aily-token"] = []string{agentSalesToken} }, true},
		{"comma-token", func(h http.Header) { h.Set("X-Aily-Token", agentSalesToken+","+agentSupportToken) }, true},
		{"duplicate-other-profile-email", func(h http.Header) { h["X-Portal-Email"] = []string{"a", "b"} }, true},
		{"comma-user", func(h http.Header) { h.Set("X-Aily-User", "one,two") }, true},
		{"newline-jwt", func(h http.Header) { h.Set("X-Aily-JWT", "invalid\r\nvalue") }, true},
		{"nul-email", func(h http.Header) { h.Set("X-Aily-Email", "invalid\x00value") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := agentTestHeaders(agentSalesToken, "same-user")
			tc.mutate(h)
			ctx, err := r.Authenticate(WithIdentityHeaders(context.Background(), h))
			if ctx != nil || err == nil || (tc.headerError && !IsIdentityHeaderError(err)) || (!tc.headerError && !IsAuthenticationError(err)) {
				t.Fatalf("incorrect rejection class: %v", err)
			}
			for _, secret := range []string{agentSalesToken, agentPortalToken, agentSalesSecret} {
				if strings.Contains(err.Error(), secret) {
					t.Fatal("rejection disclosed a credential")
				}
			}
		})
	}
	if _, err := r.Authenticate(WithIdentity(context.Background(), "same-user", "", agentSalesToken)); !IsAuthenticationError(err) {
		t.Fatalf("legacy context bypassed profile selection: %v", err)
	}
	if providers.Load() != 0 || len(r.tenants) != 0 || len(r.inflight) != 0 {
		t.Fatal("pure authentication initialized a tenant/provider")
	}
	if _, err := os.Stat(cfg.SessionsDir); !os.IsNotExist(err) {
		t.Fatalf("authentication touched session storage: %v", err)
	}
}

func TestMultiAgentCredentialFormatsAndAuthorizationReuse(t *testing.T) {
	cfg := multiAgentTestConfig(t)
	support := cfg.Identity.Agents["support"]
	support.TokenFormat = "bearer"
	cfg.Identity.Agents["support"] = support
	sales := cfg.Identity.Agents["sales"]
	sales.JWT.Header, sales.JWT.TokenFormat = "Authorization", "bearer"
	cfg.Identity.Agents["sales"] = sales
	r := newMultiAgentTestRegistry(t, cfg)
	// A malformed candidate for one profile must not reject another profile.
	for _, tc := range []struct{ token, upstream string }{
		{agentSalesToken, "sales"}, {"Bearer " + agentSupportToken, "support"}, {"bEaReR " + agentSupportToken, "support"},
	} {
		p := PrincipalFromContext(authenticateAgentTest(t, r, agentTestHeaders(tc.token, "same-user")))
		if p.UpstreamAgentID != tc.upstream {
			t.Fatalf("selected %q, want %q", p.UpstreamAgentID, tc.upstream)
		}
	}
	for _, token := range []string{"", agentSupportToken, "Basic " + agentSupportToken, "Bearer ", "Bearer  " + agentSupportToken, "Bearer\t" + agentSupportToken, "Bearer " + agentSupportToken + " extra"} {
		if _, err := r.Authenticate(WithIdentityHeaders(context.Background(), agentTestHeaders(token, "same-user"))); !IsAuthenticationError(err) {
			t.Errorf("invalid credential format accepted: %v", err)
		}
	}
	jwtToken := signToken(t, agentSalesSecret, map[string]any{"user_id": "signed-user"}, time.Now().Add(time.Hour))
	h := agentTestHeaders(agentSalesToken, "spoofed-user")
	h.Set("Authorization", "Bearer "+jwtToken)
	if p := PrincipalFromContext(authenticateAgentTest(t, r, h)); p.UpstreamAgentID != "sales" || p.AuthMode != "jwt" || p.UserID != "signed-user" {
		t.Fatalf("Authorization JWT was not interpreted by selected profile: %+v", p)
	}
	h.Set("Authorization", jwtToken)
	if _, err := r.Authenticate(WithIdentityHeaders(context.Background(), h)); !IsAuthenticationError(err) {
		t.Fatalf("raw JWT accepted by bearer profile: %v", err)
	}
	h = http.Header{"Authorization": {"Bearer " + agentPortalToken}, "X-Portal-Email": {"portal@example.test"}}
	if p := PrincipalFromContext(authenticateAgentTest(t, r, h)); p.UpstreamAgentID != "portal" || p.AuthMode != "headers" {
		t.Fatalf("Authorization platform token confused with JWT: %+v", p)
	}
}

func TestMultiAgentJWTIsolationFallbackAndRequiredClaims(t *testing.T) {
	for _, required := range []bool{false, true} {
		t.Run(fmt.Sprintf("required=%t", required), func(t *testing.T) {
			cfg := multiAgentTestConfig(t)
			if required {
				a := cfg.Identity.Agents["sales"]
				a.JWT.RequiredClaims = &config.JWTRequiredClaims{TenantID: "signed-tenant", AgentID: "signed-agent"}
				cfg.Identity.Agents["sales"] = a
			}
			r := newMultiAgentTestRegistry(t, cfg)
			claims := map[string]any{"user_id": "signed-user", "email": "signed@example.test", "tenant_id": "signed-tenant", "agent_id": "signed-agent"}
			valid := signToken(t, agentSalesSecret, claims, time.Now().Add(time.Hour))
			for _, tc := range []struct {
				name, token    string
				present, valid bool
			}{
				{"valid", valid, true, true},
				{"absent", "", false, !required},
				{"present-empty", "", true, false},
				{"malformed", "not-a-jwt", true, false},
				{"bearer-not-raw", "Bearer " + valid, true, false},
				{"other-agent-key", signToken(t, agentSupportSecret, claims, time.Now().Add(time.Hour)), true, false},
				{"expired", signToken(t, agentSalesSecret, claims, time.Now().Add(-time.Minute)), true, false},
				{"missing-user", signToken(t, agentSalesSecret, map[string]any{"tenant_id": "signed-tenant", "agent_id": "signed-agent"}, time.Now().Add(time.Hour)), true, false},
				{"missing-scope", signToken(t, agentSalesSecret, map[string]any{"user_id": "signed-user"}, time.Now().Add(time.Hour)), true, !required},
				{"wrong-tenant", signToken(t, agentSalesSecret, map[string]any{"user_id": "signed-user", "tenant_id": "wrong", "agent_id": "signed-agent"}, time.Now().Add(time.Hour)), true, !required},
				{"wrong-agent", signToken(t, agentSalesSecret, map[string]any{"user_id": "signed-user", "tenant_id": "signed-tenant", "agent_id": "wrong"}, time.Now().Add(time.Hour)), true, !required},
			} {
				t.Run(tc.name, func(t *testing.T) {
					h := agentTestHeaders(agentSalesToken, "header-user")
					h.Set("X-Aily-Email", "header@example.test")
					if tc.present {
						h.Set("X-Aily-JWT", tc.token)
					}
					ctx, err := r.Authenticate(WithIdentityHeaders(context.Background(), h))
					if !tc.valid {
						if ctx != nil || !IsAuthenticationError(err) {
							t.Fatalf("JWT failure downgraded to headers: %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					p := PrincipalFromContext(ctx)
					wantUser, wantMode := "signed-user", "jwt"
					if !tc.present {
						wantUser, wantMode = "header-user", "headers"
					}
					if p.UserID != wantUser || p.AuthMode != wantMode || p.UpstreamAgentID != "sales" || (tc.present && p.Email == "header@example.test") {
						t.Fatalf("mixed JWT and trusted header identity: %+v", p)
					}
				})
			}
			// The reciprocal key boundary must hold too, and JWT cannot replace the platform token.
			for _, token := range []string{agentSupportToken, "wrong", ""} {
				h := agentTestHeaders(token, "header-user")
				h.Set("X-Aily-JWT", valid)
				if _, err := r.Authenticate(WithIdentityHeaders(context.Background(), h)); !IsAuthenticationError(err) {
					t.Fatalf("JWT bypassed platform selection/key isolation: %v", err)
				}
			}
		})
	}
}

func TestMultiAgentTenantIsolationSharedDefaultsAndAudit(t *testing.T) {
	cfg := multiAgentTestConfig(t)
	sales := cfg.Identity.Agents["sales"]
	prefix := "sales/audit"
	sales.SessionNamePrefix, sales.SessionNameClaim = &prefix, "email"
	cfg.Identity.Agents["sales"] = sales
	portal := cfg.Identity.Agents["portal"]
	empty := ""
	portal.SessionNamePrefix = &empty
	cfg.Identity.Agents["portal"] = portal
	r := newMultiAgentTestRegistry(t, cfg)
	type providerCall struct{ name, role string }
	var calls []providerCall
	r.newProviderFn = func(name, role string) (credential.Credential, error) {
		calls = append(calls, providerCall{name, role})
		return fakeProvider{}, nil
	}
	seen := map[string]*Tenant{}
	cases := []struct{ upstream, token, user, email, mode, audit string }{
		{"sales", agentSalesToken, "same+user", "", "headers", "sales_audit-same_user"},
		{"support", agentSupportToken, "same+user", "", "headers", "support-same_user"},
		{"sales", agentSalesToken, "another-user", "", "headers", "sales_audit-another-user"},
		{"sales", agentSalesToken, "same+user", "signed@example.test", "jwt", "sales_audit-signed@example.test"},
		{"support", agentSupportToken, "same+user", "signed@example.test", "jwt", "support-same_user"},
		{"portal", agentPortalToken, "", "email@example.test", "headers", "email@example.test"},
	}
	for _, tc := range cases {
		h := agentTestHeaders(tc.token, tc.user)
		tenantID, signedAgent := "", ""
		if tc.mode == "jwt" {
			tenantID, signedAgent = "same-tenant", "same-signed-agent"
			secret := agentSalesSecret
			if tc.upstream == "support" {
				secret = agentSupportSecret
			}
			h.Set("X-Aily-JWT", signToken(t, secret, map[string]any{"user_id": tc.user, "email": tc.email, "tenant_id": tenantID, "agent_id": signedAgent}, time.Now().Add(time.Hour)))
		}
		kind, subject := "user_id", tc.user
		if tc.upstream == "portal" {
			h = http.Header{"Authorization": {"Bearer " + tc.token}, "X-Portal-Email": {tc.email}}
			kind, subject = "email", tc.email
		}
		ctx := authenticateAgentTest(t, r, h)
		p := PrincipalFromContext(ctx)
		if p.ID != agentPrincipalDigest(cfg.Identity.Namespace, tc.upstream, tc.mode, tenantID, signedAgent, kind, subject) {
			t.Fatalf("principal-v3 canonical identity mismatch: %+v", p)
		}
		tn, err := r.Resolve(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := seen[p.ID]; exists {
			t.Fatal("distinct upstream/user/auth mode reused principal")
		}
		for _, previous := range seen {
			if previous == tn || previous.Client == tn.Client || previous.Manager == tn.Manager {
				t.Fatal("principals shared tenant state")
			}
		}
		seen[p.ID] = tn
		if tn.Key != p.ID || tn.Group != "default_role" || tn.RoleArn != cfg.Identity.DefaultRole.RoleArn || tn.Defaults.WorkspaceID != cfg.WorkspaceID || tn.Defaults.CustomAgentID != cfg.CustomAgentID || tn.Defaults.Mode != cfg.Mode {
			t.Fatalf("shared role/root defaults not applied: %+v", tn.Defaults)
		}
		if call := calls[len(calls)-1]; call.name != tc.audit || call.role != cfg.Identity.DefaultRole.RoleArn {
			t.Fatalf("actual provider arguments = %+v, expected audit %q and shared role", call, tc.audit)
		}
		ownerBytes, err := os.ReadFile(filepath.Join(cfg.SessionsDir, "identity-v3", p.ID, "owner.json"))
		if err != nil {
			t.Fatal(err)
		}
		var owner ownerRecord
		if err := json.Unmarshal(ownerBytes, &owner); err != nil || owner.Version != 3 || owner.PrincipalID != p.ID {
			t.Fatalf("invalid v3 owner: %s", ownerBytes)
		}
		again, err := r.Resolve(authenticateAgentTest(t, r, h))
		if err != nil || again != tn || len(calls) != len(seen) {
			t.Fatalf("cache not reused: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.SessionsDir, "identity-v2")); !os.IsNotExist(err) {
		t.Fatal("multi-agent mode wrote legacy storage")
	}
}

func TestMultiAgentRegistryFreezesConfigAndHeaders(t *testing.T) {
	cfg := multiAgentTestConfig(t)
	a := cfg.Identity.Agents["sales"]
	prefix := "frozen"
	a.SessionNamePrefix = &prefix
	a.JWT.Secrets = []string{"synthetic-secondary-secret"}
	a.JWT.RequiredClaims = &config.JWTRequiredClaims{TenantID: "tenant", AgentID: "agent"}
	cfg.Identity.Agents["sales"] = a
	// Nested caller-owned references must not change cached authorization.
	cfg.ApplyDefaults()
	if err := cfg.ValidateTransport("streamable-http"); err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(context.Background(), cfg, fakeProvider{})
	t.Cleanup(func() { _ = r.Close() })
	var audit, role string
	r.newProviderFn = func(name, arn string) (credential.Credential, error) {
		audit, role = name, arn
		return fakeProvider{}, nil
	}
	r.restoreFn = func(context.Context, *session.Manager) {}
	originalRole := cfg.Identity.DefaultRole.RoleArn
	a = cfg.Identity.Agents["sales"]
	*a.SessionNamePrefix = "mutated"
	a.JWT.Secrets[0] = "synthetic-mutated-secret"
	a.JWT.RequiredClaims.TenantID = "mutated"
	a.AuthToken, a.Headers.User = "synthetic-mutated-token", "X-Mutated-User"
	cfg.Identity.Agents["sales"] = a
	delete(cfg.Identity.Agents, "support")
	cfg.Identity.DefaultRole.RoleArn = "mutated-role"
	cfg.WorkspaceID, cfg.CustomAgentID, cfg.Mode = "mutated-workspace", "mutated-backend", "lite"
	h := agentTestHeaders(agentSalesToken, "ignored-header")
	h.Set("X-Aily-JWT", signToken(t, "synthetic-secondary-secret", map[string]any{"user_id": "frozen-user", "tenant_id": "tenant", "agent_id": "agent"}, time.Now().Add(time.Hour)))
	input := WithIdentityHeaders(context.Background(), h)
	h["X-Aily-Token"][0] = "mutated-after-context-copy"
	h.Del("X-Aily-JWT")
	ctx, err := r.Authenticate(input)
	if err != nil {
		t.Fatal(err)
	}
	if p := PrincipalFromContext(ctx); p.UserID != "frozen-user" || p.UpstreamAgentID != "sales" {
		t.Fatalf("configuration/header alias changed identity: %+v", p)
	}
	tn, err := r.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if audit != "frozen-frozen-user" || role != originalRole || tn.Defaults.WorkspaceID != "shared-workspace" || tn.Defaults.CustomAgentID != "shared-backend" || tn.Defaults.Mode != "pro" {
		t.Fatal("registry retained mutable configuration")
	}
	authenticateAgentTest(t, r, agentTestHeaders(agentSupportToken, "still-present"))
	if _, err := r.Authenticate(WithIdentityHeaders(context.Background(), agentTestHeaders(a.AuthToken, "frozen-user"))); !IsAuthenticationError(err) {
		t.Fatalf("mutated token took effect without restart: %v", err)
	}
}

func TestMultiAgentTokenRotationPreservesPrincipal(t *testing.T) {
	cfg := multiAgentTestConfig(t)
	before := newMultiAgentTestRegistry(t, cfg)
	old := PrincipalFromContext(authenticateAgentTest(t, before, agentTestHeaders(agentSalesToken, "same-user")))
	a := cfg.Identity.Agents["sales"]
	a.AuthToken = "synthetic-rotated-sales-token"
	cfg.Identity.Agents["sales"] = a
	after := newMultiAgentTestRegistry(t, cfg)
	rotated := PrincipalFromContext(authenticateAgentTest(t, after, agentTestHeaders(a.AuthToken, "same-user")))
	if old.ID != rotated.ID {
		t.Fatal("platform token leaked into persistent principal identity")
	}
	if _, err := after.Authenticate(WithIdentityHeaders(context.Background(), agentTestHeaders(agentSalesToken, "same-user"))); !IsAuthenticationError(err) {
		t.Fatal("old token accepted after restart")
	}
	delete(cfg.Identity.Agents, "sales")
	cfg.Identity.Agents["renamed-sales"] = a
	renamed := newMultiAgentTestRegistry(t, cfg)
	if p := PrincipalFromContext(authenticateAgentTest(t, renamed, agentTestHeaders(a.AuthToken, "same-user"))); p.ID == old.ID {
		t.Fatal("renamed upstream inherited old identity")
	}
}

func TestMultiAgentStorageVersionsAndOwnerRejection(t *testing.T) {
	base, id := t.TempDir(), strings.Repeat("a", 64)
	legacy, legacyDir, err := openTenantRoot(base, id, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if err := os.WriteFile(filepath.Join(legacyDir, "legacy-history"), []byte("synthetic history"), 0600); err != nil {
		t.Fatal(err)
	}
	root, dir, err := openTenantRoot(base, id, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if legacyDir == dir || filepath.Base(filepath.Dir(dir)) != "identity-v3" {
		t.Fatal("v3 adopted legacy directory")
	}
	if _, err := root.Stat("legacy-history"); !os.IsNotExist(err) {
		t.Fatal("v3 read legacy history")
	}
	for _, tc := range []struct {
		dir     string
		version int
	}{{legacyDir, 2}, {dir, 3}} {
		data, err := os.ReadFile(filepath.Join(tc.dir, "owner.json"))
		var owner ownerRecord
		if err != nil || json.Unmarshal(data, &owner) != nil || owner.Version != tc.version || owner.PrincipalID != id {
			t.Fatal("owner version mismatch")
		}
	}
	for _, owner := range []ownerRecord{{Version: 2, PrincipalID: id}, {Version: 3, PrincipalID: strings.Repeat("b", 64)}} {
		data, _ := json.Marshal(owner)
		if err := os.WriteFile(filepath.Join(dir, "owner.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
		reopened, _, err := openTenantRoot(base, id, 3)
		if reopened != nil {
			reopened.Close()
		}
		if !errors.Is(err, errTenantStorage) {
			t.Fatalf("foreign owner accepted: %v", err)
		}
	}
	legacyPrincipal, err := makePrincipal("multi-tests", "headers", &Claims{UserID: "same-user"})
	if err != nil {
		t.Fatal(err)
	}
	canonical, _ := json.Marshal([7]string{"principal-v2", "multi-tests", "headers", "", "", "user_id", "same-user"})
	if legacyPrincipal.ID != fmt.Sprintf("%x", sha256.Sum256(canonical)) || legacyPrincipal.UpstreamAgentID != "" || legacyPrincipal.ID == agentPrincipalDigest("multi-tests", "sales", "headers", "", "", "user_id", "same-user") {
		t.Fatal("legacy principal-v2 semantics changed")
	}
}

func TestMultiAgentTenantCapacityIsGlobal(t *testing.T) {
	cfg := multiAgentTestConfig(t)
	cfg.Identity.MaxTenants = 1
	r := newMultiAgentTestRegistry(t, cfg)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	r.newProviderFn = func(string, string) (credential.Credential, error) {
		calls.Add(1)
		close(started)
		<-release
		return fakeProvider{}, nil
	}
	a := authenticateAgentTest(t, r, agentTestHeaders(agentSalesToken, "same-user"))
	b := authenticateAgentTest(t, r, agentTestHeaders(agentSupportToken, "same-user"))
	result := make(chan error, 1)
	go func() { _, err := r.Resolve(a); result <- err }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("provider did not start")
	}
	if _, err := r.Resolve(b); !errors.Is(err, errBusy) {
		t.Fatalf("other profile bypassed global initialization capacity: %v", err)
	}
	unblock.Do(func() { close(release) })
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("resolution did not finish")
	}
	if _, err := r.Resolve(b); !errors.Is(err, errBusy) {
		t.Fatalf("other profile bypassed global tenant capacity: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatal("over-capacity profile created provider")
	}
}

func TestMultiAgentConcurrentAuthenticationDoesNotMixProfiles(t *testing.T) {
	r := newMultiAgentTestRegistry(t, multiAgentTestConfig(t))
	jwtToken := signToken(t, agentSupportSecret, map[string]any{"user_id": "same-user", "tenant_id": "tenant", "agent_id": "agent"}, time.Now().Add(time.Hour))
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < 8; n++ {
				h := agentTestHeaders(agentSalesToken, "same-user")
				upstream, mode, tenantID, agentID, kind, subject := "sales", "headers", "", "", "user_id", "same-user"
				switch i % 3 {
				case 1:
					h.Set("X-Aily-Token", agentSupportToken)
					h.Set("X-Aily-JWT", jwtToken)
					upstream, mode, tenantID, agentID = "support", "jwt", "tenant", "agent"
				case 2:
					h = http.Header{"Authorization": {"Bearer " + agentPortalToken}, "X-Portal-Email": {"email@example.test"}}
					upstream, kind, subject = "portal", "email", "email@example.test"
				}
				ctx, err := r.Authenticate(WithIdentityHeaders(context.Background(), h))
				if err != nil {
					t.Error(err)
					return
				}
				p := PrincipalFromContext(ctx)
				if p == nil || p.UpstreamAgentID != upstream || p.ID != agentPrincipalDigest("multi-tests", upstream, mode, tenantID, agentID, kind, subject) {
					t.Errorf("cross-profile identity: %+v", p)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}
