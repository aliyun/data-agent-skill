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

const multiAgentYAML = `workspace_id: workspace-yaml
custom_agent_id: custom-yaml
mode: pro
identity:
  enabled: true
  require_identity: true
  default_role:
    role_arn: shared-role
  agents:
    alpha:
      auth_token: synthetic-alpha-token
      headers:
        token: X-Platform-Token
        user: X-User
`

func multiConfig() Config {
	return Config{
		HTTP: DefaultHTTP(),
		Identity: Identity{
			Enabled: true, RequireIdentity: true, Namespace: "test-domain", MaxTenants: 128,
			DefaultRole: &DefaultRole{RoleArn: "shared-role"},
			Agents: map[string]IdentityAgent{
				"alpha": {AuthToken: "synthetic-alpha-token", Headers: IdentityHeaders{Token: "X-Platform-Token", User: "X-User"}},
			},
		},
	}
}

func rejectMultiYAML(t *testing.T, body string) {
	t.Helper()
	writeConfig(t, body)
	if _, _, err := Load(); err == nil || strings.Contains(err.Error(), "SENSITIVE_VALUE") || strings.Contains(err.Error(), "synthetic-") {
		t.Fatalf("expected sanitized configuration rejection, got %v", err)
	}
}

func TestMultiAgentLoadDefaultsAndPublicContract(t *testing.T) {
	clearEnv(t)
	t.Setenv("MCP_TRANSPORT", "streamable-http")
	t.Setenv("DATA_AGENT_WORKSPACE_ID", "workspace-env")
	t.Setenv("DATA_AGENT_CUSTOM_AGENT_ID", "custom-env")
	writeConfig(t, multiAgentYAML+`    beta:
      auth_token: synthetic-beta-token
      token_format: bearer
      headers:
        token: Authorization
        email: X-Email
      jwt:
        enabled: true
        header: X-Signed-Identity
        token_format: bearer
        secret: synthetic-signing-key
        secrets: [synthetic-signing-key, synthetic-extra-key]
        required_claims: {tenant_id: tenant, agent_id: signed-agent}
      session_name_claim: email
      session_name_prefix: ""
`)
	cfg, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Identity.MultiAgent() || cfg.Identity.DefaultRole.RoleArn != "shared-role" || cfg.WorkspaceID != "workspace-env" || cfg.CustomAgentID != "custom-env" || cfg.Mode != "pro" {
		t.Fatal("multi-agent fields or shared defaults were not loaded")
	}
	if cfg.Identity.Namespace != "default" || cfg.Identity.MaxTenants != 128 || !cfg.Identity.RequireIdentity {
		t.Fatal("global identity defaults were lost")
	}
	alpha, beta := cfg.Identity.Agents["alpha"], cfg.Identity.Agents["beta"]
	if alpha.Prefix("alpha") != "alpha" || alpha.TokenFormat != "raw" || alpha.JWT.TokenFormat != "raw" || alpha.SessionNameClaim != "user_id" || alpha.Headers.Email != "" || alpha.JWT.Header != "" {
		t.Fatal("profile defaults must be independent of legacy defaults")
	}
	if beta.Prefix("beta") != "" || beta.TokenFormat != "bearer" || beta.SessionNameClaim != "email" || !beta.JWT.Enabled || beta.JWT.RequiredClaims.AgentID != "signed-agent" {
		t.Fatal("explicit profile fields were not preserved")
	}
	if !reflect.DeepEqual(beta.JWT.AllSecrets(), []string{"synthetic-signing-key", "synthetic-extra-key"}) {
		t.Fatal("embedded JWT keys must retain deduplication semantics")
	}
	if cfg.Identity.Headers != (IdentityHeaders{}) || cfg.Identity.JWT.Header != "" || cfg.Identity.AuthToken != "" || cfg.Identity.SessionNamePrefix != nil || cfg.Identity.SessionNameClaim != "" {
		t.Fatal("multi-agent identity inherited legacy defaults")
	}
	for _, transport := range []string{"stdio", "sse", "streamable-http"} {
		if err := cfg.ValidateTransport(transport); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMultiAgentHeaderSets(t *testing.T) {
	cfg := multiConfig()
	cfg.Identity.Agents["beta"] = IdentityAgent{
		AuthToken: "synthetic-beta-token", Headers: IdentityHeaders{Token: "x-platform-token", Email: "X-Email"},
		JWT: AgentJWT{JWT: JWT{Header: "X-Disabled-JWT"}},
	}
	cfg.Identity.Agents["gamma"] = IdentityAgent{AuthToken: "synthetic-gamma-token", Headers: IdentityHeaders{Token: "authorization", User: "x-user"}}
	if err := cfg.ValidateTransport("sse"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Identity.HeaderNames(); !reflect.DeepEqual(got, []string{"Authorization", "X-Disabled-Jwt", "X-Email", "X-Platform-Token", "X-User"}) {
		t.Fatalf("header names: %v", got)
	}
	if got := cfg.Identity.CredentialHeaders(); !reflect.DeepEqual(got, []string{"Authorization", "X-Disabled-Jwt", "X-Platform-Token"}) {
		t.Fatalf("credential names: %v", got)
	}
	legacy := Identity{Headers: IdentityHeaders{Token: "x-token", User: "x-user"}, JWT: JWT{Header: "X-JWT"}}
	if !reflect.DeepEqual(legacy.HeaderNames(), []string{"X-Jwt", "X-Token", "X-User"}) || !reflect.DeepEqual(legacy.CredentialHeaders(), []string{"Authorization", "X-Jwt", "X-Token"}) {
		t.Fatal("legacy header helpers must preserve declared channels")
	}
}

func TestMultiAgentEnvironment(t *testing.T) {
	clearEnv(t)
	t.Setenv("MULTI_TEST_TOKEN", "synthetic-environment-token")
	t.Setenv("MULTI_TEST_SECRET", "synthetic-environment-key")
	body := strings.Replace(multiAgentYAML, "auth_token: synthetic-alpha-token", "auth_token_env: MULTI_TEST_TOKEN", 1) + `      jwt:
        enabled: true
        secret_env: MULTI_TEST_SECRET
        header: X-JWT
        secrets: [synthetic-extra-key, synthetic-environment-key]
`
	writeConfig(t, body)
	cfg, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	agent := cfg.Identity.Agents["alpha"]
	if agent.AuthToken != "synthetic-environment-token" || agent.AuthTokenEnv != "MULTI_TEST_TOKEN" || agent.JWT.Secret != "synthetic-environment-key" || agent.JWT.SecretEnv != "MULTI_TEST_SECRET" || len(agent.JWT.AllSecrets()) != 2 {
		t.Fatal("profile environment references were not resolved independently")
	}
	cfg.ApplyDefaults()
	if err := cfg.ValidateTransport("sse"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"MULTI_TEST_TOKEN", "MULTI_TEST_SECRET"} {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/missing=%t", name, missing), func(t *testing.T) {
				t.Setenv(name, "")
				if missing {
					os.Unsetenv(name)
				}
				rejectMultiYAML(t, body)
			})
		}
	}
	for _, name := range []string{"IDENTITY_AUTH_TOKEN", "IDENTITY_SHARED_SECRET", "AILY_SHARED_SECRET", "IDENTITY_JWT_SECRET", "IDENTITY_JWT_SECRETS", "IDENTITY_SESSION_NAME_PREFIX"} {
		t.Run("legacy/"+name, func(t *testing.T) {
			t.Setenv(name, "SENSITIVE_VALUE")
			rejectMultiYAML(t, body)
		})
	}
	t.Run("empty legacy prefix", func(t *testing.T) {
		t.Setenv("IDENTITY_SESSION_NAME_PREFIX", "")
		rejectMultiYAML(t, body)
	})
	for _, variable := range []string{"bad_TOKEN", "9BAD_TOKEN", "MISSING_SUFFIX", "${MULTI_TEST_TOKEN}", "SENSITIVE_VALUE\n_TOKEN", ""} {
		t.Run("invalid reference", func(t *testing.T) {
			rejectMultiYAML(t, strings.Replace(body, "auth_token_env: MULTI_TEST_TOKEN", fmt.Sprintf("auth_token_env: %q", variable), 1))
		})
	}
	for _, variable := range []string{"bad_SECRET", "9BAD_SECRET", "MULTI_TEST_TOKEN", "${MULTI_TEST_SECRET}", ""} {
		rejectMultiYAML(t, strings.Replace(body, "secret_env: MULTI_TEST_SECRET", fmt.Sprintf("secret_env: %q", variable), 1))
	}
	for _, replacement := range []string{"auth_token: ''\n      auth_token_env: MULTI_TEST_TOKEN", "auth_token: null\n      auth_token_env: MULTI_TEST_TOKEN", "auth_token: synthetic-alpha-token\n      auth_token_env: MULTI_TEST_TOKEN"} {
		rejectMultiYAML(t, strings.Replace(body, "auth_token_env: MULTI_TEST_TOKEN", replacement, 1))
	}
	for _, secret := range []string{"''", "null", "SENSITIVE_VALUE"} {
		rejectMultiYAML(t, strings.Replace(body, "secret_env: MULTI_TEST_SECRET", "secret: "+secret+"\n        secret_env: MULTI_TEST_SECRET", 1))
	}
	t.Run("resolved tokens still require valid format", func(t *testing.T) {
		t.Setenv("MULTI_TEST_TOKEN", "SENSITIVE_VALUE with spaces")
		rejectMultiYAML(t, body)
	})
	t.Run("resolved keys must not be blank", func(t *testing.T) {
		t.Setenv("MULTI_TEST_SECRET", "  ")
		rejectMultiYAML(t, body)
	})
}

