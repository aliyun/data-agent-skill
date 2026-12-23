package mcp

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibabacloud/data-agent-mcp-server/internal/config"
	"github.com/golang-jwt/jwt/v5"
)

const tagHTTPAudience = "https://mcp.example.test/mcp"

func newTAGHTTPFixture(t *testing.T, kind string) (*httpFixture, config.Config, *rsa.PrivateKey, *atomic.Int64) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int64
	jwks := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get(config.TAGIdentityHeader) != "" {
			t.Error("identity credentials leaked to JWKS")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "tag-key", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(jwks.Close)
	cfg := multiAgentHTTPConfig()
	for _, id := range []string{"tag", "tag_other"} {
		cfg.Identity.Agents[id] = config.IdentityAgent{
			AuthToken: "synthetic-" + id + "-token", TokenFormat: "bearer",
			Headers: config.IdentityHeaders{Token: "Authorization"},
			JWT: config.AgentJWT{JWT: config.JWT{Enabled: true}, Provider: config.JWTProviderFeishuTAG,
				Tag: &config.TAGJWTConfig{JWKSURL: jwks.URL, Audience: tagHTTPAudience, AllowedSubjects: []string{
					"wimse://ai.feishu.cn/tenant/tenant-a/agent/agent-a",
					"wimse://ai.feishu.cn/tenant/tenant-b/agent/agent-a",
					"wimse://ai.feishu.cn/tenant/tenant-a/agent/agent-b",
				}},
			},
		}
	}
	cfg.Identity.Agents["tag"].JWT.Tag.AllowedTenantID = "tenant-a"
	cfg.Identity.Agents["tag_other"].JWT.Tag.AllowedTenantID = "tenant-a"
	cfg.Identity.Agents["tag_other"].JWT.Tag.AllowedSubjects = nil
	cfg.ApplyDefaults()
	if err := cfg.ValidateTransport(kind); err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport
	http.DefaultTransport = jwks.Client().Transport
	defer func() { http.DefaultTransport = transport }()
	f := newMultiAgentHTTPFixture(t, kind, cfg)
	installMultiAgentProbe(f, cfg)
	return f, cfg, key, &requests
}

func tagHTTPCaller(t *testing.T, cfg config.Config, key *rsa.PrivateKey, upstream, user, tenantID, agentID string, exp time.Time, change func(jwt.MapClaims)) agentHTTPCaller {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": "https://ai.feishu.cn", "aud": tagHTTPAudience,
		"sub": "wimse://ai.feishu.cn/tenant/" + tenantID + "/agent/" + agentID,
		"iat": time.Now().Unix(), "nbf": time.Now().Add(-time.Minute).Unix(), "exp": exp.Unix(),
		"jti": "synthetic-request", "lark_user_id": user, "lark_user_email": "employee@example.test",
		"claw_token": agentID, "lark_user_attended": false, "lark_chat_type": "none",
	}
	if change != nil {
		change(claims)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["typ"], token.Header["kid"] = "tag-identity+jwt", "tag-key"
	raw, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	profile := cfg.Identity.Agents[upstream]
	h := make(http.Header)
	h.Set(profile.Headers.Token, "Bearer "+profile.AuthToken)
	h.Set(profile.JWT.Header, raw)
	canonical, _ := json.Marshal([8]string{"principal-v3", cfg.Identity.Namespace, upstream, "tag_jwt", tenantID, agentID, "user_id", user})
	email, _ := claims["lark_user_email"].(string)
	return agentHTTPCaller{upstream: upstream, user: user, email: email, mode: "tag_jwt", headers: h, principalID: fmt.Sprintf("%x", sha256.Sum256(canonical))}
}

