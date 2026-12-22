package tenant

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibabacloud/data-agent-mcp-server/internal/config"
	credential "github.com/aliyun/credentials-go/credentials"
	"github.com/golang-jwt/jwt/v5"
)

const registryTAGAudience = "https://mcp.example.test/mcp"

func newRegistryTAGFixture(t *testing.T) (*Registry, config.Config, *rsa.PrivateKey, *atomic.Int64) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get(config.TAGIdentityHeader) != "" {
			t.Error("inbound credentials leaked")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "alg": "RS256", "kid": "registry-tag-key",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(server.Close)
	cfg := multiAgentTestConfig(t)
	for _, id := range []string{"tag", "tag_other"} {
		cfg.Identity.Agents[id] = config.IdentityAgent{
			AuthToken: "synthetic-" + id + "-token", TokenFormat: "bearer", Headers: config.IdentityHeaders{Token: "Authorization"},
			JWT: config.AgentJWT{JWT: config.JWT{Enabled: true}, Provider: config.JWTProviderFeishuTAG,
				Tag: &config.TAGJWTConfig{JWKSURL: server.URL, Audience: registryTAGAudience, AllowedSubjects: []string{
					"wimse://ai.feishu.cn/tenant/tenant-a/agent/agent-a",
					"wimse://ai.feishu.cn/tenant/tenant-b/agent/agent-a",
					"wimse://ai.feishu.cn/tenant/tenant-a/agent/agent-b",
				}},
			},
			SessionNamePrefix: func() *string { v := "feishu"; return &v }(),
		}
	}
	cfg.ApplyDefaults()
	transport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	defer func() { http.DefaultTransport = transport }()
	r := newMultiAgentTestRegistry(t, cfg)
	return r, cfg, key, &requests
}

func registryTAGHeaders(t *testing.T, cfg config.Config, key *rsa.PrivateKey, party, user, tenantID, agentID string, change func(jwt.MapClaims)) http.Header {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": "https://ai.feishu.cn", "aud": registryTAGAudience,
		"sub": "wimse://ai.feishu.cn/tenant/" + tenantID + "/agent/" + agentID,
		"iat": time.Now().Unix(), "nbf": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		"jti": "synthetic-jti", "lark_user_id": user, "lark_user_email": "employee@example.test",
		"claw_token": agentID, "lark_user_attended": false, "lark_chat_type": "none",
	}
	if change != nil {
		change(claims)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"], token.Header["typ"] = "registry-tag-key", "tag-identity+jwt"
	raw, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Identity.Agents[party]
	h := make(http.Header)
	h.Set("Authorization", "Bearer "+profile.AuthToken)
	h.Set(config.TAGIdentityHeader, raw)
	return h
}