func TestMultiAgentStrictYAML(t *testing.T) {
	clearEnv(t)
	for _, agents := range []string{"null", "{}", "[]", "SENSITIVE_VALUE", "''"} {
		t.Run("empty or invalid agents", func(t *testing.T) {
			rejectMultiYAML(t, "identity: {agents: "+agents+"}\n")
		})
	}
	for _, field := range []string{"auth_token: ''", "shared_secret: null", "headers: {}", "jwt: {enabled: false}", "default: null", "groups: {}", "groups: null", "session_name_claim: user_id", "session_name_prefix: ''", "role_bindings: []", "session_defaults: {}", "mode: pro", "workspace_id: workspace", "custom_agent_id: custom", "unknown: SENSITIVE_VALUE"} {
		t.Run("identity/"+strings.Split(field, ":")[0], func(t *testing.T) {
			rejectMultiYAML(t, strings.Replace(multiAgentYAML, "  agents:\n", "  "+field+"\n  agents:\n", 1))
		})
	}
	for _, field := range []string{"aily: null", "aily: {}", "auth_token: ''", "shared_secret: null", "headers: {}", "jwt: {}", "default: null", "groups: {}", "session_name_claim: user_id", "session_name_prefix: ''", "role_bindings: []", "session_defaults: {}", "default_role: {}", "role_arn: shared-role", "agents: {}"} {
		rejectMultiYAML(t, field+"\n"+multiAgentYAML)
	}
	for _, field := range []string{"role_arn: shared-role", "default_role: {}", "role_bindings: []", "groups: {}", "workspace_id: workspace", "custom_agent_id: custom", "mode: pro", "session_defaults: {}", "shared_secret: SENSITIVE_VALUE", "unknown: SENSITIVE_VALUE"} {
		rejectMultiYAML(t, multiAgentYAML+"      "+field+"\n")
	}
	for _, field := range []string{"users: []", "workspace_id: workspace", "custom_agent_id: custom", "mode: pro", "session_defaults: {}", "unknown: SENSITIVE_VALUE"} {
		rejectMultiYAML(t, strings.Replace(multiAgentYAML, "    role_arn: shared-role", "    role_arn: shared-role\n    "+field, 1))
	}
	for _, field := range []string{"other: SENSITIVE_VALUE", "token_format: bearer", "role_arn: shared-role"} {
		rejectMultiYAML(t, multiAgentYAML+"        "+field+"\n")
		rejectMultiYAML(t, multiAgentYAML+"      jwt:\n        "+strings.ReplaceAll(field, "token_format", "format")+"\n")
	}
	for _, body := range []string{
		strings.Replace(multiAgentYAML, "  default_role:\n    role_arn: shared-role\n", "", 1),
		strings.Replace(multiAgentYAML, "role_arn: shared-role", "role_arn: ''", 1),
		strings.Replace(multiAgentYAML, "role_arn: shared-role", "role_arn: null", 1),
		strings.Replace(multiAgentYAML, "    role_arn: shared-role\n", "", 1),
		strings.Replace(multiAgentYAML, "auth_token: synthetic-alpha-token", "auth_token: 123", 1),
		strings.Replace(multiAgentYAML, "auth_token: synthetic-alpha-token", "auth_token: [SENSITIVE_VALUE]", 1),
		strings.Replace(multiAgentYAML, "      auth_token: synthetic-alpha-token\n", "", 1),
		strings.Replace(multiAgentYAML, "user: X-User", "user: null", 1),
		strings.Replace(multiAgentYAML, "user: X-User", "user: 123", 1),
		strings.Replace(multiAgentYAML, "enabled: true", "enabled: 'true'", 1),
		strings.Replace(multiAgentYAML, "    alpha:\n", "    alpha: null\n    beta:\n", 1),
		strings.Replace(multiAgentYAML, "    alpha:\n", "    123:\n", 1),
		"agent_key: &agent_key 123\n" + strings.Replace(multiAgentYAML, "    alpha:\n", "    *agent_key :\n", 1),
		multiAgentYAML + "extension: {123: SENSITIVE_VALUE}\n",
		multiAgentYAML + "      jwt: null\n",
		multiAgentYAML + "      jwt: {required_claims: null}\n",
		multiAgentYAML + "      jwt: {required_claims: {tenant_id: tenant, agent_id: agent, extra: SENSITIVE_VALUE}}\n",
		multiAgentYAML + "      jwt: {secrets: [123]}\n",
		multiAgentYAML + "      session_name_prefix: null\n",
		"identity: {default_role: null}\n",
		"identity: {default_role: {role_arn: shared-role}}\n",
		"aily: {agents: {}, default_role: {role_arn: shared-role}}\n",
	} {
		rejectMultiYAML(t, body)
	}
}

