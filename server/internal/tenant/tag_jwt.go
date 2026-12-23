package tenant

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/alibabacloud/data-agent-mcp-server/internal/config"
	"github.com/golang-jwt/jwt/v5"
)

const (
	tagJWTIssuer   = "https://ai.feishu.cn"
	tagJWTType     = "tag-identity+jwt"
	tagJWTMaxSize  = 64 * 1024
	tagMaxUnixTime = int64(253402300799)
)

// A signed identity outside the allowlist is an authorization failure, not a 401.
var errTAGUnauthorizedSubject = errors.New("identity subject not authorized")

func (v *tagVerifier) Verify(ctx context.Context, token string) (*Claims, error) {
	if !v.active(ctx) || len(token) == 0 || len(token) > tagJWTMaxSize {
		return nil, errAuthentication
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errAuthentication
	}
	var documents [2][]byte
	for i, part := range parts {
		data, ok := tagDecodeBase64URL(part)
		if !ok || (i < 2 && !strictJWTJSON(data)) {
			return nil, errAuthentication
		}
		if i < 2 {
			documents[i] = data
		}
	}
	var header map[string]any
	if json.Unmarshal(documents[0], &header) != nil || header == nil {
		return nil, errAuthentication
	}
	alg, algOK := header["alg"].(string)
	typ, typOK := header["typ"].(string)
	kid, kidOK := header["kid"].(string)
	if !algOK || alg != "RS256" || !typOK || typ != tagJWTType || !kidOK || !tagValidKID(kid) {
		return nil, errAuthentication
	}

	// Validate integer dates before NumericDate can convert them through float64.
	var raw jwt.MapClaims
	decoder := json.NewDecoder(bytes.NewReader(documents[1]))
	decoder.UseNumber()
	if decoder.Decode(&raw) != nil || raw == nil {
		return nil, errAuthentication
	}
	iat, iatOK := tagBoundedUnix(raw["iat"])
	nbf, nbfOK := tagBoundedUnix(raw["nbf"])
	exp, expOK := tagBoundedUnix(raw["exp"])
	if !iatOK || !nbfOK || !expOK || iat >= exp || exp-iat > 300 {
		return nil, errAuthentication
	}

	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(tagJWTIssuer),
		jwt.WithExpirationRequired(),
		jwt.WithNotBeforeRequired(),
		jwt.WithJSONNumber(),
		jwt.WithStrictDecoding(),
		jwt.WithTimeFunc(v.now),
	)
	parsed, err := parser.Parse(token, func(t *jwt.Token) (any, error) {
		// Pin the concrete implementation too, not only the token's alg string.
		if t.Method != jwt.SigningMethodRS256 {
			return nil, errAuthentication
		}
		// JWT key-location headers are not trust sources.
		return v.key(ctx, kid)
	})
	if err != nil || parsed == nil || !parsed.Valid || !v.active(ctx) {
		return nil, errAuthentication
	}
	mc, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errAuthentication
	}
	issuer, issuerOK := mc["iss"].(string)
	audience, audienceOK := mc["aud"].(string)
	jti, jtiOK := mc["jti"].(string)
	subject, subjectOK := mc["sub"].(string)
	now := v.now().Unix()
	if !issuerOK || issuer != tagJWTIssuer || !audienceOK || audience == "" || audience != v.audience ||
		!jtiOK || strings.TrimSpace(jti) == "" || !subjectOK || nbf > now || now >= exp {
		return nil, errAuthentication
	}
	tenantID, agentID, err := config.ParseTAGSubject(subject)
	if err != nil {
		return nil, errAuthentication
	}
	if value, present := mc["claw_token"]; present {
		claw, ok := value.(string)
		if !ok || claw != agentID {
			return nil, errAuthentication
		}
	}
	user, ok := mc["lark_user_id"].(string)
	if !ok {
		return nil, errAuthentication
	}
	user, err = config.NormalizeIdentity(user)
	if err != nil || user == "" {
		return nil, errAuthentication
	}
	email := ""
	if value, present := mc["lark_user_email"]; present {
		var ok bool
		email, ok = value.(string)
		if !ok {
			return nil, errAuthentication
		}
		email, err = config.NormalizeIdentity(email)
		if err != nil {
			return nil, errAuthentication
		}
	}
	// Check every required signed field before distinguishing authorization.
	if _, allowed := v.subjects[subject]; !allowed && tenantID != v.allowedTenantID {
		return nil, errTAGUnauthorizedSubject
	}
	return &Claims{UserID: user, Email: email, TenantID: tenantID, AgentID: agentID, ExpiresAt: time.Unix(exp, 0)}, nil
}

func tagBoundedUnix(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok || !integerLiteral.MatchString(string(number)) {
		return 0, false
	}
	seconds, err := strconv.ParseInt(string(number), 10, 64)
	return seconds, err == nil && seconds >= 0 && seconds <= tagMaxUnixTime
}

// Re-encoding rejects CR/LF tolerated by Go's strict base64 decoder.
func tagDecodeBase64URL(value string) ([]byte, bool) {
	if value == "" {
		return nil, false
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return data, err == nil && base64.RawURLEncoding.EncodeToString(data) == value
}

func tagValidKID(kid string) bool {
	return len(kid) <= 256 && strings.TrimSpace(kid) != ""
}