func TestTAGHTTPGoldenLifecycleAndPrincipalIsolation(t *testing.T) {
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			f, cfg, key, requests := newTAGHTTPFixture(t, kind)
			caller := tagHTTPCaller(t, cfg, key, "tag", "same-user", "tenant-a", "agent-a", time.Now().Add(time.Minute), nil)
			p := openAgentHTTPProtocol(t, f, kind, caller)
			p.post(t, f, agentHTTPNotification, true)
			if body := string(httpRPCResult(t, p.post(t, f, agentHTTPList, false), 3)); !strings.Contains(body, "multi_agent_probe") {
				t.Fatalf("TAG tools/list failed: %s", body)
			}
			assertMultiAgentProbe(t, p.post(t, f, agentHTTPCall, false), caller)
			if requests.Load() != 1 {
				t.Fatalf("valid JWT reuse did not use cached key: %d", requests.Load())
			}
			for _, other := range []agentHTTPCaller{
				tagHTTPCaller(t, cfg, key, "tag", "another-user", "tenant-a", "agent-a", time.Now().Add(time.Minute), nil),
				tagHTTPCaller(t, cfg, key, "tag", "same-user", "tenant-b", "agent-a", time.Now().Add(time.Minute), nil),
				tagHTTPCaller(t, cfg, key, "tag", "same-user", "tenant-a", "agent-b", time.Now().Add(time.Minute), nil),
				tagHTTPCaller(t, cfg, key, "tag_other", "same-user", "tenant-a", "agent-a", time.Now().Add(time.Minute), nil),
				multiAgentHTTPCaller(t, cfg, "sales", "same-user", "", "jwt"),
			} {
				for _, body := range []string{initMessage, agentHTTPNotification, agentHTTPList, agentHTTPCall} {
					f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, other, "POST", p.path, p.id, body), 404)
				}
				if kind == "streamable-http" {
					for _, method := range []string{"GET", "DELETE"} {
						f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, other, method, p.path, p.id, ""), 404)
					}
				}
				httpRPCResult(t, p.post(t, f, pingMessage, false), 2)
			}
			p.caller = tagHTTPCaller(t, cfg, key, "tag", "same-user", "tenant-a", "agent-a", time.Now().Add(2*time.Minute), func(c jwt.MapClaims) {
				c["jti"], c["lark_user_email"], c["lark_chat_type"], c["lark_chat_id"] = "renewed", "changed@example.test", "group", "synthetic-chat"
			})
			if p.caller.principalID != caller.principalID {
				t.Fatal("token or chat renewal changed stable identity")
			}
			assertMultiAgentProbe(t, p.post(t, f, agentHTTPCall, false), p.caller)
			if kind == "streamable-http" {
				f.rt.sessions.mu.Lock()
				expires := f.rt.sessions.ids[p.id].expires
				f.rt.sessions.mu.Unlock()
				if !expires.After(time.Now().Add(time.Minute)) {
					t.Fatal("same-principal renewal did not extend live session")
				}
			}
			p.close(t, f)
			awaitHTTP(t, func() bool { n, in := f.counts(); return n == 0 && in == 0 })
		})
	}
}

