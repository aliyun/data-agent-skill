package tenant

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibabacloud/data-agent-mcp-server/internal/config"
	"github.com/golang-jwt/jwt/v5"
)

const (
	tagTestAudience = "https://mcp.example.invalid/public/mcp"
	tagTestSubject  = "wimse://ai.feishu.cn/tenant/tenant-a/agent/agent-a"
	tagOtherSubject = "wimse://ai.feishu.cn/tenant/tenant-b/agent/agent-b"
)

var tagTestKeys struct {
	once sync.Once
	keys [2]*rsa.PrivateKey
	err  error
}

func tagTestRSA(t *testing.T, index int) *rsa.PrivateKey {
	t.Helper()
	tagTestKeys.once.Do(func() {
		for i := range tagTestKeys.keys {
			tagTestKeys.keys[i], tagTestKeys.err = rsa.GenerateKey(rand.Reader, 2048)
			if tagTestKeys.err != nil {
				return
			}
		}
	})
	if tagTestKeys.err != nil {
		t.Fatal(tagTestKeys.err)
	}
	return tagTestKeys.keys[index]
}

type tagTestClock struct{ seconds atomic.Int64 }

func newTAGTestClock() *tagTestClock {
	clock := &tagTestClock{}
	clock.seconds.Store(1800000000)
	return clock
}
func (c *tagTestClock) Now() time.Time      { return time.Unix(c.seconds.Load(), 0) }
func (c *tagTestClock) Add(d time.Duration) { c.seconds.Add(int64(d / time.Second)) }

type tagTestRoundTripper func(*http.Request) (*http.Response, error)

func (f tagTestRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func tagTestConfig(jwksURL string) config.TAGJWTConfig {
	return config.TAGJWTConfig{JWKSURL: jwksURL, Audience: tagTestAudience, AllowedSubjects: []string{tagTestSubject}}
}

// JWT fixtures must never access the network, including on malformed input.
func tagCachedVerifier(t *testing.T, clock *tagTestClock) (*tagVerifier, *atomic.Int64) {
	t.Helper()
	v := newTAGVerifier(context.Background(), tagTestConfig("https://jwks.example.invalid/keys"), nil)
	v.now = clock.Now
	v.keys = map[string]*rsa.PublicKey{"key-a": &tagTestRSA(t, 0).PublicKey}
	v.expiresAt = clock.Now().Add(tagJWKSTTL)
	calls := &atomic.Int64{}
	v.client.Transport = tagTestRoundTripper(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("synthetic outbound denied: must not leak")
	})
	t.Cleanup(v.Close)
	return v, calls
}

func tagTestClaims(clock *tagTestClock) jwt.MapClaims {
	now := clock.Now().Unix()
	return jwt.MapClaims{
		"iss": tagJWTIssuer, "aud": tagTestAudience, "sub": tagTestSubject,
		"iat": now, "nbf": now - 60, "exp": now + 300, "jti": "synthetic-ticket",
		"lark_user_id": "7620774801438674448", "lark_user_email": "user@example.invalid",
		"claw_token": "agent-a",
	}
}

