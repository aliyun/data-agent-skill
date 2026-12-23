package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const validTAGSubject = "wimse://ai.feishu.cn/tenant/tenant-1/agent/agent-1"

const tagAgentYAML = `identity:
  enabled: true
  require_identity: true
  default_role:
    role_arn: shared-role
  agents:
    tagged:
      auth_token: synthetic-tag-token
      token_format: bearer
      headers:
        token: Authorization
      jwt:
        enabled: true
        provider: feishu_tag
        tag:
          jwks_url: https://keys.example.invalid/jwks
          audience: https://mcp.example.invalid/mcp
          allowed_subjects:
            - wimse://ai.feishu.cn/tenant/tenant-1/agent/agent-1
`

func tagAgent() IdentityAgent {
	return IdentityAgent{
		AuthToken: "synthetic-tag-token", TokenFormat: "bearer",
		Headers: IdentityHeaders{Token: "Authorization"},
		JWT: AgentJWT{
			JWT: JWT{Enabled: true}, Provider: JWTProviderFeishuTAG,
			Tag: &TAGJWTConfig{
				JWKSURL:         "https://keys.example.invalid/jwks",
				Audience:        "https://mcp.example.invalid/mcp",
				AllowedSubjects: []string{validTAGSubject},
			},
		},
	}
}

func tagConfig() Config {
	c := multiConfig()
	c.Identity.Agents = map[string]IdentityAgent{"tagged": tagAgent()}
	return c
}

func TestParseTAGSubject(t *testing.T) {
	for _, ids := range [][2]string{
		{"tenant-1", "agent-1"}, {"T_1", "A.2"}, {"001234567890123456789", "00012345678901234567890"},
		{"企业", "智能体"}, {strings.Repeat("t", maxTAGIdentityBytes), strings.Repeat("a", maxTAGIdentityBytes)},
	} {
		value := tagSubjectPrefix + ids[0] + "/agent/" + ids[1]
		tenantID, agentID, err := ParseTAGSubject(value)
		if err != nil || tenantID != ids[0] || agentID != ids[1] {
			t.Fatalf("subject did not retain exact identity segments: %v", err)
		}
	}
	invalid := []string{
		"", "wimse://ai.feishu.cn", "wimse://ai.feishu.cn/tenant/tenant-1", validTAGSubject + "/",
		validTAGSubject + "/extra", tagSubjectPrefix + "/agent/a", tagSubjectPrefix + "t/agent/",
		tagSubjectPrefix + "t/agents/a", tagSubjectPrefix + "t/extra/agent/a",
		strings.Replace(validTAGSubject, "wimse:", "WIMSE:", 1), strings.Replace(validTAGSubject, "wimse:", "https:", 1),
		strings.Replace(validTAGSubject, "ai.feishu.cn", "AI.feishu.cn", 1),
		strings.Replace(validTAGSubject, "ai.feishu.cn", "ai.feishu.cn:443", 1),
		strings.Replace(validTAGSubject, "ai.feishu.cn", "user@ai.feishu.cn", 1),
		strings.Replace(validTAGSubject, "ai.feishu.cn", "ai.feishu.cn.", 1),
		validTAGSubject + "?", validTAGSubject + "?x=1", validTAGSubject + "#", validTAGSubject + "#fragment",
		" " + validTAGSubject, validTAGSubject + " ", validTAGSubject + "\n", validTAGSubject + "\x00",
		validTAGSubject + string([]byte{0xff}), strings.Repeat("a", maxTAGURLBytes+1),
	}
	for _, segment := range []string{
		"*", "a*", "?", "[ab]", "{a,b}", ".", "..", "%2e", "%2E%2E", "a%2fb", "a%2Fb", "a%5cb",
		"%74", "%252f", "%", "a\\b", "a/b", " a", "a ", "a b", "a\u00a0b", "a\tb", "a\x7fb",
		"a<b", "a>b", "a\"b", "a|b", "a`b", "a^b", strings.Repeat("a", maxTAGIdentityBytes+1),
	} {
		invalid = append(invalid, tagSubjectPrefix+segment+"/agent/a", tagSubjectPrefix+"t/agent/"+segment)
	}
	for n, value := range invalid {
		t.Run(fmt.Sprintf("invalid-%d", n), func(t *testing.T) {
			tenantID, agentID, err := ParseTAGSubject(value)
			if err == nil || tenantID != "" || agentID != "" || err.Error() != "invalid Feishu TAG subject" {
				t.Fatalf("invalid subject must fail without partial identities or raw values: %v", err)
			}
		})
	}
}