func TestTAGHTTPAuthorizationScopes(t *testing.T) {
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			f, cfg, key, _ := newTAGHTTPFixture(t, kind)
			exp := time.Now().Add(time.Minute)
			a := tagHTTPCaller(t, cfg, key, "tag_other", "employee", "tenant-a", "agent-a", exp, nil)
			b := tagHTTPCaller(t, cfg, key, "tag_other", "employee", "tenant-a", "unlisted-agent", exp, nil)
			p := openAgentHTTPProtocol(t, f, kind, a)
			p.post(t, f, agentHTTPNotification, true)
			assertMultiAgentProbe(t, p.post(t, f, agentHTTPCall, false), a)
			f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, b, "POST", p.path, p.id, agentHTTPCall), 404)

			for _, tc := range []struct {
				profile, tenant, agent string
				change                 func(jwt.MapClaims)
				status                 int
			}{
				{"tag_other", "tenant-b", "agent-a", nil, 403},
				{"tag_other", "tenant-a-extra", "agent-a", nil, 403},
				{"tag_other", "Tenant-a", "agent-a", nil, 403},
				{"tag", "tenant-a", "unlisted-agent", nil, 403},
				{"tag_other", "tenant-a", "agent-a", func(c jwt.MapClaims) { c["aud"] = tagHTTPAudience + "/" }, 401},
				{"tag_other", "tenant-a", "agent-a", func(c jwt.MapClaims) { delete(c, "lark_user_id") }, 401},
				{"tag_other", "tenant-a", "agent-a", func(c jwt.MapClaims) { c["sub"] = "wimse://ai.feishu.cn/tenant/tenant-a" }, 401},
			} {
				caller := tagHTTPCaller(t, cfg, key, tc.profile, "employee", tc.tenant, tc.agent, exp, tc.change)
				f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, caller, "POST", p.path, p.id, agentHTTPCall), tc.status)
			}
			p.close(t, f)
			p = openAgentHTTPProtocol(t, f, kind, b)
			p.post(t, f, agentHTTPNotification, true)
			assertMultiAgentProbe(t, p.post(t, f, agentHTTPCall, false), b)
			p.close(t, f)
		})
	}
}

func TestTAGHTTPRejectsEveryMethodBeforeDispatch(t *testing.T) {
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			f, cfg, key, requests := newTAGHTTPFixture(t, kind)
			valid := tagHTTPCaller(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", time.Now().Add(time.Minute), nil)
			p := openAgentHTTPProtocol(t, f, kind, valid)
			p.post(t, f, agentHTTPNotification, true)
			for _, tc := range []struct {
				name    string
				status  int
				claims  func(jwt.MapClaims)
				headers func(http.Header)
			}{
				{name: "missing-platform-token", status: 401, headers: func(h http.Header) { h.Del("Authorization") }},
				{name: "wrong-platform-token", status: 401, headers: func(h http.Header) { h.Set("Authorization", "Bearer incorrect") }},
				{name: "missing-jwt", status: 401, headers: func(h http.Header) { h.Del(config.TAGIdentityHeader); h.Set("X-Aily-User", "employee") }},
				{name: "empty-jwt", status: 401, headers: func(h http.Header) { h.Set(config.TAGIdentityHeader, "") }},
				{name: "malformed-jwt", status: 401, headers: func(h http.Header) { h.Set(config.TAGIdentityHeader, "malformed") }},
				{name: "wrong-audience", status: 401, claims: func(c jwt.MapClaims) { c["aud"] = tagHTTPAudience + "/" }},
				{name: "expired", status: 401, claims: func(c jwt.MapClaims) {
					c["iat"] = time.Now().Add(-time.Minute).Unix()
					c["exp"] = time.Now().Add(-time.Second).Unix()
				}},
				{name: "missing-employee", status: 401, claims: func(c jwt.MapClaims) { delete(c, "lark_user_id"); c["lark_agent_id"] = "employee" }},
				{name: "untrusted-subject", status: 403, claims: func(c jwt.MapClaims) { c["sub"] = "wimse://ai.feishu.cn/tenant/unauthorized/agent/agent-a" }},
				{name: "duplicate-jwt", status: 400, headers: func(h http.Header) { h.Add(config.TAGIdentityHeader, h.Get(config.TAGIdentityHeader)) }},
				{name: "another-credential", status: 400, headers: func(h http.Header) { h.Set("X-Aily-Token", "invalid-extra") }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					bad := tagHTTPCaller(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", time.Now().Add(time.Minute), tc.claims)
					if tc.headers != nil {
						tc.headers(bad.headers)
					}
					for _, body := range []string{initMessage, agentHTTPNotification, agentHTTPList, agentHTTPCall} {
						f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, bad, "POST", p.path, p.id, body), tc.status)
					}
					if kind == "streamable-http" {
						f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, bad, "POST", "/mcp", "", initMessage), tc.status)
						for _, method := range []string{"GET", "DELETE"} {
							f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, bad, method, p.path, p.id, ""), tc.status)
						}
					} else {
						f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, bad, "GET", "/sse", "", ""), tc.status)
					}
				})
			}
			httpRPCResult(t, p.post(t, f, pingMessage, false), 2)
			if f.resolves.Load() != 0 || requests.Load() != 1 {
				t.Fatal("rejected requests dispatched or refreshed a known key")
			}
			p.close(t, f)
		})
	}
}