func tagSign(t *testing.T, method jwt.SigningMethod, key any, claims jwt.MapClaims, headers map[string]any) string {
	t.Helper()
	token := jwt.NewWithClaims(method, claims)
	token.Header["typ"] = tagJWTType
	token.Header["kid"] = "key-a"
	for k, v := range headers {
		if v == nil {
			delete(token.Header, k)
		} else {
			token.Header[k] = v
		}
	}
	value, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func tagSignRaw(t *testing.T, header, payload []byte) string {
	t.Helper()
	text := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	signature, err := jwt.SigningMethodRS256.Sign(text, tagTestRSA(t, 0))
	if err != nil {
		t.Fatal(err)
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func tagMustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func tagAssertError(t *testing.T, v *tagVerifier, token string, want error) {
	t.Helper()
	claims, err := v.Verify(context.Background(), token)
	if claims != nil || err != want {
		t.Fatalf("claims=%+v error=%v, want nil/%v", claims, err, want)
	}
	if want == errAuthentication && !IsAuthenticationError(err) {
		t.Fatal("failure is not classified as authentication")
	}
	if want == errTAGUnauthorizedSubject && IsAuthenticationError(err) {
		t.Fatal("allowlist failure was classified as authentication")
	}
	if (len(token) > 32 && strings.Contains(err.Error(), token)) || strings.Contains(err.Error(), "synthetic outbound") {
		t.Fatal("error leaked credentials or network diagnostics")
	}
}

func TestTAGVerifyValidIdentity(t *testing.T) {
	clock := newTAGTestClock()
	v, calls := tagCachedVerifier(t, clock)
	for _, variant := range []string{"documented", "no-email", "empty-email", "normalized-employee", "scheduled", "future-iat"} {
		t.Run(variant, func(t *testing.T) {
			mc := tagTestClaims(clock)
			switch variant {
			case "no-email":
				delete(mc, "lark_user_email")
				delete(mc, "claw_token")
			case "empty-email":
				mc["lark_user_email"] = ""
			case "normalized-employee":
				mc["lark_user_id"] = " \u30007620774801438674448\u3000 "
			case "scheduled":
				mc["lark_user_attended"] = false
				mc["lark_chat_type"] = "none"
				mc["lark_agent_id"] = "not-the-employee"
				mc["lark_chat_id"] = nil
				mc["user_id"] = "not-the-employee"
				mc["department_ids"] = "ignored-not-transmitted"
			case "future-iat":
				// Current validity depends on signed nbf/exp, not whether iat is in the future.
				mc["iat"] = clock.Now().Unix() + 1
			}
			claims, err := v.Verify(context.Background(), tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), mc, nil))
			if err != nil || claims == nil {
				t.Fatalf("Verify: %v", err)
			}
			if claims.UserID != "7620774801438674448" || claims.TenantID != "tenant-a" || claims.AgentID != "agent-a" ||
				claims.ExpiresAt != clock.Now().Add(300*time.Second) || claims.EnterpriseEmail != "" || claims.EmployeeNo != "" || len(claims.DepartmentIDs) != 0 {
				t.Fatalf("wrong mapped identity: %+v", claims)
			}
			if variant == "no-email" || variant == "empty-email" {
				if claims.Email != "" {
					t.Fatal("email fallback")
				}
			} else if claims.Email != "user@example.invalid" {
				t.Fatal("wrong signed email")
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatal("fresh key triggered network")
	}
}

func TestTAGVerifyRejectsClaims(t *testing.T) {
	clock := newTAGTestClock()
	v, _ := tagCachedVerifier(t, clock)
	now := clock.Now().Unix()
	tests := []struct {
		name, field string
		value       any
		remove      bool
	}{
		{"issuer-missing", "iss", nil, true}, {"issuer-null", "iss", nil, false},
		{"issuer-number", "iss", 1, false}, {"issuer-slash", "iss", tagJWTIssuer + "/", false},
		{"audience-missing", "aud", nil, true}, {"audience-array", "aud", []string{tagTestAudience}, false},
		{"audience-null", "aud", nil, false}, {"audience-number", "aud", 1, false},
		{"audience-slash", "aud", tagTestAudience + "/", false}, {"audience-path", "aud", "https://mcp.example.invalid/mcp", false},
		{"audience-case", "aud", "https://MCP.example.invalid/public/mcp", false},
		{"jti-missing", "jti", nil, true}, {"jti-empty", "jti", "", false}, {"jti-spaces", "jti", " \u3000", false},
		{"jti-null", "jti", nil, false}, {"jti-number", "jti", 123, false}, {"jti-array", "jti", []string{"a"}, false},
		{"expired", "exp", now, false}, {"not-yet-valid", "nbf", now + 1, false},
		{"lifetime-301", "exp", now + 301, false}, {"iat-equal-exp", "iat", now + 300, false},
		{"iat-after-exp", "iat", now + 301, false},
		{"sub-missing", "sub", nil, true}, {"sub-null", "sub", nil, false}, {"sub-number", "sub", 1, false},
		{"sub-partial", "sub", "agent-a", false}, {"sub-tenant-only", "sub", "wimse://ai.feishu.cn/tenant/tenant-a", false},
		{"sub-scheme", "sub", "https://ai.feishu.cn/tenant/tenant-a/agent/agent-a", false},
		{"sub-host", "sub", "wimse://attacker.invalid/tenant/tenant-a/agent/agent-a", false},
		{"sub-slash", "sub", tagTestSubject + "/", false}, {"sub-query", "sub", tagTestSubject + "?a=b", false},
		{"sub-fragment", "sub", tagTestSubject + "#a", false}, {"sub-percent", "sub", strings.Replace(tagTestSubject, "tenant-a", "tenant%2Da", 1), false},
		{"sub-space", "sub", " " + tagTestSubject, false}, {"sub-wildcard", "sub", strings.Replace(tagTestSubject, "agent-a", "*", 1), false},
		{"employee-missing", "lark_user_id", nil, true}, {"employee-empty", "lark_user_id", "", false},
		{"employee-spaces", "lark_user_id", " \u3000 ", false}, {"employee-number", "lark_user_id", json.Number("7620774801438674448"), false},
		{"employee-null", "lark_user_id", nil, false}, {"employee-bool", "lark_user_id", true, false},
		{"employee-array", "lark_user_id", []string{"user"}, false}, {"employee-object", "lark_user_id", map[string]string{"id": "u"}, false},
		{"employee-control", "lark_user_id", "user\nname", false},
		{"email-number", "lark_user_email", 123, false}, {"email-null", "lark_user_email", nil, false},
		{"email-object", "lark_user_email", map[string]string{}, false}, {"email-control", "lark_user_email", "user\x00@example.invalid", false},
		{"claw-mismatch", "claw_token", "agent-b", false}, {"claw-empty", "claw_token", "", false},
		{"claw-number", "claw_token", 1, false}, {"claw-null", "claw_token", nil, false},
	}
	for _, field := range []string{"iat", "nbf", "exp"} {
		for _, bad := range []struct {
			name   string
			value  any
			remove bool
		}{
			{"missing", nil, true}, {"null", nil, false}, {"string", "1800000000", false},
			{"fraction", json.Number("1800000000.5"), false}, {"decimal-integer", json.Number("1800000000.0"), false},
			{"exponent", json.Number("18e8"), false}, {"overflow", json.Number("9223372036854775808"), false},
			{"unbounded", json.Number("253402300800"), false}, {"negative", -1, false}, {"bool", true, false},
		} {
			tests = append(tests, struct {
				name, field string
				value       any
				remove      bool
			}{field + "-" + bad.name, field, bad.value, bad.remove})
		}
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mc := tagTestClaims(clock)
			// These must not act as identity fallbacks.
			mc["user_id"], mc["email"], mc["lark_agent_id"] = "fallback", "fallback@example.invalid", "digital-employee"
			if tc.remove {
				delete(mc, tc.field)
			} else {
				mc[tc.field] = tc.value
			}
			tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), mc, nil), errAuthentication)
		})
	}
}