func TestTAGLoadDefaultsAndCoexistence(t *testing.T) {
	clearEnv(t)
	body := tagAgentYAML + `    signed:
      auth_token: synthetic-hs-token
      headers: {token: X-HS-Token}
      jwt: {enabled: true, secret: synthetic-hs-key, header: X-HS-JWT}
    headers:
      auth_token: synthetic-header-token
      headers: {token: X-Header-Token, user: X-User}
`
	for _, transport := range []string{"stdio", "sse", "streamable-http"} {
		t.Run(transport, func(t *testing.T) {
			t.Setenv("MCP_TRANSPORT", transport)
			writeConfig(t, body)
			cfg, _, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			a := cfg.Identity.Agents["tagged"]
			if a.JWT.Provider != JWTProviderFeishuTAG || a.JWT.Header != TAGIdentityHeader || a.JWT.TokenFormat != "raw" ||
				a.SessionNameClaim != "user_id" || a.Prefix("tagged") != "tagged" || a.JWT.Tag.AllowedSubjects[0] != validTAGSubject ||
				a.Headers.User != "" || a.Headers.Email != "" || len(a.JWT.AllSecrets()) != 0 {
				t.Fatal("TAG defaults or exact configuration were lost")
			}
			if cfg.Identity.Agents["signed"].JWT.Provider != JWTProviderHS256 || cfg.Identity.Agents["headers"].JWT.Provider != JWTProviderHS256 ||
				cfg.Identity.Agents["headers"].JWT.Header != "" || cfg.Identity.JWT.Header != "" || cfg.Identity.Headers != (IdentityHeaders{}) {
				t.Fatal("TAG must not change HS256/header or global legacy defaults")
			}
			if !reflect.DeepEqual(cfg.Identity.CredentialHeaders(), []string{"Authorization", "X-Header-Token", "X-Hs-Jwt", "X-Hs-Token", "X-Tag-Identity-Token"}) {
				t.Fatal("TAG header was not registered as a credential channel")
			}
			if err := cfg.ValidateTransport(transport); err != nil {
				t.Fatal(err)
			}
			before := cfg
			cfg.ApplyDefaults()
			if !reflect.DeepEqual(before, cfg) {
				t.Fatal("TAG defaults are not idempotent")
			}
		})
	}
	for _, claim := range []string{"user_id", "email", "tenant_id", "agent_id"} {
		writeConfig(t, tagAgentYAML+"      session_name_claim: "+claim+"\n      session_name_prefix: ''\n")
		cfg, _, err := Load()
		if err != nil || cfg.Identity.Agents["tagged"].SessionNameClaim != claim || cfg.Identity.Agents["tagged"].Prefix("tagged") != "" {
			t.Fatalf("supported TAG audit claim or explicit empty prefix rejected: %v", err)
		}
	}
	writeConfig(t, strings.Replace(tagAgentYAML, "        provider: feishu_tag", "        provider: feishu_tag\n        header: x-TaG-Identity-ToKeN\n        token_format: raw", 1))
	cfg, _, err := Load()
	if err != nil || cfg.Identity.Agents["tagged"].JWT.Header != "x-TaG-Identity-ToKeN" {
		t.Fatalf("case-insensitive standard header must remain verbatim: %v", err)
	}
}