func TestTAGSSEStreamExpiresDespiteRenewal(t *testing.T) {
	f, cfg, key, _ := newTAGHTTPFixture(t, "sse")
	caller := tagHTTPCaller(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", time.Now().Add(2*time.Second), nil)
	p := openAgentHTTPProtocol(t, f, "sse", caller)
	p.post(t, f, agentHTTPNotification, true)
	p.caller = tagHTTPCaller(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", time.Now().Add(2*time.Minute), nil)
	httpRPCResult(t, p.post(t, f, pingMessage, false), 2)
	select {
	case _, open := <-p.stream.events:
		if open {
			t.Fatal("unexpected SSE event after renewal")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("renewal extended the initial TAG SSE stream")
	}
	awaitHTTP(t, func() bool { n, in := f.counts(); return n == 0 && in == 0 })
	fresh := openAgentHTTPProtocol(t, f, "sse", p.caller)
	fresh.post(t, f, agentHTTPNotification, true)
	httpRPCResult(t, fresh.post(t, f, pingMessage, false), 2)
	fresh.close(t, f)
}

func TestTAGHTTPStreamDeadlineAndExpiredSession(t *testing.T) {
	f, cfg, key, _ := newTAGHTTPFixture(t, "streamable-http")
	caller := tagHTTPCaller(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", time.Now().Add(time.Minute), nil)
	p := openAgentHTTPProtocol(t, f, "streamable-http", caller)
	p.post(t, f, agentHTTPNotification, true)
	expires := time.Now().Add(2 * time.Second)
	short := tagHTTPCaller(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", expires, nil)
	request := multiAgentHTTPRequest(t, f, short, "GET", p.path, p.id, "")
	type streamResult struct {
		status int
		err    error
	}
	closed := make(chan streamResult, 1)
	go func() {
		response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
		if err != nil {
			closed <- streamResult{err: err}
			return
		}
		_, err = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		closed <- streamResult{status: response.StatusCode, err: err}
	}()
	awaitHTTP(t, func() bool {
		f.rt.sessions.mu.Lock()
		defer f.rt.sessions.mu.Unlock()
		return f.rt.sessions.ids[p.id] != nil && f.rt.sessions.ids[p.id].stream
	})
	p.caller = tagHTTPCaller(t, cfg, key, "tag", "employee", "tenant-a", "agent-a", time.Now().Add(2*time.Minute), nil)
	httpRPCResult(t, p.post(t, f, pingMessage, false), 2)
	select {
	case result := <-closed:
		if result.err != nil || (result.status != http.StatusOK && result.status != http.StatusAccepted) {
			t.Fatalf("GET stream failed: status=%d, error=%v", result.status, result.err)
		}
		if time.Now().Before(time.Unix(expires.Unix(), 0)) {
			t.Fatal("GET stream ended before its token deadline")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("renewal extended the already-open TAG stream")
	}
	httpRPCResult(t, p.post(t, f, pingMessage, false), 2)
	f.rt.sessions.mu.Lock()
	f.rt.sessions.ids[p.id].expires = time.Now().Add(-time.Second)
	f.rt.sessions.mu.Unlock()
	f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, p.caller, "POST", p.path, p.id, pingMessage), 404)
	fresh := openAgentHTTPProtocol(t, f, "streamable-http", p.caller)
	fresh.post(t, f, agentHTTPNotification, true)
	fresh.close(t, f)
}