func TestTAGVerifyAuthorizationOnlyAfterAuthentication(t *testing.T) {
	clock := newTAGTestClock()
	v, calls := tagCachedVerifier(t, clock)
	mc := tagTestClaims(clock)
	mc["sub"], mc["claw_token"] = tagOtherSubject, "agent-b"
	tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), mc, nil), errTAGUnauthorizedSubject)
	tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 1), mc, nil), errAuthentication)
	for _, field := range []string{"lark_user_id", "jti", "aud", "claw_token", "lark_user_email"} {
		broken := tagTestClaims(clock)
		broken["sub"], broken["claw_token"] = tagOtherSubject, "agent-b"
		broken[field] = nil
		tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), broken, nil), errAuthentication)
	}
	if calls.Load() != 0 {
		t.Fatal("known bad signature or unauthorized subject refreshed keys")
	}
}

func TestTAGVerifyRejectsAlgorithmsAndHeaders(t *testing.T) {
	clock := newTAGTestClock()
	v, calls := tagCachedVerifier(t, clock)
	for _, method := range []jwt.SigningMethod{
		jwt.SigningMethodHS256, jwt.SigningMethodHS384, jwt.SigningMethodRS384, jwt.SigningMethodRS512,
		jwt.SigningMethodPS256, jwt.SigningMethodPS384, jwt.SigningMethodPS512, jwt.SigningMethodNone,
	} {
		t.Run(method.Alg(), func(t *testing.T) {
			var key any = tagTestRSA(t, 0)
			if strings.HasPrefix(method.Alg(), "HS") {
				key = tagTestRSA(t, 0).N.Bytes() // the algorithm-confusion attack
			} else if method == jwt.SigningMethodNone {
				key = jwt.UnsafeAllowNoneSignatureType
			}
			tagAssertError(t, v, tagSign(t, method, key, tagTestClaims(clock), nil), errAuthentication)
		})
	}
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"typ-missing", "typ", nil}, {"typ-ordinary", "typ", "JWT"}, {"typ-case", "typ", "Tag-Identity+jwt"},
		{"typ-number", "typ", 1}, {"kid-missing", "kid", nil}, {"kid-empty", "kid", ""},
		{"kid-whitespace", "kid", " "}, {"kid-number", "kid", 1}, {"kid-long", "kid", strings.Repeat("a", 257)},
		{"alg-missing", "alg", nil}, {"alg-number", "alg", 1}, {"alg-case", "alg", "rs256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), tagTestClaims(clock), map[string]any{tc.field: tc.value}), errAuthentication)
		})
	}
	if calls.Load() != 0 {
		t.Fatal("invalid header/algorithm caused JWKS networking")
	}
}

