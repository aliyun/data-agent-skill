package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibabacloud/data-agent-mcp-server/internal/config"
	"github.com/alibabacloud/data-agent-mcp-server/internal/dataagent"
	"github.com/alibabacloud/data-agent-mcp-server/internal/session"
	"github.com/alibabacloud/data-agent-mcp-server/internal/tenant"
	"github.com/golang-jwt/jwt/v5"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	agentHTTPList         = `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`
	agentHTTPCall         = `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"multi_agent_probe"}}`
	agentHTTPNotification = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
)

func multiAgentHTTPConfig() config.Config {
	return config.Config{
		HTTP: httpLimits(), WorkspaceID: "shared-workspace", CustomAgentID: "shared-backend", Mode: "pro",
		Identity: config.Identity{
			Enabled: true, RequireIdentity: true, Namespace: "multi-http", MaxTenants: 16,
			DefaultRole: &config.DefaultRole{RoleArn: "acs:ram::123456789012:role/synthetic-shared"},
			Agents: map[string]config.IdentityAgent{
				"sales": {
					AuthToken: "synthetic-http-sales-token", Headers: config.IdentityHeaders{Token: "X-Aily-Token", User: "X-Aily-User", Email: "X-Aily-Email"},
					JWT: config.AgentJWT{JWT: config.JWT{Enabled: true, Header: "X-Aily-JWT", Secret: "synthetic-http-sales-secret"}, TokenFormat: "raw"},
				},
				"support": {
					AuthToken: "synthetic-http-support-token", Headers: config.IdentityHeaders{Token: "x-aily-token", User: "x-aily-user", Email: "x-aily-email"},
					JWT: config.AgentJWT{JWT: config.JWT{Enabled: true, Header: "x-aily-jwt", Secret: "synthetic-http-support-secret"}, TokenFormat: "raw"},
				},
				"portal": {AuthToken: "synthetic-http-portal-token", TokenFormat: "bearer", Headers: config.IdentityHeaders{Token: "Authorization", Email: "X-Portal-Email"}},
			},
		},
	}
}

func newMultiAgentHTTPFixture(t *testing.T, kind string, cfg config.Config) *httpFixture {
	t.Helper()
	cfg.ApplyDefaults()
	if err := cfg.ValidateTransport("streamable-http"); err != nil {
		t.Fatal(err)
	}
	return newConfiguredHTTPFixture(t, kind, cfg)
}

type agentHTTPCaller struct {
	upstream, user, email, mode string
	headers                     http.Header
	principalID                 string
}

func multiAgentHTTPCaller(t *testing.T, cfg config.Config, upstream, user, email, mode string) agentHTTPCaller {
	t.Helper()
	a := cfg.Identity.Agents[upstream]
	h := make(http.Header)
	token := a.AuthToken
	if a.TokenFormat == "bearer" {
		token = "Bearer " + token
	}
	h.Set(a.Headers.Token, token)
	tenantID, agentID := "", ""
	if mode == "jwt" {
		tenantID, agentID = "same-tenant", "same-signed-agent"
		raw := signHTTPClaims(t, jwt.MapClaims{"user_id": user, "email": email, "tenant_id": tenantID, "agent_id": agentID, "exp": time.Now().Add(time.Hour).Unix()}, a.JWT.Secret)
		if a.JWT.TokenFormat == "bearer" {
			raw = "Bearer " + raw
		}
		h.Set(a.JWT.Header, raw)
		if a.Headers.User != "" {
			h.Set(a.Headers.User, "spoofed-header-user")
		}
		if a.Headers.Email != "" {
			h.Set(a.Headers.Email, "spoofed@example.test")
		}
	} else {
		if a.Headers.User != "" && user != "" {
			h.Set(a.Headers.User, user)
		}
		if a.Headers.Email != "" && email != "" {
			h.Set(a.Headers.Email, email)
		}
	}
	subjectKind, subject := "user_id", user
	if subject == "" {
		subjectKind, subject = "email", email
	}
	canonical, _ := json.Marshal([8]string{"principal-v3", cfg.Identity.Namespace, upstream, mode, tenantID, agentID, subjectKind, subject})
	return agentHTTPCaller{upstream: upstream, user: user, email: email, mode: mode, headers: h, principalID: fmt.Sprintf("%x", sha256.Sum256(canonical))}
}