func TestMultiAgentAliasesMergesAndDuplicateKeys(t *testing.T) {
	clearEnv(t)
	body := `defaults: &defaults
  enabled: true
  require_identity: true
  namespace: test-domain
role: &role {role_arn: shared-role}
profile: &profile
  auth_token: synthetic-alpha-token
  headers: {token: X-Token, user: X-User}
identity:
  <<: *defaults
  default_role: *role
  agents: {alpha: *profile}
`
	writeConfig(t, body)
	cfg, _, err := Load()
	if err != nil || !cfg.Identity.MultiAgent() || cfg.Identity.Agents["alpha"].AuthToken == "" {
		t.Fatalf("valid aliases and merges: %v", err)
	}
	for _, field := range []string{"auth_token: ''", "jwt: {}", "groups: null", "session_name_prefix: ''", "default: null"} {
		rejectMultiYAML(t, strings.Replace(body, "  namespace: test-domain", "  namespace: test-domain\n  "+field, 1))
	}
	for _, invalid := range []string{
		"legacy: &legacy {aily: null}\n<<: *legacy\n" + multiAgentYAML,
		"legacy: &legacy {identity: {auth_token: ''}}\n<<: *legacy\n" + multiAgentYAML,
		"legacy: &legacy {identity: {jwt: {}}}\nintermediate: &middle {<<: *legacy}\n<<: [*middle]\n" + multiAgentYAML,
		"field: &field auth_token\n" + strings.Replace(multiAgentYAML, "  agents:", "  *field : ''\n  agents:", 1),
		"field: &field agents\nidentity: {*field : null}\n",
		"old: &old {identity: {agents: {alpha: {auth_token: synthetic-alpha-token, headers: {token: X-Token, user: X-User}}}}}\n<<: *old\nidentity: {enabled: false}\n",
		"legacy: &legacy {default_role: null}\nidentity: {<<: *legacy, default_role: null}\n",
		strings.Replace(body, "headers: {token: X-Token, user: X-User}", "headers: {token: X-Token, user: X-User}\n  role_arn: shared-role", 1),
		strings.Replace(body, "agents: {alpha: *profile}", "agents: {alpha: {<<: *profile, auth_token_env: MULTI_TEST_TOKEN}}", 1),
		strings.Replace(body, "default_role: *role", "default_role: {<<: *role, mode: pro}", 1),
		multiAgentYAML + "      auth_token: SENSITIVE_VALUE\n",
		multiAgentYAML + "    alpha: {}\n",
		multiAgentYAML + "identity: {}\n",
		multiAgentYAML + "unread: {value: SENSITIVE_VALUE, value: SENSITIVE_VALUE}\n",
		"field: &field token\n" + strings.Replace(multiAgentYAML, "        user: X-User", "        user: X-User\n        *field : SENSITIVE_VALUE", 1),
		multiAgentYAML + "loop: &loop {<<: *loop}\n",
		multiAgentYAML + "---\nidentity: {}\n",
	} {
		rejectMultiYAML(t, invalid)
	}
}

