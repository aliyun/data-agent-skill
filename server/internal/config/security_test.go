package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestHTTPDefaultsAndExplicitLimits(t *testing.T) {
	clearEnv(t)
	cfg, _, err := Load()
	if err != nil || cfg.HTTP != DefaultHTTP() || cfg.Identity.MaxTenants != 128 {
		t.Fatalf("defaults: %v", err)
	}
	typ := reflect.TypeOf(HTTP{})
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i).Tag.Get("yaml")
		for _, value := range []string{"0", "-1", "1.5", "1.0", "'1'", "null"} {
			t.Run(field+value, func(t *testing.T) {
				clearEnv(t)
				writeConfig(t, "http: {"+field+": "+value+"}")
				if _, _, err := Load(); err == nil {
					t.Fatal("explicit nonpositive limit accepted")
				}
			})
		}
		if strings.HasSuffix(field, "_seconds") {
			t.Run(field+"overflow", func(t *testing.T) {
				clearEnv(t)
				writeConfig(t, "http: {"+field+": 9223372037}")
				if _, _, err := Load(); err == nil {
					t.Fatal("duration overflow accepted")
				}
			})
		}
	}
	for _, body := range []string{"identity: {max_tenants: 0}", "identity: {max_tenants: -1}", "http: {max_sessions: 1}", "http: {max_inflight_requests: 1}", fmt.Sprintf("http: {max_request_bytes: %d}", int64(math.MaxInt64))} {
		writeConfig(t, body)
		if _, _, err := Load(); err == nil {
			t.Fatalf("invalid numeric config accepted: %s", body)
		}
	}
	var partial Config
	if err := yaml.Unmarshal([]byte("http: {max_request_bytes: 42}\nidentity: {enabled: false}"), &partial); err != nil || partial.HTTP.MaxRequestBytes != 42 || partial.HTTP.ReadHeaderTimeoutSeconds != 5 || partial.Identity.MaxTenants != 128 {
		t.Fatalf("partial defaults: %v", err)
	}
}

func remoteConfig() Config {
	c := Config{HTTP: DefaultHTTP(), Identity: Identity{Enabled: true, RequireIdentity: true, Namespace: "test-domain", MaxTenants: 128, AuthToken: "synthetic-token", Default: &IdentityGroup{RoleArn: "role"}}}
	c.ApplyDefaults()
	return c
}

func TestRemoteRequirementsRegardlessGateway(t *testing.T) {
	for _, transport := range []string{"sse", "streamable-http"} {
		for _, gateway := range []bool{false, true} {
			base := remoteConfig()
			if gateway {
				base.Region = "cn-hangzhou"
				base.AgentGateway = AgentGateway{Enabled: true, Endpoint: "dms.cn-hangzhou.aliyuncs.com", RequestTimeoutSeconds: 30, MaxResponseBytes: 4194304}
			}
			if err := base.ValidateTransport(transport); err != nil {
				t.Fatal(err)
			}
			for _, mutate := range []func(*Config){func(c *Config) { c.Identity.Enabled = false }, func(c *Config) { c.Identity.RequireIdentity = false }, func(c *Config) { c.Identity.AuthToken = "" }, func(c *Config) { c.Identity.Namespace = "" }, func(c *Config) { c.Identity.MaxTenants = 0 }, func(c *Config) { c.HTTP.ReadBodyTimeoutSeconds = 0 }} {
				c := base
				mutate(&c)
				if c.ValidateTransport(transport) == nil {
					t.Fatal("remote unsafe config accepted")
				}
			}
		}
	}
	if err := (&Config{}).ValidateTransport("stdio"); err != nil {
		t.Fatal("stdio remote constraints applied")
	}
	for _, unsupported := range []string{"http", "unknown", "STDIO"} {
		c := remoteConfig()
		if c.ValidateTransport(unsupported) == nil {
			t.Fatal("unsupported transport could fall back to stdio")
		}
	}
	for _, namespace := range []string{"Upper", "a.b", "_leading", "space domain", strings.Repeat("a", 65), "a\n"} {
		c := remoteConfig()
		c.Identity.Namespace = namespace
		if c.ValidateTransport("sse") == nil {
			t.Fatal("invalid namespace accepted")
		}
	}
}