func TestTAGVerifyStrictJSONAndStructure(t *testing.T) {
	clock := newTAGTestClock()
	v, calls := tagCachedVerifier(t, clock)
	header := []byte(`{"alg":"RS256","typ":"tag-identity+jwt","kid":"key-a"}`)
	payload := tagMustJSON(t, tagTestClaims(clock))
	for _, tc := range []struct {
		name    string
		header  []byte
		payload []byte
	}{
		{"duplicate-header", []byte(`{"alg":"HS256","alg":"RS256","typ":"tag-identity+jwt","kid":"key-a"}`), payload},
		{"escaped-duplicate-header", []byte(`{"alg":"RS256","typ":"tag-identity+jwt","kid":"other","k\u0069d":"key-a"}`), payload},
		{"duplicate-employee", header, append([]byte(`{"lark_user_id":"attacker",`), payload[1:]...)},
		{"nested-duplicate", header, append([]byte(`{"extra":{"x":1,"x":2},`), payload[1:]...)},
		{"invalid-utf8", header, append([]byte{'{', '"', 0xff, '"', ':', '1', ','}, payload[1:]...)},
		{"unpaired-surrogate", header, append([]byte(`{"extra":"\ud800",`), payload[1:]...)},
		{"unpaired-low-surrogate", header, append([]byte(`{"extra":"\udc00",`), payload[1:]...)},
		{"trailing-json", header, append(append([]byte{}, payload...), []byte(` {}`)...)},
		{"header-array", []byte(`[]`), payload}, {"header-null", []byte(`null`), payload},
		{"payload-array", header, []byte(`[]`)}, {"payload-null", header, []byte(`null`)},
		{"depth", header, append([]byte(`{"extra":`+strings.Repeat("[", 65)+`0`+strings.Repeat("]", 65)+`,`), payload[1:]...)},
	} {
		t.Run(tc.name, func(t *testing.T) { tagAssertError(t, v, tagSignRaw(t, tc.header, tc.payload), errAuthentication) })
	}
	valid := tagSignRaw(t, header, payload)
	parts := strings.Split(valid, ".")
	for _, token := range []string{
		"", " ", "a.b", "a.b.c.d", "." + parts[1] + "." + parts[2],
		parts[0] + ".." + parts[2], parts[0] + "." + parts[1] + ".", "!" + valid,
		parts[0] + "." + parts[1] + ".!", parts[0] + "." + parts[1] + "." + parts[2] + "=",
		parts[0] + "\n." + parts[1] + "." + parts[2],
	} {
		tagAssertError(t, v, token, errAuthentication)
	}
	if calls.Load() != 0 {
		t.Fatal("malformed token caused JWKS networking")
	}
}