func TestMultiAgentValidationForHandBuiltConfigs(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"empty agents":         func(c *Config) { c.Identity.Agents = map[string]IdentityAgent{} },
		"explicit null agents": func(c *Config) { c.Identity.Agents = nil; c.Identity.agentsSet = true },
		"missing role":         func(c *Config) { c.Identity.DefaultRole = nil },
		"empty role":           func(c *Config) { c.Identity.DefaultRole.RoleArn = "  " },
		"invalid ID":           func(c *Config) { c.Identity.Agents["Upper"] = c.Identity.Agents["alpha"] },
		"legacy token":         func(c *Config) { c.Identity.AuthToken = "SENSITIVE_VALUE" },
		"legacy secret":        func(c *Config) { c.Identity.LegacySharedSecret = "SENSITIVE_VALUE" },
		"legacy header":        func(c *Config) { c.Identity.Headers.User = "x-aily-user" },
		"legacy JWT":           func(c *Config) { c.Identity.JWT.Header = "x-aily-jwt" },
		"legacy keys":          func(c *Config) { c.Identity.JWT.Secrets = []string{} },
		"legacy groups":        func(c *Config) { c.Identity.Groups = map[string]IdentityGroup{} },
		"legacy default":       func(c *Config) { c.Identity.Default = &IdentityGroup{} },
		"legacy prefix":        func(c *Config) { c.Identity.SessionNamePrefix = ptr("") },
		"legacy claim":         func(c *Config) { c.Identity.SessionNameClaim = "user_id" },
		"legacy alias":         func(c *Config) { c.LegacyIdentity = &Identity{}; c.Identity.Enabled = false },
		"multi alias":          func(c *Config) { alias := c.Identity; c.LegacyIdentity = &alias; c.Identity = Identity{} },
		"legacy default role":  func(c *Config) { c.Identity.Agents = nil },
		"alias default role": func(c *Config) {
			c.LegacyIdentity = &Identity{DefaultRole: &DefaultRole{RoleArn: "role"}}
			c.Identity = Identity{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := multiConfig()
			mutate(&c)
			c.ApplyDefaults()
			if err := c.ValidateTransport("stdio"); err == nil || strings.Contains(err.Error(), "SENSITIVE_VALUE") {
				t.Fatalf("invalid hand-built configuration accepted: %v", err)
			}
		})
	}
	for _, id := range []string{"", "Upper", "_leading", "-leading", "a.b", "../a", "SENSITIVE_VALUE\n", strings.Repeat("a", 65)} {
		c := multiConfig()
		c.Identity.Agents = map[string]IdentityAgent{id: c.Identity.Agents["alpha"]}
		if c.ValidateTransport("stdio") == nil {
			t.Fatal("invalid agent ID accepted")
		}
	}
	for _, id := range []string{"a", "1", "a_b-c", strings.Repeat("a", 64)} {
		c := multiConfig()
		c.Identity.Agents = map[string]IdentityAgent{id: c.Identity.Agents["alpha"]}
		if err := c.ValidateTransport("sse"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMultiAgentProfileValidation(t *testing.T) {
	for name, mutate := range map[string]func(*IdentityAgent){
		"empty token":          func(a *IdentityAgent) { a.AuthToken = "" },
		"space token":          func(a *IdentityAgent) { a.AuthToken = "SENSITIVE_VALUE value" },
		"tab token":            func(a *IdentityAgent) { a.AuthToken = "SENSITIVE_VALUE\t" },
		"control token":        func(a *IdentityAgent) { a.AuthToken = "SENSITIVE_VALUE\x7f" },
		"NUL token":            func(a *IdentityAgent) { a.AuthToken = "SENSITIVE_VALUE\x00" },
		"comma token":          func(a *IdentityAgent) { a.AuthToken = "SENSITIVE_VALUE,more" },
		"unicode token":        func(a *IdentityAgent) { a.AuthToken = "SENSITIVE_VALUE中文" },
		"token format":         func(a *IdentityAgent) { a.TokenFormat = "Bearer" },
		"JWT format":           func(a *IdentityAgent) { a.JWT.TokenFormat = "SENSITIVE_VALUE" },
		"missing token header": func(a *IdentityAgent) { a.Headers.Token = "" },
		"missing user source":  func(a *IdentityAgent) { a.Headers.User = "" },
		"missing JWT header":   func(a *IdentityAgent) { a.JWT.JWT = JWT{Enabled: true, Secret: "SENSITIVE_VALUE"} },
		"missing JWT key":      func(a *IdentityAgent) { a.JWT.JWT = JWT{Enabled: true, Header: "X-JWT"} },
		"blank JWT key":        func(a *IdentityAgent) { a.JWT.JWT = JWT{Enabled: true, Header: "X-JWT", Secret: "  "} },
		"blank extra key":      func(a *IdentityAgent) { a.JWT.Secrets = []string{""} },
		"disabled required claims": func(a *IdentityAgent) {
			a.JWT.RequiredClaims = &JWTRequiredClaims{TenantID: "tenant", AgentID: "agent"}
		},
		"claim":                 func(a *IdentityAgent) { a.SessionNameClaim = "SENSITIVE_VALUE" },
		"prefix":                func(a *IdentityAgent) { a.SessionNamePrefix = ptr("SENSITIVE_VALUE\n") },
		"auth env conflict":     func(a *IdentityAgent) { a.AuthTokenEnv = "MULTI_TEST_TOKEN" },
		"unresolved auth env":   func(a *IdentityAgent) { a.AuthToken = ""; a.AuthTokenEnv = "MULTI_TEST_TOKEN" },
		"unresolved secret env": func(a *IdentityAgent) { a.JWT.SecretEnv = "MULTI_TEST_SECRET" },
		"secret env conflict":   func(a *IdentityAgent) { a.JWT.SecretEnv = "MULTI_TEST_SECRET"; a.JWT.Secret = "SENSITIVE_VALUE" },
	} {
		t.Run(name, func(t *testing.T) {
			c := multiConfig()
			a := c.Identity.Agents["alpha"]
			mutate(&a)
			c.Identity.Agents["alpha"] = a
			c.ApplyDefaults()
			if err := c.ValidateTransport("sse"); err == nil || strings.Contains(err.Error(), "SENSITIVE_VALUE") {
				t.Fatalf("invalid profile accepted: %v", err)
			}
		})
	}
	for _, claims := range []JWTRequiredClaims{{}, {TenantID: "tenant"}, {AgentID: "agent"}, {TenantID: "*", AgentID: "agent"}, {TenantID: "tenant", AgentID: "?"}, {TenantID: " tenant", AgentID: "agent"}, {TenantID: "tenant", AgentID: "agent\n"}} {
		c := multiConfig()
		a := c.Identity.Agents["alpha"]
		a.JWT = AgentJWT{JWT: JWT{Enabled: true, Secret: "synthetic-key", Header: "X-JWT"}, RequiredClaims: &claims}
		c.Identity.Agents["alpha"] = a
		if c.ValidateTransport("sse") == nil {
			t.Fatal("invalid required claims accepted")
		}
	}
	c := multiConfig()
	a := c.Identity.Agents["alpha"]
	a.AuthToken = "!#$%&'*+-./:;<=>?@[]^_`{|}~0123456789AZaz"
	a.JWT = AgentJWT{JWT: JWT{Enabled: true, Secrets: []string{"synthetic-extra-key", "synthetic-extra-key"}, Header: "Authorization"}, RequiredClaims: &JWTRequiredClaims{TenantID: "tenant", AgentID: "agent"}}
	a.Headers.User = ""
	c.Identity.Agents["alpha"] = a
	if err := c.ValidateTransport("sse"); err != nil {
		t.Fatal(err)
	}
	b := a
	b.Headers.Token = "X-Other-Token"
	c.Identity.Agents["beta"] = b
	if c.ValidateTransport("sse") == nil {
		t.Fatal("duplicate tokens across different headers accepted")
	}
}

func TestMultiAgentHeaderValidation(t *testing.T) {
	names := []string{"bad header", "bad:header", "bad\r", "bad\n", "bad\x00", "中文", "bad/header", "bad(header)"}
	for name := range reservedAgentHeaders {
		names = append(names, strings.ToUpper(name))
	}
	for _, name := range names {
		for _, slot := range []string{"token", "user", "email", "jwt"} {
			c := multiConfig()
			a := c.Identity.Agents["alpha"]
			switch slot {
			case "token":
				a.Headers.Token = name
			case "user":
				a.Headers.User = name
			case "email":
				a.Headers.Email = name
			case "jwt":
				a.JWT.Header = name
			}
			c.Identity.Agents["alpha"] = a
			if c.ValidateTransport("sse") == nil {
				t.Fatalf("invalid %s header accepted", slot)
			}
		}
	}
	for _, headers := range []IdentityHeaders{
		{Token: "X-Token", User: "x-token"},
		{Token: "X-Token", User: "X-User", Email: "x-user"},
		{Token: "X-Token", User: "Authorization"},
		{Token: "X-Token", Email: "authorization"},
	} {
		c := multiConfig()
		a := c.Identity.Agents["alpha"]
		a.Headers = headers
		c.Identity.Agents["alpha"] = a
		if c.ValidateTransport("sse") == nil {
			t.Fatal("conflicting headers accepted")
		}
	}
	for _, jwtHeader := range []string{"x-platform-token", "x-user"} {
		c := multiConfig()
		a := c.Identity.Agents["alpha"]
		a.JWT.Header = jwtHeader
		c.Identity.Agents["alpha"] = a
		if c.ValidateTransport("sse") == nil {
			t.Fatal("disabled JWT header conflict accepted")
		}
	}
	for _, credential := range []string{"token", "jwt"} {
		c := multiConfig()
		b := IdentityAgent{AuthToken: "synthetic-beta-token", Headers: IdentityHeaders{Token: "X-Beta-Token", Email: "X-Beta-Email"}}
		if credential == "token" {
			b.Headers.Token = "x-user"
		} else {
			b.JWT.Header = "x-user"
		}
		c.Identity.Agents["beta"] = b
		if c.ValidateTransport("sse") == nil {
			t.Fatal("cross-profile credential and user conflict accepted")
		}
	}
	c := multiConfig()
	a := c.Identity.Agents["alpha"]
	a.Headers.Token = "Authorization"
	a.JWT = AgentJWT{JWT: JWT{Enabled: true, Secret: "synthetic-key", Header: "X-JWT"}}
	c.Identity.Agents["alpha"] = a
	b := a
	b.AuthToken = "synthetic-beta-token"
	b.Headers.Token, b.JWT.Header = "x-jwt", "authorization"
	c.Identity.Agents["beta"] = b
	if err := c.ValidateTransport("sse"); err != nil {
		t.Fatalf("cross-profile token and JWT reuse must be allowed: %v", err)
	}
}

func TestMultiAgentDefaultsDoNotMutateSharedSnapshots(t *testing.T) {
	original := multiConfig()
	agent := original.Identity.Agents["alpha"]
	agent.SessionNamePrefix = ptr("")
	agent.JWT = AgentJWT{JWT: JWT{Enabled: true, Header: "X-JWT", Secrets: []string{"synthetic-key"}}, RequiredClaims: &JWTRequiredClaims{TenantID: "tenant", AgentID: "agent"}}
	original.Identity.Agents["alpha"] = agent
	copy := original
	copy.ApplyDefaults()
	if original.Identity.Agents["alpha"].TokenFormat != "" || copy.Identity.Agents["alpha"].TokenFormat != "raw" {
		t.Fatal("defaulting mutated another configuration's map")
	}
	original.Identity.DefaultRole.RoleArn = "different-role"
	*agent.SessionNamePrefix = "changed"
	agent.JWT.Secrets[0] = "changed"
	agent.JWT.RequiredClaims.TenantID = "changed"
	delete(original.Identity.Agents, "alpha")
	snapshot := copy.Identity.Agents["alpha"]
	if copy.Identity.DefaultRole.RoleArn != "shared-role" || snapshot.Prefix("alpha") != "" || snapshot.JWT.Secrets[0] != "synthetic-key" || snapshot.JWT.RequiredClaims.TenantID != "tenant" {
		t.Fatal("defaulted configuration still aliases external mutable data")
	}
	before := copy
	copy.ApplyDefaults()
	if !reflect.DeepEqual(before, copy) {
		t.Fatal("multi-agent defaults are not idempotent")
	}
	if (Identity{}).MultiAgent() || !(Identity{Agents: map[string]IdentityAgent{}}).MultiAgent() || !(Identity{agentsSet: true}).MultiAgent() {
		t.Fatal("multi-agent mode must depend on explicit presence, not length")
	}
}

func TestMultiAgentRemoteGlobalLimits(t *testing.T) {
	for _, transport := range []string{"sse", "streamable-http"} {
		for _, mutate := range []func(*Config){
			func(c *Config) { c.Identity.Enabled = false },
			func(c *Config) { c.Identity.RequireIdentity = false },
			func(c *Config) { c.Identity.Namespace = "" },
			func(c *Config) { c.Identity.Namespace = "Upper" },
			func(c *Config) { c.Identity.MaxTenants = 0 },
			func(c *Config) { c.HTTP.MaxSessions = 0 },
			func(c *Config) { c.HTTP.MaxInflightRequests = 1 },
			func(c *Config) { c.APIKey = "SENSITIVE_VALUE" },
		} {
			c := multiConfig()
			mutate(&c)
			if err := c.ValidateTransport(transport); err == nil || strings.Contains(err.Error(), "SENSITIVE_VALUE") {
				t.Fatalf("multi-agent configuration bypassed global transport constraints: %v", err)
			}
		}
	}
}

func TestRootModeValidation(t *testing.T) {
	for _, mode := range []string{"", "auto", "lite", "pro", "ultra", "ASK_DATA", "PRO", " pro", "SENSITIVE_VALUE", "chat"} {
		for _, multi := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/multi=%t", mode, multi), func(t *testing.T) {
				clearEnv(t)
				t.Setenv("DATA_AGENT_MODE", "SENSITIVE_VALUE")
				body := fmt.Sprintf("mode: %q\n", mode)
				if multi {
					body = strings.Replace(multiAgentYAML, "mode: pro\n", body, 1)
				}
				writeConfig(t, body)
				cfg, _, err := Load()
				valid := mode == "" || mode == "auto" || mode == "lite" || mode == "pro" || mode == "ultra"
				if valid {
					if err != nil || cfg.Mode != mode {
						t.Fatalf("mode default/override: %v", err)
					}
				} else if err == nil || strings.Contains(err.Error(), "SENSITIVE_VALUE") {
					t.Fatalf("invalid mode accepted: %v", err)
				}
			})
		}
	}
	clearEnv(t)
	writeConfig(t, strings.Replace(multiAgentYAML, "mode: pro\n", "", 1))
	cfg, _, err := Load()
	if err != nil || cfg.Mode != "" {
		t.Fatal("absent mode must retain tool-specific defaults")
	}
	for _, value := range []string{"", "null", "~"} {
		writeConfig(t, strings.Replace(multiAgentYAML, "mode: pro", "mode: "+value, 1))
		cfg, _, err := Load()
		if err != nil || cfg.Mode != "" || !cfg.Identity.MultiAgent() {
			t.Fatalf("null mode must retain multi-agent tool-specific defaults: %v", err)
		}
	}
	for _, value := range []string{"123", "true", "[]", "{}"} {
		rejectMultiYAML(t, strings.Replace(multiAgentYAML, "mode: pro", "mode: "+value, 1))
	}
}