func TestScopedMappingsAndCrossFieldConflict(t *testing.T) {
	c := remoteConfig()
	c.Identity.JWT = JWT{Enabled: true, Secret: "synthetic-key"}
	c.Identity.Groups = map[string]IdentityGroup{
		"a": {RoleArn: "shared", TenantID: "t1", AgentID: "a1", Users: []string{"id", "same@example.com"}},
		"b": {RoleArn: "shared", TenantID: "t2", AgentID: "a1", Users: []string{"id"}},
	}
	c.Identity.Default = &IdentityGroup{RoleArn: "default", TenantID: "t1", AgentID: "a1"}
	if err := c.ValidateTransport("sse"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ tenant, agent, user, email, want string }{
		{"t1", "a1", "id", "same@example.com", "a"},
		{"t2", "a1", "id", "", "b"},
		{"t1", "a1", "other", "", "default"},
		{"t2", "a1", "other", "", ""},
		{"t1", "a2", "id", "", ""},
		{"t3", "a1", "id", "", ""},
	} {
		name, _, err := c.ResolveGroup(IdentityClaims{AuthMode: "jwt", TenantID: tc.tenant, AgentID: tc.agent, UserID: tc.user, Email: tc.email})
		if tc.want == "" {
			if err == nil {
				t.Fatal("cross-scope default accepted")
			}
		} else if err != nil || name != tc.want {
			t.Fatalf("scope match: %q %v", name, err)
		}
	}
	for _, claims := range []IdentityClaims{
		{AuthMode: "headers", UserID: "id"},
		{AuthMode: "headers", UserID: "id", TenantID: "t1", AgentID: "a1"},
		{AuthMode: "jwt", UserID: "id"},
		{AuthMode: "jwt", UserID: "id", TenantID: "t1"},
		{AuthMode: "jwt", UserID: "id", AgentID: "a1"},
	} {
		if _, _, err := c.ResolveGroup(claims); !errors.Is(err, ErrIdentityUnmapped) {
			t.Fatal("legacy identity bypassed explicit scope mapping")
		}
	}
	c.Identity.Groups["cross"] = IdentityGroup{RoleArn: "shared", TenantID: "t1", AgentID: "a1", Users: []string{"other@example.com"}}
	for i := 0; i < 100; i++ {
		_, _, err := c.ResolveGroup(IdentityClaims{AuthMode: "jwt", TenantID: "t1", AgentID: "a1", UserID: "id", Email: "other@example.com"})
		if !errors.Is(err, ErrIdentityGroupConflict) {
			t.Fatal("cross-field ambiguity not rejected")
		}
	}
	c.Identity.Groups["cross"] = IdentityGroup{RoleArn: "shared", TenantID: "t1", AgentID: "a1", Users: []string{" id "}}
	if !errors.Is(c.ValidateTransport("sse"), ErrIdentityGroupConflict) {
		t.Fatal("normalized duplicate member accepted")
	}
}

func TestMappingScopeMigrationValidation(t *testing.T) {
	for _, jwtMode := range []bool{false, true} {
		for _, scope := range [][2]string{{"", ""}, {"tenant", ""}, {"", "agent"}, {"*", "agent"}, {"tenant", "agent"}} {
			c := remoteConfig()
			c.Identity.JWT = JWT{Enabled: jwtMode, Secret: "synthetic-key"}
			c.Identity.Default = &IdentityGroup{RoleArn: "role", TenantID: scope[0], AgentID: scope[1]}
			valid := scope == [2]string{} || jwtMode && scope[0] == "tenant" && scope[1] == "agent"
			if err := c.ValidateTransport("sse"); (err == nil) != valid {
				t.Fatalf("JWT=%v scope=%v: %v", jwtMode, scope, err)
			}
		}
	}
}

