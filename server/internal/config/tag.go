package config

import (
	"errors"
	"net/url"
	"strings"
	"unicode"
)

const (
	JWTProviderHS256     = "hs256"
	JWTProviderFeishuTAG = "feishu_tag"
	TAGIdentityHeader    = "X-Tag-Identity-Token"
)

type TAGJWTConfig struct {
	JWKSURL         string   `yaml:"jwks_url"`
	Audience        string   `yaml:"audience"`
	AllowedSubjects []string `yaml:"allowed_subjects,omitempty"`
	AllowedTenantID string   `yaml:"allowed_tenant_id,omitempty"`
}

const (
	maxTAGURLBytes      = 4096
	maxTAGIdentityBytes = 1024
	tagSubjectPrefix    = "wimse://ai.feishu.cn/tenant/"
)

// Reject escaped and relative segments so alternate URI spellings cannot alias an identity.
func ParseTAGSubject(value string) (tenantID, agentID string, err error) {
	invalid := errors.New("invalid Feishu TAG subject")
	if len(value) > maxTAGURLBytes || !strings.HasPrefix(value, tagSubjectPrefix) ||
		strings.ContainsAny(value, "?#%\\*") || !exactNonemptyIdentity(value) {
		return "", "", invalid
	}
	u, parseErr := url.Parse(value)
	if parseErr != nil || u.Scheme != "wimse" || u.Host != "ai.feishu.cn" || u.User != nil ||
		u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", invalid
	}
	parts := strings.Split(strings.TrimPrefix(value, tagSubjectPrefix), "/")
	if len(parts) != 3 || parts[1] != "agent" || !validTAGSegment(parts[0]) || !validTAGSegment(parts[2]) {
		return "", "", invalid
	}
	return parts[0], parts[2], nil
}

func validTAGSegment(value string) bool {
	if len(value) > maxTAGIdentityBytes || value == "." || value == ".." || !exactNonemptyIdentity(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) {
			return false
		}
		// ASCII URI path characters (RFC 3986 pchar), without escapes or wildcards.
		if r < 128 && !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~!$&'()+,;=:@", r) {
			return false
		}
	}
	return true
}

func validTAGHTTPSURL(value string) bool {
	if len(value) > maxTAGURLBytes || !exactNonemptyIdentity(value) || strings.ContainsAny(value, "#\\") {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) {
			return false
		}
	}
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.IsAbs() && u.Hostname() != "" &&
		u.Opaque == "" && u.User == nil && u.Fragment == ""
}

func (t TAGJWTConfig) validate() error {
	if !validTAGHTTPSURL(t.JWKSURL) || !validTAGHTTPSURL(t.Audience) {
		return errors.New("identity.agents.jwt.tag requires absolute HTTPS jwks_url and audience without userinfo or fragments")
	}
	if t.AllowedTenantID != "" && !validTAGSegment(t.AllowedTenantID) {
		return errors.New("identity.agents.jwt.tag.allowed_tenant_id requires an exact Feishu tenant ID")
	}
	if t.AllowedSubjects == nil {
		if t.AllowedTenantID == "" {
			return errors.New("identity.agents.jwt.tag requires allowed_subjects or allowed_tenant_id")
		}
		return nil
	}
	if len(t.AllowedSubjects) == 0 {
		return errors.New("identity.agents.jwt.tag.allowed_subjects must be nonempty")
	}
	seen := make(map[string]bool, len(t.AllowedSubjects))
	for _, subject := range t.AllowedSubjects {
		if _, _, err := ParseTAGSubject(subject); err != nil {
			return errors.New("identity.agents.jwt.tag.allowed_subjects requires exact full Feishu TAG subjects")
		}
		if seen[subject] {
			return errors.New("identity.agents.jwt.tag.allowed_subjects must not contain duplicates")
		}
		seen[subject] = true
	}
	return nil
}

func (j AgentJWT) provider() string {
	if j.Provider == "" {
		return JWTProviderHS256
	}
	return j.Provider
}

func (a IdentityAgent) validateJWTProvider() error {
	switch a.JWT.provider() {
	case JWTProviderHS256:
		if a.JWT.Tag != nil {
			return errors.New("identity.agents HS256 JWT must not contain tag configuration")
		}
	case JWTProviderFeishuTAG:
		if !a.JWT.Enabled || a.JWT.TokenFormat != "" && a.JWT.TokenFormat != "raw" || !strings.EqualFold(a.JWT.Header, TAGIdentityHeader) {
			return errors.New("identity.agents Feishu TAG requires enabled raw JWT with the standard identity header")
		}
		if a.Headers.User != "" || a.Headers.Email != "" {
			return errors.New("identity.agents Feishu TAG must not configure user or email headers")
		}
		if a.JWT.Secret != "" || a.JWT.SecretEnv != "" || a.JWT.Secrets != nil || a.JWT.RequiredClaims != nil {
			return errors.New("identity.agents Feishu TAG must not contain HMAC keys or required_claims")
		}
		if a.JWT.Tag == nil {
			return errors.New("identity.agents Feishu TAG requires tag configuration")
		}
		if err := a.JWT.Tag.validate(); err != nil {
			return err
		}
		switch a.SessionNameClaim {
		case "", "user_id", "email", "tenant_id", "agent_id":
		default:
			return errors.New("identity.agents Feishu TAG session_name_claim requires user_id, email, tenant_id or agent_id")
		}
	default:
		return errors.New("unsupported identity.agents.jwt.provider")
	}
	return nil
}