func TestTAGRegistryIdentityIsolationCacheAndAudit(t *testing.T) {
	r, cfg, key, requests := newRegistryTAGFixture(t)
	var asked atomic.Int64
	r.newProviderFn = func(name, role string) (credential.Credential, error) {
		asked.Add(1)
		if !strings.HasPrefix(name, "feishu-") || role != cfg.Identity.DefaultRole.RoleArn {
			t.Errorf("wrong audit or role %s/%s", name, role)
		}
		return fakeProvider{}, nil
	}
	seen := map[string]*Tenant{}
	for _, tc := range []struct{ party, user, tenantID, agentID string }{
		{"tag", "7620774801438674448", "tenant-a", "agent-a"},
		{"tag", "different-user", "tenant-a", "agent-a"},
		{"tag", "7620774801438674448", "tenant-b", "agent-a"},
		{"tag", "7620774801438674448", "tenant-a", "agent-b"},
		{"tag_other", "7620774801438674448", "tenant-a", "agent-a"},
	} {
		h := registryTAGHeaders(t, cfg, key, tc.party, tc.user, tc.tenantID, tc.agentID, nil)
		ctx := authenticateAgentTest(t, r, h)
		principal := PrincipalFromContext(ctx)
		want := agentPrincipalDigest(cfg.Identity.Namespace, tc.party, "tag_jwt", tc.tenantID, tc.agentID, "user_id", tc.user)
		if principal.ID != want || principal.AuthMode != "tag_jwt" || principal.UserID != tc.user || principal.Email != "employee@example.test" {
			t.Fatal("TAG identity or precision lost")
		}
		if PrincipalFromContext(WithJWT(context.Background(), h.Get(config.TAGIdentityHeader))) != nil {
			t.Fatal("raw token conferred authority")
		}
		tenant, err := r.Resolve(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if seen[principal.ID] != nil {
			t.Fatal("different TAG identities share tenant")
		}
		for _, previous := range seen {
			if previous.Manager == tenant.Manager || previous.Client == tenant.Client {
				t.Fatal("TAG identities share runtime state")
			}
		}
		seen[principal.ID] = tenant
		renewed := registryTAGHeaders(t, cfg, key, tc.party, tc.user, tc.tenantID, tc.agentID, func(c jwt.MapClaims) {
			c["jti"], c["lark_user_email"], c["lark_chat_type"], c["lark_chat_id"] = "renewed", "new@example.test", "group", "chat"
			c["exp"] = time.Now().Add(2 * time.Minute).Unix()
		})
		again, err := r.Resolve(authenticateAgentTest(t, r, renewed))
		if err != nil || again != tenant {
			t.Fatalf("same-principal refresh lost cached tenant: %v", err)
		}
		if tenant.roleSessionName != "feishu-"+tc.user || !strings.Contains(tenant.root.Name(), "identity-v3") {
			t.Fatal("TAG audit/history incorrect")
		}
	}
	if asked.Load() != 5 || requests.Load() != 2 {
		t.Fatalf("providers=%d, JWKS=%d", asked.Load(), requests.Load())
	}
	claims := &Claims{UserID: "7620774801438674448", TenantID: "tenant-a", AgentID: "agent-a"}
	legacy, err := makeAgentPrincipal(cfg.Identity.Namespace, "tag", "jwt", claims)
	if err != nil || seen[legacy.ID] != nil {
		t.Fatal("TAG collides with legacy JWT")
	}
	if _, err := makePrincipal(cfg.Identity.Namespace, "tag_jwt", claims); !IsAuthenticationError(err) {
		t.Fatal("single access accepted TAG mode")
	}
	if _, err := makeAgentPrincipal(cfg.Identity.Namespace, "tag", "tag_jwt", &Claims{Email: "employee@example.test", TenantID: "tenant-a", AgentID: "agent-a"}); !IsAuthenticationError(err) {
		t.Fatal("TAG fell back to email subject")
	}
}

func TestTAGRegistryMutableEmailAuditDoesNotChangeAuthorization(t *testing.T) {
	r, cfg, key, _ := newRegistryTAGFixture(t)
	profile := r.cfg.Identity.Agents["tag"]
	profile.SessionNameClaim = "email"
	r.cfg.Identity.Agents["tag"] = profile
	var providers atomic.Int64
	r.newProviderFn = func(name, role string) (credential.Credential, error) {
		providers.Add(1)
		if name != "feishu-employee@example.test" || role != cfg.Identity.DefaultRole.RoleArn {
			t.Errorf("initial TAG audit attribution changed: %s/%s", name, role)
		}
		return fakeProvider{}, nil
	}
	first := authenticateAgentTest(t, r, registryTAGHeaders(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", nil))
	initial, err := r.Resolve(first)
	if err != nil {
		t.Fatal(err)
	}
	renewed := authenticateAgentTest(t, r, registryTAGHeaders(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", func(c jwt.MapClaims) {
		c["lark_user_email"] = "changed@example.test"
	}))
	a := first.Value(verifiedKey{}).(*verifiedIdentity)
	b := renewed.Value(verifiedKey{}).(*verifiedIdentity)
	if a.principal.ID != b.principal.ID || a.roleSessionName == b.roleSessionName || !samePending(a, b) {
		t.Fatal("mutable TAG audit metadata became an authorization boundary")
	}
	current, err := r.Resolve(renewed)
	if err != nil || current != initial || providers.Load() != 1 || current.roleSessionName != "feishu-employee@example.test" {
		t.Fatalf("TAG email renewal changed cached STS attribution or denied the caller: %v", err)
	}
	changed := *b
	changed.mapped.RoleArn = "another-role"
	if sameAuthorization(initial, &changed) || samePending(a, &changed) {
		t.Fatal("mutable audit handling widened role authorization")
	}
	legacyA, legacyB := *a, *b
	legacyA.principal.AuthMode, legacyB.principal.AuthMode = "jwt", "jwt"
	if samePending(&legacyA, &legacyB) || sameAuthorization(initial, &legacyB) {
		t.Fatal("TAG audit change altered legacy checks")
	}
	h := registryTAGHeaders(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", func(c jwt.MapClaims) { delete(c, "lark_user_email") })
	if _, err := r.Authenticate(WithIdentityHeaders(context.Background(), h)); !IsAuthenticationError(err) {
		t.Fatal("selected email audit claim became optional", err)
	}
}

func TestTAGRegistryDenialsBeforeProvidersAndFrozenConfiguration(t *testing.T) {
	r, cfg, key, requests := newRegistryTAGFixture(t)
	var asked atomic.Int64
	r.newProviderFn = func(string, string) (credential.Credential, error) { asked.Add(1); return fakeProvider{}, nil }
	valid := registryTAGHeaders(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", nil)
	for _, mutate := range []func(http.Header){
		func(h http.Header) { h.Del("Authorization") },
		func(h http.Header) { h.Set("Authorization", "Bearer wrong") },
		func(h http.Header) { h.Del(config.TAGIdentityHeader); h.Set("X-Aily-User", "employee") },
		func(h http.Header) { h.Set(config.TAGIdentityHeader, "") },
		func(h http.Header) { h.Set(config.TAGIdentityHeader, "invalid") },
	} {
		h := valid.Clone()
		mutate(h)
		if _, err := r.Authenticate(WithIdentityHeaders(context.Background(), h)); !IsAuthenticationError(err) {
			t.Fatal("missing/invalid double credential accepted", err)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid token or malformed JWT triggered JWKS I/O")
	}
	for _, tc := range []struct {
		change    func(jwt.MapClaims)
		forbidden bool
	}{
		{func(c jwt.MapClaims) { delete(c, "lark_user_id"); c["lark_agent_id"] = "employee" }, false},
		{func(c jwt.MapClaims) { c["aud"] = registryTAGAudience + "/" }, false},
		{func(c jwt.MapClaims) { c["sub"] = "wimse://ai.feishu.cn/tenant/denied/agent/agent-a" }, true},
	} {
		h := registryTAGHeaders(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", tc.change)
		_, err := r.Authenticate(WithIdentityHeaders(context.Background(), h))
		if tc.forbidden {
			if !errors.Is(err, errTAGUnauthorizedSubject) || IsAuthenticationError(err) {
				t.Fatal("valid untrusted subject not an authorization denial", err)
			}
		} else if !IsAuthenticationError(err) {
			t.Fatal("malformed identity not rejected", err)
		}
	}
	profile := cfg.Identity.Agents["tag"]
	profile.JWT.Tag.AllowedSubjects[0] = "wimse://ai.feishu.cn/tenant/denied/agent/agent-a"
	profile.JWT.Tag.Audience = "changed"
	cfg.Identity.Agents["tag"] = profile
	ctx := authenticateAgentTest(t, r, valid)
	if PrincipalFromContext(ctx).UserID != "employee" || asked.Load() != 0 || len(r.tenants) != 0 {
		t.Fatal("authentication used mutable config or initialized tenants")
	}
	if _, err := r.Resolve(WithIdentityHeaders(context.Background(), valid)); !IsAuthenticationError(err) {
		t.Fatal("unverified headers resolved tenant")
	}
}