func TestLegacyJWTSharedMappings(t *testing.T) {
	c := remoteConfig()
	c.Identity.JWT = JWT{Enabled: true, Secret: "synthetic-key"}
	c.Identity.Groups = map[string]IdentityGroup{
		"analysts": {RoleArn: "group-role", Users: []string{"member"}},
	}
	c.Identity.Default = &IdentityGroup{RoleArn: "default-role"}
	if err := c.ValidateTransport("streamable-http"); err != nil {
		t.Fatal(err)
	}
	for _, scope := range [][2]string{{"tenant-a", "agent-a"}, {"tenant-b", "agent-b"}, {"", ""}, {"tenant-a", ""}, {"", "agent-a"}} {
		for _, user := range []string{"member", "other"} {
			want := "default"
			if user == "member" {
				want = "analysts"
			}
			name, _, err := c.ResolveGroup(IdentityClaims{AuthMode: "jwt", TenantID: scope[0], AgentID: scope[1], UserID: user})
			if err != nil || name != want {
				t.Fatalf("legacy mapping: name=%q error=%v", name, err)
			}
		}
	}
	for _, user := range []string{"member", "other"} {
		want := "default"
		if user == "member" {
			want = "analysts"
		}
		if name, _, err := c.ResolveGroup(IdentityClaims{AuthMode: "headers", UserID: user}); err != nil || name != want {
			t.Fatalf("legacy Header mapping failed: %q %v", name, err)
		}
	}
	for _, claims := range []IdentityClaims{
		{AuthMode: "headers", UserID: "member", TenantID: "t"},
		{AuthMode: "headers", UserID: "member", AgentID: "a"},
		{AuthMode: "invalid", UserID: "member"},
		{AuthMode: "jwt"},
		{AuthMode: "headers"},
	} {
		if _, _, err := c.ResolveGroup(claims); err == nil {
			t.Fatal("invalid identity accepted by legacy mapping")
		}
	}
	c.Identity.Groups["duplicate"] = IdentityGroup{RoleArn: "other", Users: []string{"member"}}
	if !errors.Is(c.ValidateTransport("sse"), ErrIdentityGroupConflict) {
		t.Fatal("duplicate shared user accepted")
	}
	delete(c.Identity.Groups, "duplicate")
	c.Identity.Groups["cross-field"] = IdentityGroup{RoleArn: "other", Users: []string{"member@example.com"}}
	if _, _, err := c.ResolveGroup(IdentityClaims{AuthMode: "jwt", TenantID: "t", AgentID: "a", UserID: "member", Email: "member@example.com"}); !errors.Is(err, ErrIdentityGroupConflict) {
		t.Fatal("ambiguous shared identity accepted")
	}
	c.Identity.Default = nil
	if _, _, err := c.ResolveGroup(IdentityClaims{AuthMode: "jwt", TenantID: "t", AgentID: "a", UserID: "unknown"}); !errors.Is(err, ErrIdentityUnmapped) {
		t.Fatal("unmapped shared user accepted")
	}
}

func TestMixedScopeRulesAreRejected(t *testing.T) {
	for _, defaultScoped := range []bool{false, true} {
		c := remoteConfig()
		c.Identity.JWT = JWT{Enabled: true, Secret: "synthetic-key"}
		shared := IdentityGroup{RoleArn: "shared-role", Users: []string{"member"}}
		scoped := IdentityGroup{RoleArn: "scoped-role", TenantID: "t", AgentID: "a", Users: []string{"member"}}
		if defaultScoped {
			c.Identity.Default = &scoped
			c.Identity.Groups = map[string]IdentityGroup{"shared": shared}
		} else {
			c.Identity.Default = &shared
			c.Identity.Groups = map[string]IdentityGroup{"scoped": scoped}
		}
		if err := c.ValidateTransport("sse"); err == nil || !strings.Contains(err.Error(), "do not mix") {
			t.Fatalf("mixed rule modes accepted: %v", err)
		}
	}
}

func TestLoadLegacyIdentityDefaults(t *testing.T) {
	for _, section := range []string{"identity", "aily"} {
		clearEnv(t)
		t.Setenv("MCP_TRANSPORT", "streamable-http")
		writeConfig(t, section+":\n  enabled: true\n  auth_token: synthetic-platform\n  jwt: {enabled: true, secret: synthetic-key}\n  default: {role_arn: default-role}\n  groups:\n    analysts: {role_arn: group-role, users: [member]}\napi_key: ''\napi_key_endpoint: old-control.example\n")
		cfg, _, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Identity.Namespace != "default" || !cfg.Identity.RequireIdentity {
			t.Fatal("missing legacy namespace/require_identity defaults")
		}
		cfg.Identity.Namespace = "existing-trust-domain"
		cfg.ApplyDefaults()
		if cfg.Identity.Namespace != "existing-trust-domain" {
			t.Fatal("explicit namespace replaced")
		}
		cfg.Identity.RequireIdentity = false
		if err := cfg.ValidateTransport("sse"); err == nil {
			t.Fatal("anonymous fallback restored")
		}
	}
}

