package tenant

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/alibabacloud/data-agent-mcp-server/internal/config"
)

type identityHeadersKey struct{}

func WithIdentityHeaders(ctx context.Context, headers http.Header) context.Context {
	copy := make(http.Header, len(headers))
	for name, values := range headers {
		name = strings.ToLower(name)
		copy[name] = append(copy[name], values...)
	}
	return context.WithValue(ctx, identityHeadersKey{}, copy)
}

type identityHeaderError struct{}

func (*identityHeaderError) Error() string { return "identity headers rejected" }

var errIdentityHeaders error = &identityHeaderError{}

func IsIdentityHeaderError(err error) bool {
	var rejected *identityHeaderError
	return errors.As(err, &rejected)
}

func credentialValue(value, format string) (string, bool) {
	switch format {
	case "", "raw":
	case "bearer":
		scheme, token, ok := strings.Cut(value, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			return "", false
		}
		value = token
	default:
		return "", false
	}
	if value == "" {
		return "", false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 33 || value[i] > 126 || value[i] == ',' {
			return "", false
		}
	}
	return value, true
}

func identityHeader(headers http.Header, name string) (string, bool) {
	if name == "" {
		return "", false
	}
	values, present := headers[strings.ToLower(name)]
	if len(values) == 0 {
		return "", present
	}
	return values[0], present
}

func (r *Registry) authenticateAgent(ctx context.Context) (context.Context, error) {
	headers, ok := ctx.Value(identityHeadersKey{}).(http.Header)
	if !ok {
		return nil, errAuthentication
	}
	id := r.cfg.Identity
	for _, name := range append(id.HeaderNames(), "Authorization") {
		values := headers[strings.ToLower(name)]
		if len(values) > 1 {
			return nil, errIdentityHeaders
		}
		for _, value := range values {
			if strings.ContainsAny(value, ",\r\n\x00") {
				return nil, errIdentityHeaders
			}
		}
	}
	var selected string
	var agent config.IdentityAgent
	matches := 0
	for name, candidate := range id.Agents {
		raw, _ := identityHeader(headers, candidate.Headers.Token)
		token, valid := credentialValue(raw, candidate.TokenFormat)
		expected, actual := sha256.Sum256([]byte(candidate.AuthToken)), sha256.Sum256([]byte(token))
		match := subtle.ConstantTimeCompare(expected[:], actual[:])
		if valid && candidate.AuthToken != "" && match == 1 {
			selected, agent = name, candidate
			matches++
		}
	}
	if matches != 1 {
		return nil, errAuthentication
	}
	for _, name := range id.CredentialHeaders() {
		if _, present := identityHeader(headers, name); present && !strings.EqualFold(name, agent.Headers.Token) && !(agent.JWT.Enabled && strings.EqualFold(name, agent.JWT.Header)) {
			return nil, errIdentityHeaders
		}
	}

	mode := "headers"
	var claims *Claims
	var err error
	rawJWT, hasJWT := identityHeader(headers, agent.JWT.Header)
	if hasJWT && agent.JWT.Header != "" {
		if !agent.JWT.Enabled {
			return nil, errIdentityHeaders
		}
		token, valid := credentialValue(rawJWT, agent.JWT.TokenFormat)
		if !valid {
			return nil, errAuthentication
		}
		if agent.JWT.Provider == config.JWTProviderFeishuTAG {
			verifier := r.tagVerifiers[selected]
			if verifier == nil {
				return nil, errAuthentication
			}
			mode = "tag_jwt"
			claims, err = verifier.Verify(ctx, token)
		} else {
			mode = "jwt"
			claims, err = VerifyJWT(token, agent.JWT.AllSecrets()...)
		}
	} else {
		if agent.JWT.Provider == config.JWTProviderFeishuTAG || agent.JWT.RequiredClaims != nil {
			return nil, errAuthentication
		}
		claims = &Claims{}
		user, _ := identityHeader(headers, agent.Headers.User)
		email, _ := identityHeader(headers, agent.Headers.Email)
		claims.UserID, err = config.NormalizeIdentity(user)
		if err == nil {
			claims.Email, err = config.NormalizeIdentity(email)
		}
	}
	if err != nil {
		if errors.Is(err, errTAGUnauthorizedSubject) {
			return nil, errTAGUnauthorizedSubject
		}
		return nil, errAuthentication
	}
	if required := agent.JWT.RequiredClaims; required != nil && (claims.TenantID != required.TenantID || claims.AgentID != required.AgentID) {
		return nil, errAuthentication
	}
	principal, err := makeAgentPrincipal(id.Namespace, selected, mode, claims)
	if err != nil {
		return nil, errAuthentication
	}
	value, err := claims.Field(agent.SessionNameClaim)
	if err != nil {
		return nil, errAuthentication
	}
	if value == "" && (mode == "headers" || agent.SessionNameClaim == "" || agent.SessionNameClaim == "user_id") {
		value = principal.SubjectValue
	}
	if value == "" || id.DefaultRole == nil || strings.TrimSpace(id.DefaultRole.RoleArn) == "" {
		return nil, errAuthentication
	}
	mapped := config.IdentityGroup{RoleArn: id.DefaultRole.RoleArn, WorkspaceID: r.cfg.WorkspaceID, CustomAgentID: r.cfg.CustomAgentID, Mode: r.cfg.Mode}
	auth := &verifiedIdentity{registry: r, principal: *principal, group: "default_role", mapped: mapped, roleSessionName: sessionName(agent.Prefix(selected), value)}
	return context.WithValue(ctx, verifiedKey{}, auth), nil
}