func TestTAGDefaultsDeepCopy(t *testing.T) {
	original := tagConfig()
	a := original.Identity.Agents["tagged"]
	a.SessionNamePrefix = ptr("feishu")
	original.Identity.Agents["tagged"] = a
	copy := original
	copy.ApplyDefaults()
	if original.Identity.Agents["tagged"].JWT.Header != "" || original.Identity.Agents["tagged"].JWT.TokenFormat != "" {
		t.Fatal("defaulting mutated the source map")
	}
	frozen := copy.Identity.Agents["tagged"]
	if frozen.JWT.Tag == a.JWT.Tag || frozen.SessionNamePrefix == a.SessionNamePrefix {
		t.Fatal("mutable profile pointers were not copied")
	}
	a.JWT.Tag.JWKSURL = "https://changed.invalid/jwks"
	a.JWT.Tag.Audience = "https://changed.invalid/mcp"
	a.JWT.Tag.AllowedSubjects[0] = tagSubjectPrefix + "other/agent/other"
	*a.SessionNamePrefix = "changed"
	original.Identity.DefaultRole.RoleArn = "changed"
	delete(original.Identity.Agents, "tagged")
	if frozen.JWT.Tag.JWKSURL != "https://keys.example.invalid/jwks" || frozen.JWT.Tag.Audience != "https://mcp.example.invalid/mcp" ||
		frozen.JWT.Tag.AllowedSubjects[0] != validTAGSubject || frozen.Prefix("tagged") != "feishu" || copy.Identity.DefaultRole.RoleArn != "shared-role" {
		t.Fatal("TAG configuration snapshot still aliases mutable source data")
	}
	before := copy
	copy.ApplyDefaults()
	if !reflect.DeepEqual(before, copy) || before.Identity.Agents["tagged"].JWT.Tag == copy.Identity.Agents["tagged"].JWT.Tag {
		t.Fatal("repeated defaulting must be idempotent and make an independent snapshot")
	}
	for _, subjects := range [][]string{nil, {}} {
		c := tagConfig()
		a := c.Identity.Agents["tagged"]
		a.JWT.Tag.AllowedSubjects = subjects
		c.ApplyDefaults()
		got := c.Identity.Agents["tagged"].JWT.Tag.AllowedSubjects
		if !reflect.DeepEqual(got, subjects) {
			t.Fatal("copy must preserve nil versus explicit empty subject lists")
		}
	}
}

func TestTAGHandBuiltValidation(t *testing.T) {
	for name, mutate := range map[string]func(*IdentityAgent){
		"missing platform token": func(a *IdentityAgent) { a.AuthToken = "" },
		"missing token header":   func(a *IdentityAgent) { a.Headers.Token = "" },
		"JWT disabled":           func(a *IdentityAgent) { a.JWT.Enabled = false },
		"bearer JWT":             func(a *IdentityAgent) { a.JWT.TokenFormat = "bearer" },
		"legacy JWT header":      func(a *IdentityAgent) { a.JWT.Header = "x-aily-jwt" },
		"other JWT header":       func(a *IdentityAgent) { a.JWT.Header = "X-Other" },
		"conflicting JWT header": func(a *IdentityAgent) { a.Headers.Token = TAGIdentityHeader },
		"user header":            func(a *IdentityAgent) { a.Headers.User = "X-User" },
		"email header":           func(a *IdentityAgent) { a.Headers.Email = "X-Email" },
		"HMAC key":               func(a *IdentityAgent) { a.JWT.Secret = "SENSITIVE_VALUE" },
		"HMAC key list":          func(a *IdentityAgent) { a.JWT.Secrets = []string{"SENSITIVE_VALUE"} },
		"empty HMAC key list":    func(a *IdentityAgent) { a.JWT.Secrets = []string{} },
		"HMAC environment":       func(a *IdentityAgent) { a.JWT.SecretEnv = "TAG_TEST_SECRET" },
		"claims":                 func(a *IdentityAgent) { a.JWT.RequiredClaims = &JWTRequiredClaims{} },
		"missing tag":            func(a *IdentityAgent) { a.JWT.Tag = nil },
		"empty tag":              func(a *IdentityAgent) { a.JWT.Tag = &TAGJWTConfig{} },
		"missing scope":          func(a *IdentityAgent) { a.JWT.Tag.AllowedSubjects = nil },
		"empty subjects with tenant": func(a *IdentityAgent) {
			a.JWT.Tag.AllowedSubjects = []string{}
			a.JWT.Tag.AllowedTenantID = "tenant-1"
		},
		"invalid tenant":             func(a *IdentityAgent) { a.JWT.Tag.AllowedTenantID = "tenant-*" },
		"duplicate subjects":         func(a *IdentityAgent) { a.JWT.Tag.AllowedSubjects = []string{validTAGSubject, validTAGSubject} },
		"partial subject":            func(a *IdentityAgent) { a.JWT.Tag.AllowedSubjects = []string{"agent-1"} },
		"old enterprise email claim": func(a *IdentityAgent) { a.SessionNameClaim = "enterprise_email" },
		"old employee claim":         func(a *IdentityAgent) { a.SessionNameClaim = "employee_no" },
		"unknown claim":              func(a *IdentityAgent) { a.SessionNameClaim = "lark_user_id" },
		"unknown provider":           func(a *IdentityAgent) { a.JWT.Provider = "SENSITIVE_VALUE" },
		"provider uppercase":         func(a *IdentityAgent) { a.JWT.Provider = "FEISHU_TAG" },
		"hs256 with tag":             func(a *IdentityAgent) { a.JWT.Provider = JWTProviderHS256 },
		"omitted provider with tag":  func(a *IdentityAgent) { a.JWT.Provider = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c := tagConfig()
			a := c.Identity.Agents["tagged"]
			mutate(&a)
			c.Identity.Agents["tagged"] = a
			c.ApplyDefaults()
			if err := c.ValidateTransport("streamable-http"); err == nil || strings.Contains(err.Error(), "SENSITIVE_VALUE") {
				t.Fatalf("invalid TAG configuration accepted or leaked values: %v", err)
			}
		})
	}
	for _, transport := range []string{"sse", "streamable-http"} {
		for _, mutate := range []func(*Config){
			func(c *Config) { c.Identity.Enabled = false },
			func(c *Config) { c.Identity.RequireIdentity = false },
			func(c *Config) { a := c.Identity.Agents["tagged"]; c.Identity.Agents["duplicate"] = a },
			func(c *Config) { c.Identity.AuthToken = "SENSITIVE_VALUE" },
			func(c *Config) {
				c.Identity.Agents["headers"] = IdentityAgent{AuthToken: "synthetic-other-token", Headers: IdentityHeaders{Token: "X-Other-Token", User: TAGIdentityHeader}}
			},
		} {
			c := tagConfig()
			mutate(&c)
			c.ApplyDefaults()
			if err := c.ValidateTransport(transport); err == nil || strings.Contains(err.Error(), "SENSITIVE_VALUE") {
				t.Fatalf("TAG bypassed existing token, transport or header constraints: %v", err)
			}
		}
	}
}