func multiAgentHTTPRequest(t *testing.T, f *httpFixture, c agentHTTPCaller, method, path, id, body string) *http.Request {
	t.Helper()
	// Do not use the fixture's default Aily credentials for custom profiles.
	r := f.request(t, method, path, id, "", body)
	for name, values := range c.headers {
		r.Header[name] = append([]string(nil), values...)
	}
	return r
}

func installMultiAgentProbe(f *httpFixture, cfg config.Config) {
	defaults := SessionDefaults{CustomAgentID: cfg.CustomAgentID, Mode: cfg.Mode}
	f.s.SetResolver(func(ctx context.Context) (*session.Manager, *dataagent.Client, SessionDefaults, error) {
		f.resolves.Add(1)
		if tenant.PrincipalFromContext(ctx) == nil {
			return nil, nil, SessionDefaults{}, errors.New("missing verified principal")
		}
		// This local resolver cannot invoke STS or any Data Agent API.
		return &session.Manager{}, &dataagent.Client{}, defaults, nil
	})
	f.s.mcp.AddTool(mcp.NewTool("multi_agent_probe"), f.s.withTenant(func(scoped *Server, ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p := tenant.PrincipalFromContext(ctx)
		if p == nil || p.UpstreamAgentID == "" || scoped.defaults != defaults {
			return nil, errors.New("lost verified identity or scoped defaults")
		}
		payload, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(string(payload)), nil
	}))
}

func assertMultiAgentProbe(t *testing.T, body string, c agentHTTPCaller) {
	t.Helper()
	result := httpRPCResult(t, body, 4)
	var wire struct {
		IsError bool                          `json:"isError"`
		Content []struct{ Type, Text string } `json:"content"`
	}
	if err := json.Unmarshal(result, &wire); err != nil || wire.IsError || len(wire.Content) != 1 || wire.Content[0].Type != "text" {
		t.Fatalf("local tool failed: %s", result)
	}
	var p tenant.Principal
	if err := json.Unmarshal([]byte(wire.Content[0].Text), &p); err != nil {
		t.Fatal(err)
	}
	if p.UpstreamAgentID != c.upstream || p.ID != c.principalID || p.UserID != c.user || p.Email != c.email || p.AuthMode != c.mode {
		t.Fatalf("tool received another profile's context: %+v, want %+v", p, c)
	}
}

type agentHTTPProtocol struct {
	caller   agentHTTPCaller
	path, id string
	stream   *sseConnection
}

func (p *agentHTTPProtocol) post(t *testing.T, f *httpFixture, body string, notification bool) string {
	t.Helper()
	resp := f.do(t, multiAgentHTTPRequest(t, f, p.caller, "POST", p.path, p.id, body))
	want := http.StatusOK
	if p.stream != nil || notification {
		want = http.StatusAccepted
	}
	if p.stream == nil && p.id == "" {
		p.id = resp.Header.Get("Mcp-Session-Id")
	}
	result := statusHTTP(t, resp, want)
	if p.stream != nil && !notification {
		result = p.stream.next(t)
	}
	awaitHTTP(t, func() bool { _, inflight := f.counts(); return inflight == 0 })
	return result
}

func openAgentHTTPProtocol(t *testing.T, f *httpFixture, kind string, caller agentHTTPCaller) *agentHTTPProtocol {
	t.Helper()
	p := &agentHTTPProtocol{caller: caller, path: "/mcp"}
	if kind == "sse" {
		p.stream = f.connectSSERequest(t, multiAgentHTTPRequest(t, f, caller, "GET", "/sse", "", ""))
		p.path = "/message?sessionId=" + p.stream.id
	}
	if result := httpRPCResult(t, p.post(t, f, initMessage, false), 1); !strings.Contains(string(result), "protocolVersion") {
		t.Fatalf("initialize failed: %s", result)
	}
	if p.stream == nil && p.id == "" {
		t.Fatal("initialize did not issue a session ID")
	}
	return p
}