func TestMultiAgentClientTokenUnsupported(t *testing.T) {
	clearEnv(t)
	for _, body := range []string{multiAgentYAML, "identity: {agents: null}\n", "identity: {agents: {}}\n", "identity: {agents: [], auth_token: SENSITIVE_VALUE}\n", "aily: {agents: {}}\n"} {
		writeConfig(t, body)
		if token, err := LoadAuthToken(os.Getenv("DATA_AGENT_CONFIG")); token != "" || err == nil || !strings.Contains(err.Error(), "does not support selecting identity.agents") {
			t.Fatalf("client must not select a profile or global fallback: %v", err)
		}
	}
}

func TestMultiAgentYAMLUnmarshalCannotBypassValidation(t *testing.T) {
	for _, body := range []string{
		strings.Replace(multiAgentYAML, "  agents:", "  groups: null\n  agents:", 1),
		multiAgentYAML + "      role_arn: SENSITIVE_VALUE\n",
		multiAgentYAML + "      auth_token: SENSITIVE_VALUE\n",
		strings.Replace(multiAgentYAML, "    alpha:\n", "    123:\n", 1),
	} {
		var cfg Config
		if err := yaml.Unmarshal([]byte(body), &cfg); err == nil || strings.Contains(err.Error(), "SENSITIVE_VALUE") {
			t.Fatalf("direct YAML decode must enforce safe structural validation: %v", err)
		}
	}
}