func TestTAGURLsAreBoundedHTTPSAndVerbatim(t *testing.T) {
	invalid := []string{
		"", "http://keys.example.invalid/jwks", "/jwks", "//keys.example.invalid/jwks", "https:opaque",
		"https:///jwks", "https://:443/jwks", "https://user@keys.example.invalid/jwks",
		"https://user:password@keys.example.invalid/jwks", "https://keys.example.invalid/jwks#fragment",
		"https://keys.example.invalid/jwks#", " https://keys.example.invalid/jwks", "https://keys.example.invalid/jwks ",
		"https://keys.example.invalid/a b", "https://keys.example.invalid/\n", "https://keys.example.invalid/%zz",
		"https://keys.example.invalid\\evil/jwks", "https://keys.example.invalid:bad/jwks",
		"https://keys.example.invalid/" + strings.Repeat("a", maxTAGURLBytes),
	}
	for _, field := range []string{"jwks_url", "audience"} {
		for n, value := range invalid {
			t.Run(fmt.Sprintf("%s/invalid-%d", field, n), func(t *testing.T) {
				c := tagConfig()
				a := c.Identity.Agents["tagged"]
				if field == "jwks_url" {
					a.JWT.Tag.JWKSURL = value
				} else {
					a.JWT.Tag.Audience = value
				}
				c.ApplyDefaults()
				if c.ValidateTransport("sse") == nil {
					t.Fatal("invalid TAG HTTPS URL accepted")
				}
			})
		}
	}
	for _, audience := range []string{
		"https://MCP.example.invalid/mcp/", "https://mcp.example.invalid/MCP?version=1", "https://mcp.example.invalid/mcp%2Fservice",
	} {
		clearEnv(t)
		writeConfig(t, strings.Replace(tagAgentYAML, "https://mcp.example.invalid/mcp", audience, 1))
		c, _, err := Load()
		if err != nil || c.Identity.Agents["tagged"].JWT.Tag.Audience != audience {
			t.Fatalf("audience must remain verbatim: %v", err)
		}
	}
}