func (p *agentHTTPProtocol) close(t *testing.T, f *httpFixture) {
	t.Helper()
	if p.stream != nil {
		_ = p.stream.response.Body.Close()
	} else {
		statusHTTP(t, f.do(t, multiAgentHTTPRequest(t, f, p.caller, "DELETE", p.path, p.id, "")), http.StatusOK)
	}
}

func TestMultiAgentHTTPGoldenLifecycleAndSessionOwnership(t *testing.T) {
	for _, kind := range []string{"streamable-http", "sse"} {
		for _, mixedFormats := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixed-formats=%t", kind, mixedFormats), func(t *testing.T) {
				cfg := multiAgentHTTPConfig()
				if mixedFormats {
					support := cfg.Identity.Agents["support"]
					support.TokenFormat = "bearer"
					cfg.Identity.Agents["support"] = support
					sales := cfg.Identity.Agents["sales"]
					sales.JWT.Header, sales.JWT.TokenFormat = "Authorization", "bearer"
					cfg.Identity.Agents["sales"] = sales
				}
				f := newMultiAgentHTTPFixture(t, kind, cfg)
				installMultiAgentProbe(f, cfg)
				callers := []agentHTTPCaller{
					multiAgentHTTPCaller(t, cfg, "sales", "same-user", "", "headers"),
					multiAgentHTTPCaller(t, cfg, "support", "same-user", "", "headers"),
					multiAgentHTTPCaller(t, cfg, "portal", "", "portal@example.test", "headers"),
					multiAgentHTTPCaller(t, cfg, "sales", "same-user", "signed@example.test", "jwt"),
					multiAgentHTTPCaller(t, cfg, "support", "same-user", "signed@example.test", "jwt"),
				}
				var protocols []*agentHTTPProtocol
				for _, c := range callers {
					p := openAgentHTTPProtocol(t, f, kind, c)
					p.post(t, f, agentHTTPNotification, true)
					if result := httpRPCResult(t, p.post(t, f, agentHTTPList, false), 3); !strings.Contains(string(result), `"multi_agent_probe"`) {
						t.Fatalf("local tool not listed: %s", result)
					}
					assertMultiAgentProbe(t, p.post(t, f, agentHTTPCall, false), c)
					httpRPCResult(t, p.post(t, f, pingMessage, false), 2)
					protocols = append(protocols, p)
				}
				for i, p := range protocols {
					other := callers[(i+1)%len(callers)]
					for _, body := range []string{initMessage, agentHTTPList, pingMessage, agentHTTPCall, agentHTTPNotification} {
						f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, other, "POST", p.path, p.id, body), http.StatusNotFound)
					}
					if kind == "streamable-http" {
						for _, method := range []string{"GET", "DELETE"} {
							f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, other, method, p.path, p.id, ""), http.StatusNotFound)
						}
					} else {
						f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, other, "GET", "/sse?sessionId="+p.stream.id, "", ""), http.StatusNotFound)
					}
					// Same profile, another user must also be treated as an unknown owner.
					anotherUser := multiAgentHTTPCaller(t, cfg, p.caller.upstream, "another-user", "another@example.test", p.caller.mode)
					if p.caller.upstream == "portal" {
						anotherUser = multiAgentHTTPCaller(t, cfg, "portal", "", "another@example.test", "headers")
					}
					f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, anotherUser, "POST", p.path, p.id, agentHTTPNotification), http.StatusNotFound)
					// A rejected DELETE/message must not damage the legitimate session.
					httpRPCResult(t, p.post(t, f, pingMessage, false), 2)
				}
				if f.resolves.Load() != int64(len(callers)) {
					t.Fatalf("unexpected tenant dispatches: %d", f.resolves.Load())
				}
				for _, p := range protocols {
					p.close(t, f)
				}
				awaitHTTP(t, func() bool { n, in := f.counts(); return n == 0 && in == 0 })
			})
		}
	}
}