func TestMultiAgentSecretDetectionAndFiles(t *testing.T) {
	for _, body := range []string{
		multiAgentYAML,
		"identity: {agents: {alpha: {jwt: {secrets: [synthetic-private-key]}}}}",
		"key: &key synthetic-private-key\nidentity: {agents: {alpha: {jwt: {secret: *key}}}}",
		"profile: &profile {auth_token: synthetic-private-token}\nidentity: {agents: {alpha: {<<: *profile}}}",
	} {
		if !yamlContainsSecret([]byte(body)) {
			t.Fatal("nested profile secret escaped file checks")
		}
	}
	for _, body := range []string{"MULTI_TEST_TOKEN=synthetic-private-token", "MULTI_TEST_SECRET=synthetic-private-key"} {
		if !dotenvContainsSecret([]byte(body)) {
			t.Fatal("profile reference suffix escaped dotenv checks")
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("ACL-unverified file secrets are blocked on Windows")
	}
	clearEnv(t)
	t.Setenv("MULTI_TEST_TOKEN", "synthetic-environment-token")
	for _, envOnly := range []bool{false, true} {
		body := multiAgentYAML
		if envOnly {
			body = strings.Replace(body, "auth_token: synthetic-alpha-token", "auth_token_env: MULTI_TEST_TOKEN", 1)
		}
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATA_AGENT_CONFIG", path)
		if _, _, err := Load(); (err == nil) != envOnly {
			t.Fatalf("nested secrets must require private files, references alone must not: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0644 {
			t.Fatal("loading changed file permissions")
		}
	}
	for _, variable := range []string{"MULTI_TEST_TOKEN", "MULTI_TEST_SECRET"} {
		path := filepath.Join(t.TempDir(), "test.env")
		if err := os.WriteFile(path, []byte(variable+"=SENSITIVE_VALUE\n"), 0644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATA_AGENT_ENV_FILE", path)
		if err := LoadDotEnv(); err == nil || strings.Contains(err.Error(), "SENSITIVE_VALUE") {
			t.Fatalf("profile environment secrets must require private dotenv files: %v", err)
		}
	}
}