func TestTAGTenantAuthorizationYAML(t *testing.T) {
	clearEnv(t)
	const subjects = "          allowed_subjects:\n            - " + validTAGSubject + "\n"
	const tenantLine = "          allowed_tenant_id: "
	const tenantID = "001234567890123456789"
	tenantOnly := strings.Replace(tagAgentYAML, subjects, tenantLine+"'"+tenantID+"'\n", 1)
	for _, body := range []string{tenantOnly, tenantOnly + subjects} {
		writeConfig(t, body)
		cfg, _, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.ValidateTransport("streamable-http"); err != nil {
			t.Fatal(err)
		}
		tag := cfg.Identity.Agents["tagged"].JWT.Tag
		wantSubjects := []string(nil)
		if body != tenantOnly {
			wantSubjects = []string{validTAGSubject}
		}
		if tag.AllowedTenantID != tenantID || !reflect.DeepEqual(tag.AllowedSubjects, wantSubjects) {
			t.Fatal("decoded tenant ID or subject allowlist changed")
		}
	}
	for _, invalid := range []string{
		"''", "null", "123", "true", "[]", "{}", "'*'", "'tenant-*'", "' tenant-1'", "'tenant/extra'",
		"'wimse://ai.feishu.cn/tenant/tenant-1'", "'tenant%2D1'", "'.'", "'..'",
	} {
		rejectMultiYAML(t, strings.Replace(tagAgentYAML, subjects, tenantLine+invalid+"\n", 1))
	}
	for _, invalid := range []string{"[]", "null", "['agent-1']"} {
		rejectMultiYAML(t, tenantOnly+"          allowed_subjects: "+invalid+"\n")
	}
}

func TestTAGStrictYAMLInvalidMatrix(t *testing.T) {
	clearEnv(t)
	for _, value := range []string{"''", "null", "123", "true", "[]", "{}", "HS256", "unknown"} {
		rejectMultiYAML(t, strings.Replace(tagAgentYAML, "provider: feishu_tag", "provider: "+value, 1))
	}
	for _, value := range []string{"null", "''", "[]", "{}", "SENSITIVE_VALUE"} {
		start := strings.Index(tagAgentYAML, "        tag:\n")
		rejectMultiYAML(t, tagAgentYAML[:start]+"        tag: "+value+"\n")
	}
	for _, field := range []string{
		"secret: ''", "secret: SENSITIVE_VALUE", "secret: null", "secret_env: ''", "secret_env: TAG_TEST_SECRET", "secret_env: null",
		"secrets: []", "secrets: [SENSITIVE_VALUE]", "secrets: null", "required_claims: {}", "required_claims: null",
		"required_claims: {tenant_id: tenant, agent_id: agent}", "unknown: SENSITIVE_VALUE", "issuer: https://ai.feishu.cn", "algorithm: RS256",
		"enabled: false", "enabled: null", "header: ''", "header: null", "header: x-aily-jwt", "token_format: ''", "token_format: bearer", "token_format: null",
	} {
		body := tagAgentYAML
		if strings.HasPrefix(field, "enabled:") {
			body = strings.Replace(body, "        enabled: true", "        "+field, 1)
		} else {
			body = strings.Replace(body, "        tag:\n", "        "+field+"\n        tag:\n", 1)
		}
		rejectMultiYAML(t, body)
	}
	for _, field := range []string{"user: X-User", "user: ''", "email: X-Email", "email: ''"} {
		rejectMultiYAML(t, strings.Replace(tagAgentYAML, "        token: Authorization", "        token: Authorization\n        "+field, 1))
	}
	for _, field := range []string{"jwks_url", "audience"} {
		original := "jwks_url: https://keys.example.invalid/jwks"
		if field == "audience" {
			original = "audience: https://mcp.example.invalid/mcp"
		}
		for _, value := range []string{"''", "null", "123", "true", "[]", "{}", "http://example.invalid/path", "https://user@example.invalid/path", "https://example.invalid/path#"} {
			rejectMultiYAML(t, strings.Replace(tagAgentYAML, original, field+": "+value, 1))
		}
		rejectMultiYAML(t, strings.Replace(tagAgentYAML, "          "+original+"\n", "", 1))
	}
	original := "          allowed_subjects:\n            - " + validTAGSubject + "\n"
	for _, value := range []string{"null", "''", "123", "true", "{}", "[]", "[null]", "[123]", "[true]", "[{}]", "[[]]", "['']", "[agent-1]", "['" + validTAGSubject + "', '" + validTAGSubject + "']", "['" + validTAGSubject + "?']", "['" + tagSubjectPrefix + "*/agent/a']"} {
		rejectMultiYAML(t, strings.Replace(tagAgentYAML, original, "          allowed_subjects: "+value+"\n", 1))
	}
	rejectMultiYAML(t, strings.Replace(tagAgentYAML, original, "", 1))
	rejectMultiYAML(t, strings.Replace(tagAgentYAML, "provider: feishu_tag", "provider: hs256", 1))
	rejectMultiYAML(t, strings.Replace(tagAgentYAML, "        provider: feishu_tag\n", "", 1))
	rejectMultiYAML(t, strings.Replace(tagAgentYAML, "          audience:", "          extra: SENSITIVE_VALUE\n          audience:", 1))
	rejectMultiYAML(t, tagAgentYAML+"          jwks_url: https://keys.example.invalid/duplicate\n")
	for _, claim := range []string{"enterprise_email", "employee_no", "lark_user_id", "SENSITIVE_VALUE"} {
		rejectMultiYAML(t, tagAgentYAML+"      session_name_claim: "+claim+"\n")
	}
}