func TestLoadLegacyDefaultWithoutGroups(t *testing.T) {
	for _, section := range []string{"identity", "aily"} {
		for _, groups := range []string{"", "  groups: {}\n", "  groups: null\n"} {
			t.Run(section+"/"+strings.TrimSpace(groups), func(t *testing.T) {
				clearEnv(t)
				t.Setenv("MCP_TRANSPORT", "streamable-http")
				writeConfig(t, section+":\n  enabled: true\n  auth_token: synthetic-platform\n  jwt: {enabled: true, secret: synthetic-key}\n  default: {role_arn: default-role}\n"+groups)
				cfg, _, err := Load()
				if err != nil {
					t.Fatal(err)
				}
				if len(cfg.Identity.Groups) != 0 || cfg.Identity.Default == nil {
					t.Fatal("default-only configuration must not require or create groups")
				}
				for _, claims := range []IdentityClaims{
					{AuthMode: "jwt", TenantID: "tenant-a", AgentID: "agent-a", UserID: "user-a"},
					{AuthMode: "jwt", TenantID: "tenant-b", AgentID: "agent-b", Email: "user@example.com"},
				} {
					name, mapped, err := cfg.ResolveGroup(claims)
					if err != nil || name != "default" || mapped.RoleArn != "default-role" {
						t.Fatalf("default-only mapping failed: %q, %v", name, err)
					}
				}
			})
		}
	}
}

func TestSecretFilePermissionsAndNoSecretDisclosure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ACL-unverified file secrets are blocked on Windows")
	}
	for _, mode := range []os.FileMode{0600, 0400, 0644} {
		for _, secret := range []bool{false, true} {
			clearEnv(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			body := "region: cn-hangzhou\nidentity: {auth_token: '<your-auth-token>'}\n"
			if secret {
				body = "identity: {auth_token: synthetic-private-value}\n"
			}
			if err := os.WriteFile(path, []byte(body), mode); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DATA_AGENT_CONFIG", path)
			_, _, err := Load()
			if (err != nil) != (secret && mode == 0644) {
				t.Fatalf("mode %o secret=%v err=%v", mode, secret, err)
			}
			if err != nil && strings.Contains(err.Error(), "synthetic-private-value") {
				t.Fatal("secret leaked")
			}
			info, _ := os.Stat(path)
			if info.Mode().Perm() != mode {
				t.Fatal("loader changed file permissions")
			}
		}
	}
}