func TestMultiAgentHTTPRejectsInvalidCredentialsBeforeDispatch(t *testing.T) {
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			cfg := multiAgentHTTPConfig()
			f := newMultiAgentHTTPFixture(t, kind, cfg)
			caller := multiAgentHTTPCaller(t, cfg, "sales", "same-user", "", "headers")
			p := openAgentHTTPProtocol(t, f, kind, caller)
			for _, tc := range []struct {
				name   string
				mutate func(http.Header)
				status int
			}{
				{"missing-token", func(h http.Header) { h.Del("X-Aily-Token") }, 401},
				{"empty-token", func(h http.Header) { h.Set("X-Aily-Token", "") }, 401},
				{"wrong-token", func(h http.Header) { h.Set("X-Aily-Token", "wrong") }, 401},
				{"no-identity", func(h http.Header) { h.Del("X-Aily-User") }, 401},
				{"other-profile-identity", func(h http.Header) { h.Del("X-Aily-User"); h.Set("X-Portal-Email", "portal@example.test") }, 401},
				{"two-matches", func(h http.Header) { h.Set("Authorization", "Bearer "+cfg.Identity.Agents["portal"].AuthToken) }, 401},
				{"extra-invalid-authorization", func(h http.Header) { h.Set("Authorization", "invalid") }, 400},
				{"extra-empty-authorization", func(h http.Header) { h.Set("Authorization", "") }, 400},
				{"duplicate-case-variant", func(h http.Header) { h["x-aily-token"] = []string{cfg.Identity.Agents["sales"].AuthToken} }, 400},
				{"duplicate-jwt", func(h http.Header) { h["X-Aily-Jwt"] = []string{"one", "two"} }, 400},
				{"comma-user", func(h http.Header) { h.Set("X-Aily-User", "one,two") }, 400},
				{"duplicate-unused-profile-email", func(h http.Header) { h["X-Portal-Email"] = []string{"one", "two"} }, 400},
				{"present-empty-jwt", func(h http.Header) { h.Set("X-Aily-JWT", "") }, 401},
				{"bad-jwt", func(h http.Header) { h.Set("X-Aily-JWT", "malformed") }, 401},
				{"other-agent-signing-key", func(h http.Header) {
					h.Set("X-Aily-JWT", signHTTPClaims(t, jwt.MapClaims{"user_id": "same-user", "exp": time.Now().Add(time.Hour).Unix()}, cfg.Identity.Agents["support"].JWT.Secret))
				}, 401},
			} {
				t.Run(tc.name, func(t *testing.T) {
					bad := caller
					bad.headers = caller.headers.Clone()
					tc.mutate(bad.headers)
					// Authentication is required on every POST, including notifications.
					for _, body := range []string{pingMessage, agentHTTPNotification} {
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
			// net/http refuses CR/LF/NUL on the wire; exercise the middleware directly.
			for _, value := range []string{"one\rtwo", "one\ntwo", "one\x00two"} {
				req := multiAgentHTTPRequest(t, f, caller, "POST", p.path, p.id, pingMessage)
				req.Header.Set("X-Portal-Email", value)
				w := httptest.NewRecorder()
				f.rt.ServeHTTP(w, req)
				if w.Code != http.StatusBadRequest {
					t.Fatalf("control character accepted: %d", w.Code)
				}
			}
			httpRPCResult(t, p.post(t, f, pingMessage, false), 2)
			if f.resolves.Load() != 0 {
				t.Fatal("authentication/control-plane request reached resolver")
			}
			p.close(t, f)
		})
	}
}

func TestMultiAgentHTTPRequiredClaimsCannotFallback(t *testing.T) {
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			cfg := multiAgentHTTPConfig()
			a := cfg.Identity.Agents["sales"]
			a.JWT.RequiredClaims = &config.JWTRequiredClaims{TenantID: "same-tenant", AgentID: "same-signed-agent"}
			cfg.Identity.Agents["sales"] = a
			f := newMultiAgentHTTPFixture(t, kind, cfg)
			valid := multiAgentHTTPCaller(t, cfg, "sales", "same-user", "", "jwt")
			p := openAgentHTTPProtocol(t, f, kind, valid)
			for _, claims := range []jwt.MapClaims{nil, {"user_id": "same-user"}, {"user_id": "same-user", "tenant_id": "wrong", "agent_id": "same-signed-agent"}, {"user_id": "same-user", "tenant_id": "same-tenant", "agent_id": "wrong"}} {
				bad := multiAgentHTTPCaller(t, cfg, "sales", "same-user", "", "headers")
				if claims != nil {
					claims["exp"] = time.Now().Add(time.Hour).Unix()
					bad.headers.Set(a.JWT.Header, signHTTPClaims(t, claims, a.JWT.Secret))
				}
				f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, bad, "POST", p.path, p.id, agentHTTPNotification), 401)
			}
			httpRPCResult(t, p.post(t, f, pingMessage, false), 2)
			p.close(t, f)
		})
	}
}