func TestTAGYAMLAliasesAndMergesCannotHideMixing(t *testing.T) {
	clearEnv(t)
	body := `tag: &tag
  jwks_url: https://keys.example.invalid/jwks
  audience: https://mcp.example.invalid/mcp
  allowed_subjects: [&subject wimse://ai.feishu.cn/tenant/t/agent/a]
profile: &profile
  auth_token: synthetic-tag-token
  headers: {token: Authorization}
  jwt: {enabled: true, provider: feishu_tag, tag: *tag}
identity:
  enabled: true
  default_role: {role_arn: shared-role}
  agents: {tagged: *profile}
`
	writeConfig(t, body)
	if _, _, err := Load(); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"secret: ''", "secret_env: ''", "secrets: []", "required_claims: {}"} {
		rejectMultiYAML(t, "mixed: &mixed {"+field+"}\n"+strings.Replace(body, "jwt: {enabled: true,", "jwt: {<<: *mixed, enabled: true,", 1))
	}
	for _, field := range []string{"header: ''", "token_format: ''", "provider: hs256", "provider: ''"} {
		rejectMultiYAML(t, "mixed: &mixed {"+field+"}\n"+strings.Replace(body, "jwt: {enabled: true,", "jwt: {<<: *mixed, enabled: true,", 1))
	}
	rejectMultiYAML(t, strings.Replace(body, "headers: {token: Authorization}", "headers: {token: Authorization, user: ''}", 1))
	rejectMultiYAML(t, strings.Replace(body, "tag: *tag", "tag: {<<: *tag, audience: null}", 1))
	rejectMultiYAML(t, strings.Replace(body, "tag: *tag", "tag: {<<: *tag, unknown: SENSITIVE_VALUE}", 1))
	rejectMultiYAML(t, strings.Replace(body, "allowed_subjects: [&subject "+tagSubjectPrefix+"t/agent/a]", "allowed_subjects: [&subject "+tagSubjectPrefix+"t/agent/a, *subject]", 1))
	rejectMultiYAML(t, "bad: &bad {audience: ''}\n"+strings.Replace(body, "tag: *tag", "tag: {<<: [*tag, *bad]}", 1))
}