func TestSecretFileAliasesSymlinksAndDirectories(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "target.yaml")
	body := "value: &key synthetic-private-value\nidentity: {jwt: {secret: *key}}\n"
	if err := os.WriteFile(target, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATA_AGENT_CONFIG", target)
	if _, _, err := Load(); err == nil {
		t.Fatal("alias secret bypassed checks")
	}
	link := filepath.Join(dir, "link.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	t.Setenv("DATA_AGENT_CONFIG", link)
	if _, _, err := Load(); err == nil {
		t.Fatal("symlink config accepted")
	}
	t.Setenv("DATA_AGENT_CONFIG", dir)
	if _, _, err := Load(); err == nil {
		t.Fatal("directory config accepted")
	}
}

func TestSecretPlaceholderAndAliasBoundaries(t *testing.T) {
	for _, text := range []string{
		"IDENTITY_JWT_SECRETS=${KEY_A},synthetic-secret,${KEY_B}",
		"IDENTITY_AUTH_TOKEN=synthetic-secret\nIDENTITY_AUTH_TOKEN=<placeholder>",
		"IDENTITY_AUTH_TOKEN=${KEY_A}synthetic-secret${KEY_B}",
	} {
		if !dotenvContainsSecret([]byte(text)) {
			t.Fatal("placeholder wrapper hid actual secret")
		}
	}
	for _, text := range []string{"IDENTITY_JWT_SECRETS=${KEY_A},${KEY_B}", "IDENTITY_AUTH_TOKEN=<your-auth-token>"} {
		if dotenvContainsSecret([]byte(text)) {
			t.Fatal("public placeholders classified as secrets")
		}
	}
	if !yamlContainsSecret([]byte("key: &key secret\nidentity: {jwt: {*key : synthetic-secret}}")) {
		t.Fatal("aliased secret key escaped detection")
	}
}

func TestDotEnvUnsafeFallbackRejectedBeforeMutation(t *testing.T) {
	for _, optInFile := range []string{"neither", "explicit", "fallback"} {
		for _, processFlag := range []string{"absent", "", "0"} {
			t.Run("opt_in="+optInFile+"/process_flag="+processFlag, func(t *testing.T) {
				dir := setupDotEnvTest(t)
				if processFlag == "absent" {
					if err := os.Unsetenv("DOTENV_UNSAFE_FILES_ALLOW"); err != nil {
						t.Fatal(err)
					}
				} else {
					t.Setenv("DOTENV_UNSAFE_FILES_ALLOW", processFlag)
				}
				if err := os.Unsetenv("DATA_AGENT_WORKSPACE_ID"); err != nil {
					t.Fatal(err)
				}
				t.Setenv("DATA_AGENT_DMS_UNIT", "cn-shenzhen")
				explicitBody := "DATA_AGENT_REGION=cn-shanghai\nDATA_AGENT_WORKSPACE_ID=synthetic-explicit-workspace\nDATA_AGENT_DMS_UNIT=cn-beijing\nIDENTITY_SESSION_NAME_PREFIX=\"\"\n"
				fallbackBody := "IDENTITY_AUTH_TOKEN=synthetic-unsafe-fallback-token\nALIBABA_CLOUD_SECURITY_TOKEN=synthetic-unsafe-security-token\nDATA_AGENT_ENDPOINT=unsafe.example\n"
				switch optInFile {
				case "explicit":
					explicitBody += "DOTENV_UNSAFE_FILES_ALLOW=1\n"
				case "fallback":
					fallbackBody += "DOTENV_UNSAFE_FILES_ALLOW=1\n"
				}
				explicit := filepath.Join(dir, "explicit.env")
				if err := os.WriteFile(explicit, []byte(explicitBody), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(fallbackBody), 0644); err != nil {
					t.Fatal(err)
				}
				t.Setenv("DATA_AGENT_ENV_FILE", explicit)
				before := os.Environ()
				err := LoadDotEnv()
				if !errors.Is(err, errSecretFile) || strings.Contains(err.Error(), "synthetic-unsafe-") {
					t.Errorf("expected sanitized unsafe fallback rejection, got %v", err)
				}
				if !reflect.DeepEqual(before, os.Environ()) {
					t.Error("unsafe fallback caused partial environment mutation or enabled the permission exception")
				}
			})
		}
	}
}

func TestDotEnvSecretCheckBeforeEnvironmentMutation(t *testing.T) {
	dir := setupDotEnvTest(t)
	path := filepath.Join(dir, "synthetic.env")
	body := "IDENTITY_AUTH_TOKEN=synthetic-private-dotenv\nDATA_AGENT_REGION=cn-test\n"
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATA_AGENT_ENV_FILE", path)
	if err := LoadDotEnv(); err == nil || strings.Contains(err.Error(), "synthetic-private-dotenv") {
		t.Fatalf("dotenv rejection: %v", err)
	}
	if os.Getenv("DATA_AGENT_REGION") == "cn-test" {
		t.Fatal("unsafe dotenv partially installed")
	}
	if runtime.GOOS == "windows" {
		return
	}
	// chmod applies only to this synthetic fixture, never deployment secrets.
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	os.Unsetenv("IDENTITY_AUTH_TOKEN")
	os.Unsetenv("DATA_AGENT_REGION")
	if err := LoadDotEnv(); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("IDENTITY_AUTH_TOKEN") != "synthetic-private-dotenv" {
		t.Fatal("private dotenv not loaded")
	}
}