func TestMultiAgentHTTPSessionCapacityIsGlobal(t *testing.T) {
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			cfg := multiAgentHTTPConfig()
			cfg.HTTP.MaxSessions, cfg.HTTP.MaxSessionsPerPrincipal = 2, 2
			f := newMultiAgentHTTPFixture(t, kind, cfg)
			a := openAgentHTTPProtocol(t, f, kind, multiAgentHTTPCaller(t, cfg, "sales", "same-user", "", "headers"))
			b := openAgentHTTPProtocol(t, f, kind, multiAgentHTTPCaller(t, cfg, "support", "same-user", "", "headers"))
			third := multiAgentHTTPCaller(t, cfg, "portal", "", "email@example.test", "headers")
			method, path, body := "POST", "/mcp", initMessage
			if kind == "sse" {
				method, path, body = "GET", "/sse", ""
			}
			f.rejectBeforeDispatch(t, multiAgentHTTPRequest(t, f, third, method, path, "", body), http.StatusTooManyRequests)
			a.close(t, f)
			awaitHTTP(t, func() bool { n, _ := f.counts(); return n == 1 })
			c := openAgentHTTPProtocol(t, f, kind, third)
			b.close(t, f)
			c.close(t, f)
			awaitHTTP(t, func() bool { n, in := f.counts(); return n == 0 && in == 0 })
			if f.resolves.Load() != 0 {
				t.Fatal("session capacity check initialized tenant")
			}
		})
	}
}

func TestMultiAgentHTTPConcurrentToolContexts(t *testing.T) {
	cfg := multiAgentHTTPConfig()
	f := newMultiAgentHTTPFixture(t, "streamable-http", cfg)
	installMultiAgentProbe(f, cfg)
	callers := []agentHTTPCaller{
		multiAgentHTTPCaller(t, cfg, "sales", "same-user", "", "headers"),
		multiAgentHTTPCaller(t, cfg, "support", "same-user", "signed@example.test", "jwt"),
		multiAgentHTTPCaller(t, cfg, "portal", "", "email@example.test", "headers"),
	}
	var protocols []*agentHTTPProtocol
	for _, c := range callers {
		protocols = append(protocols, openAgentHTTPProtocol(t, f, "streamable-http", c))
	}
	var wg sync.WaitGroup
	for _, p := range protocols {
		wg.Add(1)
		go func(p *agentHTTPProtocol) {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				resp := f.do(t, multiAgentHTTPRequest(t, f, p.caller, "POST", p.path, p.id, agentHTTPCall))
				assertMultiAgentProbe(t, statusHTTP(t, resp, http.StatusOK), p.caller)
			}
		}(p)
	}
	wg.Wait()
	if f.resolves.Load() != int64(8*len(callers)) {
		t.Fatalf("tool dispatch count=%d", f.resolves.Load())
	}
	for _, p := range protocols {
		p.close(t, f)
	}
	awaitHTTP(t, func() bool { n, in := f.counts(); return n == 0 && in == 0 })
}