func TestTAGEnvironmentAndSecretFileRules(t *testing.T) {
	clearEnv(t)
	const variable = "FEISHU_CONFIG_TEST_TOKEN"
	t.Setenv(variable, "synthetic-process-token")
	body := strings.Replace(tagAgentYAML, "auth_token: synthetic-tag-token", "auth_token_env: "+variable, 1)
	writeConfig(t, body)
	c, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if a := c.Identity.Agents["tagged"]; a.AuthToken != "synthetic-process-token" || a.AuthTokenEnv != variable || !a.tokenFromEnv {
		t.Fatal("TAG platform environment reference not resolved")
	}
	c.ApplyDefaults()
	if err := c.ValidateTransport("sse"); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"", "SENSITIVE_VALUE with spaces", "SENSITIVE_VALUE,other"} {
		t.Setenv(variable, value)
		rejectMultiYAML(t, body)
	}
	os.Unsetenv(variable)
	rejectMultiYAML(t, body)
	t.Setenv(variable, "synthetic-process-token")
	for _, name := range []string{"IDENTITY_AUTH_TOKEN", "IDENTITY_SHARED_SECRET", "AILY_SHARED_SECRET", "IDENTITY_JWT_SECRET", "IDENTITY_JWT_SECRETS", "IDENTITY_SESSION_NAME_PREFIX"} {
		t.Run(name, func(t *testing.T) { t.Setenv(name, "SENSITIVE_VALUE"); rejectMultiYAML(t, body) })
	}
	rejectMultiYAML(t, strings.Replace(body, "auth_token_env: "+variable, "auth_token: ''\n      auth_token_env: "+variable, 1))
	rejectMultiYAML(t, strings.Replace(body, variable, "bad_TOKEN", 1))
	c = tagConfig()
	a := c.Identity.Agents["tagged"]
	a.AuthToken, a.AuthTokenEnv = "", variable
	c.Identity.Agents["tagged"] = a
	c.ApplyDefaults()
	if c.ValidateTransport("sse") == nil {
		t.Fatal("hand-built environment reference bypassed Load")
	}
	if runtime.GOOS == "windows" {
		t.Skip("secret file ACL checks are platform-specific")
	}
	for _, envOnly := range []bool{false, true} {
		fileBody := tagAgentYAML
		if envOnly {
			fileBody = body
		}
		path := filepath.Join(t.TempDir(), "tag-config.yaml")
		if err := os.WriteFile(path, []byte(fileBody), 0644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATA_AGENT_CONFIG", path)
		if _, _, err := Load(); (err == nil) != envOnly {
			t.Fatalf("TAG bypassed existing secret file protection: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0644 {
			t.Fatal("Load must not modify file permissions")
		}
	}
	for _, private := range []bool{false, true} {
		t.Run(fmt.Sprintf("dotenv-private=%t", private), func(t *testing.T) {
			t.Setenv(variable, "")
			path := filepath.Join(t.TempDir(), "tag-test.env")
			mode := os.FileMode(0644)
			if private {
				mode = 0600
			}
			if err := os.WriteFile(path, []byte(variable+"=synthetic-dotenv-token\n"), mode); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DATA_AGENT_ENV_FILE", path)
			err := LoadDotEnv()
			if (err == nil) != private {
				t.Fatalf("TAG dotenv must retain existing file checks: %v", err)
			}
			if private {
				writeConfig(t, body)
				c, _, err := Load()
				if err != nil || c.Identity.Agents["tagged"].AuthToken != "synthetic-dotenv-token" {
					t.Fatalf("private dotenv did not resolve platform token: %v", err)
				}
			}
		})
	}
}

func TestLegacyJWTRejectsOnlyNewProviderAndTAGFields(t *testing.T) {
	clearEnv(t)
	for _, section := range []string{"identity", "aily"} {
		for _, field := range []string{"provider: hs256", "provider: feishu_tag", "provider: ''", "provider: null", "tag: {}", "tag: null"} {
			body := section + ": {jwt: {" + field + "}}\n"
			writeConfig(t, body)
			if _, _, err := Load(); err == nil || !strings.Contains(err.Error(), "do not support provider or tag") {
				t.Fatalf("legacy new field must be explicitly rejected: %v", err)
			}
			var cfg Config
			if err := yaml.Unmarshal([]byte(body), &cfg); err == nil {
				t.Fatal("direct Config YAML decode ignored a legacy new field")
			}
			var identity Identity
			if err := yaml.Unmarshal([]byte("jwt: {"+field+"}"), &identity); err == nil {
				t.Fatal("direct Identity YAML decode ignored a legacy new field")
			}
			rejectMultiYAML(t, "new: &new {"+field+"}\n"+section+": {jwt: {<<: *new}}\n")
			rejectMultiYAML(t, "old: &old {"+section+": {jwt: {"+field+"}}}\n<<: *old\n"+section+": {enabled: false}\n")
		}
		body := section + `:
  enabled: true
  auth_token: synthetic-legacy-token
  jwt: {enabled: true, secret: synthetic-legacy-key, unrelated_extension: true}
  default: {role_arn: shared-role, unrelated_extension: true}
  unrelated_extension: {future: true}
unrelated_root_extension: true
`
		writeConfig(t, body)
		c, _, err := Load()
		if err != nil || c.Identity.JWT.Header != "x-aily-jwt" || c.Identity.Headers.User != "x-aily-user" || c.Identity.Prefix() != "aily" || c.Identity.JWT.Secret != "synthetic-legacy-key" {
			t.Fatalf("legacy permissive fields or defaults changed: %v", err)
		}
		if err := c.ValidateTransport("streamable-http"); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(t, strings.Replace(multiAgentYAML, "        user: X-User", "        user: X-User\n      jwt: {provider: hs256}", 1))
	c, _, err := Load()
	if err != nil || c.Identity.Agents["alpha"].JWT.Provider != JWTProviderHS256 {
		t.Fatalf("explicit HS256 must preserve old header configuration: %v", err)
	}
}