func TestTAGVerifySizeAndUnixBoundaries(t *testing.T) {
	clock := newTAGTestClock()
	v, _ := tagCachedVerifier(t, clock)
	mc := tagTestClaims(clock)
	mc["padding"] = ""
	baseline := tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), mc, nil)
	padding := (tagJWTMaxSize - len(baseline)) * 3 / 4
	mc["padding"] = strings.Repeat("a", padding)
	large := tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), mc, nil)
	if len(large) > tagJWTMaxSize || len(large) < tagJWTMaxSize-3 {
		t.Fatalf("boundary fixture size=%d", len(large))
	}
	if _, err := v.Verify(context.Background(), large); err != nil {
		t.Fatalf("valid bounded token rejected: %v", err)
	}
	mc["padding"] = strings.Repeat("a", padding+4)
	tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), mc, nil), errAuthentication)
	clock.seconds.Store(tagMaxUnixTime - 300)
	v.mu.Lock()
	v.expiresAt = clock.Now().Add(tagJWKSTTL)
	v.mu.Unlock()
	if _, err := v.Verify(context.Background(), tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), tagTestClaims(clock), nil)); err != nil {
		t.Fatalf("maximum bounded expiry rejected: %v", err)
	}
	clock.Add(300 * time.Second)
	tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), tagTestClaims(clock), nil), errAuthentication)
}

func TestTAGVerifyDoesNotTrustTokenKeys(t *testing.T) {
	clock := newTAGTestClock()
	v, calls := tagCachedVerifier(t, clock)
	headers := map[string]any{
		"jku": "https://attacker.example.invalid/keys", "x5u": "https://attacker.example.invalid/cert",
		"jwk": map[string]any{"kty": "RSA", "kid": "key-a", "n": base64.RawURLEncoding.EncodeToString(tagTestRSA(t, 1).N.Bytes()), "e": "AQAB"},
	}
	// A valid signature does not make token-supplied keys or URLs trustworthy.
	if _, err := v.Verify(context.Background(), tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), tagTestClaims(clock), headers)); err != nil {
		t.Fatal(err)
	}
	tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 1), tagTestClaims(clock), headers), errAuthentication)
	if calls.Load() != 0 {
		t.Fatal("header key material was followed")
	}
}

func TestTAGVerifyCancellationAndClose(t *testing.T) {
	clock := newTAGTestClock()
	v, calls := tagCachedVerifier(t, clock)
	token := tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), tagTestClaims(clock), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if claims, err := v.Verify(ctx, token); claims != nil || err != errAuthentication {
		t.Fatalf("canceled Verify: %+v/%v", claims, err)
	}
	v.Close()
	tagAssertError(t, v, token, errAuthentication)
	if calls.Load() != 0 {
		t.Fatal("closed verifier networked")
	}
}
