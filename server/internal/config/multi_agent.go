package config

import (
	"errors"
	"fmt"
	"net/textproto"
	"os"
	"regexp"
	"sort"
	"strings"
)

type DefaultRole struct {
	RoleArn string `yaml:"role_arn"`
}

type IdentityAgent struct {
	AuthToken         string          `yaml:"auth_token"`
	AuthTokenEnv      string          `yaml:"auth_token_env"`
	TokenFormat       string          `yaml:"token_format"`
	Headers           IdentityHeaders `yaml:"headers"`
	JWT               AgentJWT        `yaml:"jwt"`
	SessionNameClaim  string          `yaml:"session_name_claim"`
	SessionNamePrefix *string         `yaml:"session_name_prefix"`
	tokenFromEnv      bool
}

type AgentJWT struct {
	JWT            `yaml:",inline"`
	Provider       string             `yaml:"provider"`
	Tag            *TAGJWTConfig      `yaml:"tag"`
	SecretEnv      string             `yaml:"secret_env"`
	TokenFormat    string             `yaml:"token_format"`
	RequiredClaims *JWTRequiredClaims `yaml:"required_claims"`
	secretFromEnv  bool
}

type JWTRequiredClaims struct {
	TenantID string `yaml:"tenant_id"`
	AgentID  string `yaml:"agent_id"`
}

func (i Identity) MultiAgent() bool { return i.agentsSet || i.Agents != nil }

func (a IdentityAgent) Prefix(agentID string) string {
	if a.SessionNamePrefix == nil {
		return agentID
	}
	return *a.SessionNamePrefix
}

func (i Identity) HeaderNames() []string { return i.headerNames(false) }

func (i Identity) CredentialHeaders() []string { return i.headerNames(true) }

func (i Identity) headerNames(credentialsOnly bool) []string {
	seen := map[string]bool{}
	add := func(h IdentityHeaders, jwtHeader string) {
		names := []string{h.Token, jwtHeader}
		if !credentialsOnly {
			names = append(names, h.User, h.Email)
		}
		for _, name := range names {
			if name != "" {
				seen[textproto.CanonicalMIMEHeaderKey(name)] = true
			}
		}
	}
	if i.MultiAgent() {
		for _, agent := range i.Agents {
			add(agent.Headers, agent.JWT.Header)
		}
	} else {
		add(i.Headers, i.JWT.Header)
	}
	if credentialsOnly {
		seen["Authorization"] = true
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (i *Identity) applyAgentDefaults() {
	if i.Enabled && i.Namespace == "" {
		i.Namespace = "default"
	}
	if i.DefaultRole != nil {
		role := *i.DefaultRole
		i.DefaultRole = &role
	}
	if i.Agents == nil {
		return
	}
	agents := make(map[string]IdentityAgent, len(i.Agents))
	for id, agent := range i.Agents {
		if agent.TokenFormat == "" {
			agent.TokenFormat = "raw"
		}
		if agent.JWT.Provider == "" {
			agent.JWT.Provider = JWTProviderHS256
		}
		if agent.JWT.TokenFormat == "" {
			agent.JWT.TokenFormat = "raw"
		}
		if agent.JWT.Provider == JWTProviderFeishuTAG && agent.JWT.Header == "" {
			agent.JWT.Header = TAGIdentityHeader
		}
		if agent.JWT.Tag != nil {
			tag := *agent.JWT.Tag
			if tag.AllowedSubjects != nil {
				tag.AllowedSubjects = append([]string{}, tag.AllowedSubjects...)
			}
			agent.JWT.Tag = &tag
		}
		if agent.SessionNameClaim == "" {
			agent.SessionNameClaim = "user_id"
		}
		if agent.SessionNamePrefix != nil {
			agent.SessionNamePrefix = ptr(*agent.SessionNamePrefix)
		}
		if agent.JWT.Secrets != nil {
			agent.JWT.Secrets = append([]string{}, agent.JWT.Secrets...)
		}
		if agent.JWT.RequiredClaims != nil {
			claims := *agent.JWT.RequiredClaims
			agent.JWT.RequiredClaims = &claims
		}
		agents[id] = agent
	}
	i.Agents = agents
}

var agentEnvironmentPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

func validAgentEnvironment(name, suffix string) bool {
	return agentEnvironmentPattern.MatchString(name) && strings.HasSuffix(name, suffix)
}

func (i *Identity) resolveAgentEnvironment() error {
	for _, name := range []string{"IDENTITY_AUTH_TOKEN", "IDENTITY_SHARED_SECRET", "AILY_SHARED_SECRET", "IDENTITY_JWT_SECRET", "IDENTITY_JWT_SECRETS"} {
		if os.Getenv(name) != "" {
			return fmt.Errorf("%s is not supported with identity.agents", name)
		}
	}
	if _, exists := os.LookupEnv("IDENTITY_SESSION_NAME_PREFIX"); exists {
		return errors.New("IDENTITY_SESSION_NAME_PREFIX is not supported with identity.agents")
	}
	for id, agent := range i.Agents {
		if err := agent.validateSources(); err != nil {
			return err
		}
		if agent.AuthTokenEnv != "" {
			value, exists := os.LookupEnv(agent.AuthTokenEnv)
			if !exists || value == "" {
				return errors.New("identity.agents.auth_token_env references a missing or empty variable")
			}
			agent.AuthToken = value
			agent.tokenFromEnv = true
		}
		if agent.JWT.SecretEnv != "" {
			value, exists := os.LookupEnv(agent.JWT.SecretEnv)
			if !exists || value == "" {
				return errors.New("identity.agents.jwt.secret_env references a missing or empty variable")
			}
			agent.JWT.Secret = value
			agent.JWT.secretFromEnv = true
		}
		i.Agents[id] = agent
	}
	return nil
}

func (a IdentityAgent) validateSources() error {
	if a.JWT.provider() == JWTProviderFeishuTAG && (a.JWT.Secret != "" || a.JWT.SecretEnv != "" || a.JWT.Secrets != nil || a.JWT.RequiredClaims != nil) {
		return errors.New("identity.agents Feishu TAG must not contain HMAC keys or required_claims")
	}
	if a.AuthTokenEnv != "" {
		if !validAgentEnvironment(a.AuthTokenEnv, "_TOKEN") {
			return errors.New("identity.agents.auth_token_env requires an uppercase environment variable name ending in _TOKEN")
		}
		if a.AuthToken != "" && !a.tokenFromEnv {
			return errors.New("identity.agents.auth_token and auth_token_env are mutually exclusive")
		}
	}
	if a.JWT.SecretEnv != "" {
		if !validAgentEnvironment(a.JWT.SecretEnv, "_SECRET") {
			return errors.New("identity.agents.jwt.secret_env requires an uppercase environment variable name ending in _SECRET")
		}
		if a.JWT.Secret != "" && !a.JWT.secretFromEnv {
			return errors.New("identity.agents.jwt.secret and secret_env are mutually exclusive")
		}
	}
	return nil
}

func (i Identity) validateAgents() error {
	if i.AuthToken != "" || i.LegacySharedSecret != "" || i.Headers != (IdentityHeaders{}) || i.JWT.Enabled || i.JWT.Secret != "" || i.JWT.Secrets != nil || i.JWT.Header != "" || i.Default != nil || i.Groups != nil || i.SessionNameClaim != "" || i.SessionNamePrefix != nil {
		return errors.New("identity.agents must not be mixed with legacy identity fields")
	}
	if len(i.Agents) == 0 {
		return errors.New("identity.agents must contain at least one agent")
	}
	if i.DefaultRole == nil || !exactNonemptyIdentity(i.DefaultRole.RoleArn) {
		return errors.New("identity.default_role requires a nonempty role_arn")
	}
	tokens := map[string]bool{}
	credentials := map[string]bool{"authorization": true}
	users := map[string]bool{}
	for id, agent := range i.Agents {
		if !ValidNamespace(id) {
			return errors.New("invalid identity.agents ID")
		}
		if err := agent.validate(); err != nil {
			return err
		}
		if tokens[agent.AuthToken] {
			return errors.New("identity.agents auth tokens must be unique")
		}
		tokens[agent.AuthToken] = true
		for _, name := range []string{agent.Headers.Token, agent.JWT.Header} {
			if name != "" {
				credentials[strings.ToLower(name)] = true
			}
		}
		for _, name := range []string{agent.Headers.User, agent.Headers.Email} {
			if name != "" {
				users[strings.ToLower(name)] = true
			}
		}
	}
	for name := range credentials {
		if users[name] {
			return errors.New("identity.agents credential headers must not be user or email headers")
		}
	}
	return nil
}

func (a IdentityAgent) validate() error {
	if err := a.validateSources(); err != nil {
		return err
	}
	if a.AuthTokenEnv != "" && !a.tokenFromEnv || a.JWT.SecretEnv != "" && !a.JWT.secretFromEnv {
		return errors.New("identity.agents environment references must be resolved by Load")
	}
	if a.AuthToken == "" {
		return errors.New("identity.agents requires a nonempty auth token")
	}
	for _, ch := range a.AuthToken {
		if ch < '!' || ch > '~' || ch == ',' {
			return errors.New("identity.agents auth tokens require printable ASCII without whitespace or commas")
		}
	}
	for _, format := range []string{a.TokenFormat, a.JWT.TokenFormat} {
		if format != "" && format != "raw" && format != "bearer" {
			return errors.New("identity.agents token_format must be raw or bearer")
		}
	}
	if a.Headers.Token == "" {
		return errors.New("identity.agents.headers.token is required")
	}
	if err := a.validateJWTProvider(); err != nil {
		return err
	}
	if !a.JWT.Enabled && a.Headers.User == "" && a.Headers.Email == "" {
		return errors.New("identity.agents requires a user or email header when JWT is disabled")
	}
	if a.JWT.provider() == JWTProviderHS256 && a.JWT.Enabled && (a.JWT.Header == "" || len(a.JWT.AllSecrets()) == 0) {
		return errors.New("identity.agents.jwt.enabled requires a header and signing keys")
	}
	if a.JWT.Secret != "" && strings.TrimSpace(a.JWT.Secret) == "" {
		return errors.New("identity.agents.jwt.secret must not be blank")
	}
	for _, secret := range a.JWT.Secrets {
		if strings.TrimSpace(secret) == "" {
			return errors.New("identity.agents.jwt.secrets must contain nonempty signing keys")
		}
	}
	if claims := a.JWT.RequiredClaims; claims != nil {
		if !a.JWT.Enabled || !exactNonemptyIdentity(claims.TenantID) || !exactNonemptyIdentity(claims.AgentID) || strings.ContainsAny(claims.TenantID+claims.AgentID, "*?") {
			return errors.New("identity.agents.jwt.required_claims requires enabled JWT and exact nonempty tenant_id and agent_id")
		}
	}
	if !isValidSessionNameClaim(a.SessionNameClaim) {
		return errors.New("invalid identity.agents.session_name_claim")
	}
	if a.SessionNamePrefix != nil {
		if _, err := NormalizeIdentity(*a.SessionNamePrefix); err != nil {
			return errors.New("invalid identity.agents.session_name_prefix")
		}
	}
	seen := map[string]bool{}
	for _, name := range []string{a.Headers.Token, a.Headers.User, a.Headers.Email, a.JWT.Header} {
		if name == "" {
			continue
		}
		lower := strings.ToLower(name)
		if !agentHeaderPattern.MatchString(name) || reservedAgentHeaders[lower] {
			return errors.New("identity.agents contains an invalid or reserved header name")
		}
		if seen[lower] {
			return errors.New("identity.agents header names must not conflict within an agent")
		}
		seen[lower] = true
	}
	return nil
}

func exactNonemptyIdentity(value string) bool {
	normalized, err := NormalizeIdentity(value)
	return err == nil && normalized != "" && normalized == value
}

var agentHeaderPattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

var reservedAgentHeaders = map[string]bool{
	"host": true, "connection": true, "keep-alive": true,
	"proxy-authenticate": true, "proxy-authorization": true,
	"te": true, "trailer": true, "transfer-encoding": true, "upgrade": true,
	"content-type": true, "content-length": true, "content-encoding": true,
	"accept": true, "accept-encoding": true, "cookie": true, "set-cookie": true,
	"origin": true, "access-control-request-method": true, "access-control-request-headers": true,
	"mcp-session-id": true, "mcp-protocol-version": true, "last-event-id": true,
}
