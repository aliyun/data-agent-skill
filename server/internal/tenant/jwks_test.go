package tenant

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func tagJWK(t *testing.T, index int, kid string) map[string]any {
	t.Helper()
	key := tagTestRSA(t, index)
	return map[string]any{
		"kty": "RSA", "kid": kid, "alg": "RS256", "use": "sig", "key_ops": []string{"verify"},
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB",
	}
}
func tagJWKDocument(t *testing.T, keys ...any) []byte {
	t.Helper()
	return tagMustJSON(t, map[string]any{"keys": keys})
}

func tagTLSFixture(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func tagTLSVerifier(t *testing.T, server *httptest.Server, clock *tagTestClock, slots chan struct{}) *tagVerifier {
	t.Helper()
	v := newTAGVerifier(context.Background(), tagTestConfig(server.URL+"/keys?fixed=1"), slots)
	// Trust only the fixture's local certificate without weakening TLS verification.
	v.client.Transport = server.Client().Transport
	v.now = clock.Now
	t.Cleanup(v.Close)
	return v
}

func tagExpectKey(t *testing.T, v *tagVerifier, kid string, expected *rsa.PublicKey) {
	t.Helper()
	key, err := v.key(context.Background(), kid)
	if expected == nil {
		if key != nil || err != errAuthentication {
			t.Fatalf("key(%q)=%v/%v, want authentication rejection", kid, key, err)
		}
	} else if err != nil || key == nil || key.E != expected.E || key.N.Cmp(expected.N) != 0 {
		t.Fatalf("key(%q) mismatch/error: %v", kid, err)
	}
}

func TestTAGJWKSParseValidAndLimits(t *testing.T) {
	for _, variant := range []string{"normal", "metadata-omitted", "other-key-type", "max-kid", "max-modulus", "32-keys"} {
		t.Run(variant, func(t *testing.T) {
			key := tagJWK(t, 0, "key-a")
			entries := []any{key}
			switch variant {
			case "metadata-omitted":
				delete(key, "alg")
				delete(key, "use")
				delete(key, "key_ops")
			case "other-key-type":
				entries = append(entries, map[string]any{"kty": "EC", "kid": "key-a", "alg": "ES256", "use": "sig", "key_ops": []string{"verify"}})
			case "max-kid":
				key["kid"] = strings.Repeat("a", 256)
			case "max-modulus":
				// Parsing checks the public integer's size, not private factors.
				n := new(big.Int).Lsh(big.NewInt(1), 8191)
				n.Add(n, big.NewInt(1))
				key["n"] = base64.RawURLEncoding.EncodeToString(n.Bytes())
			case "32-keys":
				for i := 1; i < 32; i++ {
					entries = append(entries, tagJWK(t, 0, fmt.Sprintf("key-%d", i)))
				}
			}
			keys, err := parseTAGJWKS(tagJWKDocument(t, entries...))
			if err != nil || len(keys) == 0 {
				t.Fatalf("valid set rejected: %v", err)
			}
			if variant == "32-keys" && len(keys) != 32 {
				t.Fatal("wrong set size")
			}
		})
	}
}

func TestTAGJWKSRejectsBadKeys(t *testing.T) {
	tooSmall := new(big.Int).Lsh(big.NewInt(1), 2046)
	tooSmall.Add(tooSmall, big.NewInt(1))
	tooLarge := new(big.Int).Lsh(big.NewInt(1), 8192)
	tooLarge.Add(tooLarge, big.NewInt(1))
	even := new(big.Int).Lsh(big.NewInt(1), 2047)
	for _, tc := range []struct {
		name, field string
		value       any
		remove      bool
	}{
		{"kty-missing", "kty", nil, true}, {"kty-null", "kty", nil, false}, {"kty-number", "kty", 1, false},
		{"kty-empty", "kty", "", false}, {"kid-missing", "kid", nil, true}, {"kid-null", "kid", nil, false},
		{"kid-empty", "kid", "", false}, {"kid-number", "kid", 1, false}, {"kid-long", "kid", strings.Repeat("a", 257), false},
		{"alg-null", "alg", nil, false}, {"alg-number", "alg", 1, false}, {"alg-empty", "alg", "", false},
		{"alg-hmac", "alg", "HS256", false}, {"alg-pss", "alg", "PS256", false}, {"alg-rs384", "alg", "RS384", false},
		{"use-null", "use", nil, false}, {"use-number", "use", 1, false}, {"use-encrypt", "use", "enc", false},
		{"ops-null", "key_ops", nil, false}, {"ops-empty", "key_ops", []string{}, false}, {"ops-scalar", "key_ops", "verify", false},
		{"ops-number", "key_ops", []int{1}, false}, {"ops-sign", "key_ops", []string{"sign"}, false},
		{"ops-duplicate", "key_ops", []string{"verify", "verify"}, false}, {"ops-mixed", "key_ops", []string{"verify", "encrypt"}, false},
		{"n-missing", "n", nil, true}, {"n-null", "n", nil, false}, {"n-empty", "n", "", false}, {"n-number", "n", 1, false},
		{"n-bad-base64", "n", "!!", false}, {"n-padded", "n", "AQAB=", false}, {"n-newline", "n", "AQ\nAB", false},
		{"n-leading-zero", "n", base64.RawURLEncoding.EncodeToString(append([]byte{0}, tagTestRSA(t, 0).N.Bytes()...)), false},
		{"n-small", "n", base64.RawURLEncoding.EncodeToString(tooSmall.Bytes()), false},
		{"n-large", "n", base64.RawURLEncoding.EncodeToString(tooLarge.Bytes()), false},
		{"n-even", "n", base64.RawURLEncoding.EncodeToString(even.Bytes()), false},
		{"e-missing", "e", nil, true}, {"e-null", "e", nil, false}, {"e-empty", "e", "", false},
		{"e-number", "e", 65537, false}, {"e-even", "e", "Ag", false}, {"e-one", "e", "AQ", false},
		{"e-leading-zero", "e", "AAEAAQ", false}, {"e-too-large", "e", "gAAAAQ", false},
		{"e-noncanonical", "e", "AR", false}, {"e-negative", "e", "-AQ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := tagJWK(t, 0, "key-a")
			if tc.remove {
				delete(key, tc.field)
			} else {
				key[tc.field] = tc.value
			}
			if keys, err := parseTAGJWKS(tagJWKDocument(t, key)); keys != nil || err != errAuthentication {
				t.Fatalf("bad set accepted: %d/%v", len(keys), err)
			}
		})
	}
	for _, field := range []string{"d", "p", "q", "dp", "dq", "qi", "oth"} {
		t.Run("private-"+field, func(t *testing.T) {
			key := tagJWK(t, 0, "key-a")
			key[field] = nil // Even null private material must not be accepted.
			if _, err := parseTAGJWKS(tagJWKDocument(t, key)); err != errAuthentication {
				t.Fatal("private RSA field accepted")
			}
		})
	}
}

func TestTAGJWKSStrictJSONAndSets(t *testing.T) {
	valid := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"empty", nil}, {"null", []byte(`null`)}, {"array", []byte(`[]`)}, {"missing-keys", []byte(`{}`)},
		{"null-keys", []byte(`{"keys":null}`)}, {"object-keys", []byte(`{"keys":{}}`)}, {"empty-keys", []byte(`{"keys":[]}`)},
		{"null-key", []byte(`{"keys":[null]}`)}, {"array-key", []byte(`{"keys":[[]]}`)},
		{"duplicate-root", append([]byte(`{"keys":[],`), valid[1:]...)},
		{"duplicate-kty", bytes.Replace(valid, []byte(`"kty":"RSA"`), []byte(`"kty":"EC","kty":"RSA"`), 1)},
		{"escaped-duplicate-kid", bytes.Replace(valid, []byte(`"kid":"key-a"`), []byte(`"kid":"evil","k\u0069d":"key-a"`), 1)},
		{"trailing-json", append(append([]byte{}, valid...), []byte(` {}`)...)},
		{"invalid-utf8", append([]byte{'{', '"', 0xff, '"', ':', '0', ','}, valid[1:]...)},
		{"unpaired-surrogate", append([]byte(`{"ignored":"\ud800",`), valid[1:]...)},
		{"nested-duplicate", append([]byte(`{"ignored":{"x":1,"x":2},`), valid[1:]...)},
		{"deep", append([]byte(`{"ignored":`+strings.Repeat("[", 65)+`0`+strings.Repeat("]", 65)+`,`), valid[1:]...)},
		{"no-rsa", tagJWKDocument(t, map[string]any{"kty": "EC", "kid": "ec", "alg": "ES256"})},
		{"duplicate-usable-kid", tagJWKDocument(t, tagJWK(t, 0, "key-a"), tagJWK(t, 1, "key-a"))},
		{"bad-unused-metadata", tagJWKDocument(t, tagJWK(t, 0, "key-a"), map[string]any{"kty": "EC", "alg": 256})},
		{"bad-unused-kid", tagJWKDocument(t, tagJWK(t, 0, "key-a"), map[string]any{"kty": "EC", "kid": nil})},
		{"bad-unused-ops", tagJWKDocument(t, tagJWK(t, 0, "key-a"), map[string]any{"kty": "EC", "key_ops": nil})},
		{"bad-rsa-not-defaulted", tagJWKDocument(t, tagJWK(t, 0, "key-a"), map[string]any{"kty": "RSA", "kid": "key-b", "alg": nil})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if keys, err := parseTAGJWKS(tc.body); keys != nil || err != errAuthentication {
				t.Fatalf("malformed set accepted: %d/%v", len(keys), err)
			}
		})
	}
	entries := make([]any, 33)
	for i := range entries {
		entries[i] = tagJWK(t, 0, fmt.Sprintf("key-%d", i))
	}
	if _, err := parseTAGJWKS(tagJWKDocument(t, entries...)); err != errAuthentication {
		t.Fatal("33 keys accepted")
	}
	bounded := append(append([]byte{}, valid...), bytes.Repeat([]byte(" "), tagJWKSMaxBody-len(valid))...)
	if _, err := parseTAGJWKS(bounded); err != nil {
		t.Fatal("exact 1MiB valid document rejected")
	}
	if _, err := parseTAGJWKS(append(bounded, ' ')); err != errAuthentication {
		t.Fatal("oversized decoded document accepted")
	}
}

func TestTAGJWKSLazyTLSFrozenURLAndHeaders(t *testing.T) {
	clock := newTAGTestClock()
	body := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	var requests atomic.Int64
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/keys?fixed=1" || r.Header.Get("Authorization") != "" ||
			r.Header.Get("X-Tag-Identity-Token") != "" || r.Header.Get("Cookie") != "" {
			t.Error("JWKS request changed URL or forwarded inbound credentials")
		}
		_, _ = w.Write(body)
	})
	cfg := tagTestConfig(server.URL + "/keys?fixed=1")
	v := newTAGVerifier(context.Background(), cfg, nil)
	v.client.Transport = server.Client().Transport
	v.now = clock.Now
	t.Cleanup(v.Close)
	cfg.JWKSURL = "https://attacker.invalid/keys"
	cfg.Audience = "https://attacker.invalid/mcp"
	cfg.AllowedSubjects[0] = tagOtherSubject
	if requests.Load() != 0 {
		t.Fatal("constructor networked")
	}
	for _, broken := range []string{"", "a.b.c", tagSign(t, jwt.SigningMethodHS256, []byte("secret"), tagTestClaims(clock), nil)} {
		tagAssertError(t, v, broken, errAuthentication)
	}
	if requests.Load() != 0 {
		t.Fatal("structurally invalid identity networked")
	}
	token := tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), tagTestClaims(clock), map[string]any{
		"jku": server.URL + "/attacker", "x5u": server.URL + "/certificate", "jwk": tagJWK(t, 1, "key-a"),
	})
	for i := 0; i < 3; i++ {
		if _, err := v.Verify(context.Background(), token); err != nil {
			t.Fatalf("TLS-backed verification: %v", err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("fresh known key fetched %d times", requests.Load())
	}
	clock.Add(31 * time.Second)
	tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 1), tagTestClaims(clock), nil), errAuthentication)
	if requests.Load() != 1 {
		t.Fatal("known key's bad signature refreshed")
	}
}

func TestTAGJWKSRequiresTLSValidationAndHTTPS(t *testing.T) {
	var requests atomic.Int64
	body := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(body)
	})
	v := newTAGVerifier(context.Background(), tagTestConfig(server.URL+"/keys"), nil)
	t.Cleanup(v.Close)
	tagExpectKey(t, v, "key-a", nil)
	if requests.Load() != 0 {
		t.Fatal("self-signed TLS bypassed normal trust")
	}
	for _, address := range []string{"http://127.0.0.1/keys", "https://user:password@127.0.0.1/keys", server.URL + "/keys#fragment", "https:///keys"} {
		t.Run(address, func(t *testing.T) {
			v := newTAGVerifier(context.Background(), tagTestConfig(address), nil)
			v.client.Transport = server.Client().Transport
			t.Cleanup(v.Close)
			tagExpectKey(t, v, "key-a", nil)
		})
	}
	if requests.Load() != 0 {
		t.Fatal("invalid trusted URL networked")
	}
	if transport, ok := v.client.Transport.(*http.Transport); ok {
		if transport == http.DefaultTransport || (transport.TLSClientConfig != nil && transport.TLSClientConfig.InsecureSkipVerify) {
			t.Fatal("transport not cloned or TLS validation disabled")
		}
	}
}

func TestTAGJWKSRedirectAndDecodedSize(t *testing.T) {
	clock := newTAGTestClock()
	body := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	var redirected atomic.Int64
	destination := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		_, _ = w.Write(body)
	})
	redirector := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL+"/keys", http.StatusFound)
	})
	v := tagTLSVerifier(t, redirector, clock, nil)
	tagExpectKey(t, v, "key-a", nil)
	if redirected.Load() != 0 {
		t.Fatal("JWKS redirect was followed")
	}
	for _, variant := range []string{"exact", "too-large", "gzip-exact", "gzip-too-large", "gzip-manual-exact", "gzip-manual-too-large", "bad-gzip", "unsupported-encoding", "status", "bad-json"} {
		t.Run(variant, func(t *testing.T) {
			payload := append(append([]byte{}, body...), bytes.Repeat([]byte(" "), tagJWKSMaxBody-len(body))...)
			if strings.Contains(variant, "too-large") {
				payload = append(payload, ' ')
			}
			server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
				switch variant {
				case "status":
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, "secret upstream diagnostics")
					return
				case "bad-json":
					_, _ = io.WriteString(w, "not-json secret upstream diagnostics")
					return
				case "bad-gzip":
					w.Header().Set("Content-Encoding", "gzip")
					_, _ = io.WriteString(w, "not gzip")
					return
				case "unsupported-encoding":
					w.Header().Set("Content-Encoding", "br")
					_, _ = w.Write(body)
					return
				}
				if strings.HasPrefix(variant, "gzip-") {
					w.Header().Set("Content-Encoding", "gzip")
					writer := gzip.NewWriter(w)
					_, _ = writer.Write(payload)
					_ = writer.Close()
				} else {
					_, _ = w.Write(payload)
				}
			})
			v := tagTLSVerifier(t, server, clock, nil)
			if strings.Contains(variant, "manual") {
				transport := server.Client().Transport.(*http.Transport).Clone()
				transport.DisableCompression = true
				v.client.Transport = transport
			}
			var expected *rsa.PublicKey
			if variant == "exact" || variant == "gzip-exact" || variant == "gzip-manual-exact" {
				expected = &tagTestRSA(t, 0).PublicKey
			}
			tagExpectKey(t, v, "key-a", expected)
		})
	}
}

func TestTAGJWKSCacheRotationTTLAndFailureThrottle(t *testing.T) {
	clock := newTAGTestClock()
	var body atomic.Pointer[[]byte]
	initial := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	body.Store(&initial)
	var requests atomic.Int64
	var failure atomic.Bool
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if failure.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "upstream credentials never exposed")
			return
		}
		_, _ = w.Write(*body.Load())
	})
	v := tagTLSVerifier(t, server, clock, nil)
	tagExpectKey(t, v, "key-a", &tagTestRSA(t, 0).PublicKey)
	v.mu.Lock()
	initialExpiry := v.expiresAt
	v.mu.Unlock()
	for i := 0; i < 100; i++ {
		tagExpectKey(t, v, fmt.Sprintf("unknown-%d", i), nil)
	}
	if requests.Load() != 1 {
		t.Fatal("successful fetch did not throttle unknown kids")
	}
	clock.Add(30 * time.Second)
	failure.Store(true)
	tagExpectKey(t, v, "unknown-failure", nil)
	tagExpectKey(t, v, "key-a", &tagTestRSA(t, 0).PublicKey)
	for i := 0; i < 100; i++ {
		tagExpectKey(t, v, fmt.Sprintf("failed-unknown-%d", i), nil)
	}
	v.mu.Lock()
	if v.expiresAt != initialExpiry || len(v.keys) != 1 {
		t.Error("failed fetch extended TTL or added unbounded negative entries")
	}
	v.mu.Unlock()
	if requests.Load() != 2 {
		t.Fatal("failed fetch was not throttled")
	}
	clock.Add(30 * time.Second)
	failure.Store(false)
	rotated := tagJWKDocument(t, tagJWK(t, 1, "key-b"))
	body.Store(&rotated)
	tagExpectKey(t, v, "key-b", &tagTestRSA(t, 1).PublicKey)
	tagExpectKey(t, v, "key-a", nil) // Removed keys must disappear immediately.
	if requests.Load() != 3 {
		t.Fatal("rotation or unknown kid retried more than once")
	}
	clock.Add(tagJWKSTTL - time.Second)
	tagExpectKey(t, v, "key-b", &tagTestRSA(t, 1).PublicKey)
	if requests.Load() != 3 {
		t.Fatal("fresh key refreshed before hard TTL")
	}
	clock.Add(time.Second)
	failure.Store(true)
	tagExpectKey(t, v, "key-b", nil) // Exact TTL is expired, not stale fallback.
	tagExpectKey(t, v, "key-b", nil)
	if requests.Load() != 4 {
		t.Fatal("expired-cache failure was not throttled")
	}
	clock.Add(30 * time.Second)
	failure.Store(false)
	tagExpectKey(t, v, "key-b", &tagTestRSA(t, 1).PublicKey)
	if requests.Load() != 5 {
		t.Fatal("known expired key did not recover after one refresh")
	}
}

func TestTAGJWKSUnknownKidOneRefreshAndIndependentProfiles(t *testing.T) {
	clock := newTAGTestClock()
	var requests atomic.Int64
	var activeKey atomic.Int64
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		index := int(activeKey.Load())
		_, _ = w.Write(tagJWKDocument(t, tagJWK(t, index, fmt.Sprintf("key-%d", index))))
	})
	slots := make(chan struct{}, 4)
	a := tagTLSVerifier(t, server, clock, slots)
	b := tagTLSVerifier(t, server, clock, slots)
	tagExpectKey(t, a, "key-0", &tagTestRSA(t, 0).PublicKey)
	activeKey.Store(1)
	tagExpectKey(t, b, "key-1", &tagTestRSA(t, 1).PublicKey)
	tagExpectKey(t, a, "key-1", nil)
	tagExpectKey(t, b, "key-0", nil)
	if requests.Load() != 2 {
		t.Fatal("profile cache or throttle was shared")
	}
	clock.Add(30 * time.Second)
	tagExpectKey(t, a, "attacker/../kid", nil)
	if requests.Load() != 3 {
		t.Fatal("unknown kid did not perform exactly one allowed refresh")
	}
	// That one successful rotation evicts a's old key, without touching b.
	tagExpectKey(t, a, "key-0", nil)
	tagExpectKey(t, a, "key-1", &tagTestRSA(t, 1).PublicKey)
	tagExpectKey(t, b, "key-1", &tagTestRSA(t, 1).PublicKey)
	if requests.Load() != 3 {
		t.Fatal("one request looped or keyed URL changed")
	}
}

func tagWaitForFlight(t *testing.T, v *tagVerifier, waiters int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		v.mu.Lock()
		ready := v.flight != nil && v.flight.waiters == waiters
		v.mu.Unlock()
		if ready {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("refresh did not reach %d admitted waiters", waiters)
}
func tagReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for synthetic network task")
		var zero T
		return zero
	}
}

func TestTAGJWKSConcurrentCoalescingAndWaiterLimit(t *testing.T) {
	clock := newTAGTestClock()
	body := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var requests atomic.Int64
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		started <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write(body)
		case <-r.Context().Done():
		}
	})
	defer close(release)
	v := tagTLSVerifier(t, server, clock, nil)
	results := make(chan error, 32)
	for i := 0; i < 32; i++ {
		go func() {
			key, err := v.key(context.Background(), "key-a")
			if key == nil && err == nil {
				err = errors.New("missing trusted key")
			}
			results <- err
		}()
	}
	tagReceive(t, started)
	tagWaitForFlight(t, v, 32)
	tagExpectKey(t, v, "key-a", nil) // The 33rd waiter is rejected, not blocked.
	release <- struct{}{}
	// The single shared handler releases all admitted waiters.
	for i := 0; i < 32; i++ {
		if err := tagReceive(t, results); err != nil {
			t.Fatalf("coalesced waiter rejected: %v", err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("coalesced requests fetched %d times", requests.Load())
	}
}

func TestTAGJWKSWaiterCancelDoesNotCancelSharedFlight(t *testing.T) {
	clock := newTAGTestClock()
	body := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	canceled := make(chan struct{}, 1)
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write(body)
		case <-r.Context().Done():
			canceled <- struct{}{}
		}
	})
	defer close(release)
	v := tagTLSVerifier(t, server, clock, nil)
	firstCtx, firstCancel := context.WithCancel(context.Background())
	defer firstCancel()
	first := make(chan error, 1)
	go func() { _, err := v.key(firstCtx, "key-a"); first <- err }()
	tagReceive(t, started)
	second := make(chan error, 1)
	go func() { _, err := v.key(context.Background(), "key-a"); second <- err }()
	tagWaitForFlight(t, v, 2)
	firstCancel()
	if err := tagReceive(t, first); err != errAuthentication {
		t.Fatal("canceled waiter not rejected")
	}
	tagWaitForFlight(t, v, 1)
	select {
	case <-canceled:
		t.Fatal("first request cancellation canceled the shared network flight")
	default:
	}
	release <- struct{}{}
	if err := tagReceive(t, second); err != nil {
		t.Fatalf("second waiter failed: %v", err)
	}
}

func TestTAGJWKSSharedRegistrySlots(t *testing.T) {
	clock := newTAGTestClock()
	body := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	started := make(chan struct{}, 8)
	release := make(chan struct{}, 8)
	var concurrent, peak, total atomic.Int64
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		current := concurrent.Add(1)
		defer concurrent.Add(-1)
		total.Add(1)
		for old := peak.Load(); current > old; old = peak.Load() {
			if peak.CompareAndSwap(old, current) {
				break
			}
		}
		started <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write(body)
		case <-r.Context().Done():
		}
	})
	slots := make(chan struct{}, 4)
	results := make(chan error, 6)
	verifiers := make([]*tagVerifier, 6)
	for i := range verifiers {
		verifiers[i] = tagTLSVerifier(t, server, clock, slots)
		go func(v *tagVerifier) { _, err := v.key(context.Background(), "key-a"); results <- err }(verifiers[i])
	}
	for _, v := range verifiers {
		tagWaitForFlight(t, v, 1)
	}
	for i := 0; i < 4; i++ {
		tagReceive(t, started)
	}
	if total.Load() != 4 || len(slots) != 4 {
		t.Fatalf("slot cap violated: requests=%d occupied=%d", total.Load(), len(slots))
	}
	for i := 0; i < 6; i++ {
		release <- struct{}{}
	}
	for i := 0; i < 6; i++ {
		if err := tagReceive(t, results); err != nil {
			t.Fatal(err)
		}
	}
	if total.Load() != 6 || peak.Load() > 4 || len(slots) != 0 {
		t.Fatalf("refresh slots leaked: total=%d peak=%d slots=%d", total.Load(), peak.Load(), len(slots))
	}
}

func TestTAGJWKSFlightTimeoutIncludesSlotWaitAndThrottles(t *testing.T) {
	clock := newTAGTestClock()
	slots := make(chan struct{}, 1)
	slots <- struct{}{} // Hold the entire shared capacity, with no network I/O.
	var requests atomic.Int64
	v := newTAGVerifier(context.Background(), tagTestConfig("https://jwks.invalid/keys"), slots)
	v.now = clock.Now
	v.client.Transport = tagTestRoundTripper(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("network must never be reached")
	})
	t.Cleanup(v.Close)
	start := time.Now()
	tagExpectKey(t, v, "key-a", nil)
	elapsed := time.Since(start)
	if elapsed < 4500*time.Millisecond || elapsed > 7*time.Second || requests.Load() != 0 {
		t.Fatalf("total 5s deadline omitted slot wait: elapsed=%v requests=%d", elapsed, requests.Load())
	}
	<-slots
	tagExpectKey(t, v, "key-a", nil)
	if requests.Load() != 0 {
		t.Fatal("timeout was not counted for attempt throttling")
	}
}

func TestTAGJWKSRequestCancelWhileWaitingForSlot(t *testing.T) {
	clock := newTAGTestClock()
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	var requests atomic.Int64
	body := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	v := newTAGVerifier(context.Background(), tagTestConfig("https://jwks.invalid/keys"), slots)
	v.now = clock.Now
	v.client.Transport = tagTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	t.Cleanup(v.Close)
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := v.key(ctx, "key-a"); first <- err }()
	tagWaitForFlight(t, v, 1)
	cancel()
	if err := tagReceive(t, first); err != errAuthentication {
		t.Fatal("slot waiter cancellation ignored")
	}
	tagWaitForFlight(t, v, 0)
	second := make(chan error, 1)
	go func() { _, err := v.key(context.Background(), "key-a"); second <- err }()
	tagWaitForFlight(t, v, 1)
	<-slots
	if err := tagReceive(t, second); err != nil || requests.Load() != 1 {
		t.Fatalf("shared flight did not survive cancellation: %v requests=%d", err, requests.Load())
	}
}

func TestTAGJWKSCloseCancelsAndJoinsNetwork(t *testing.T) {
	clock := newTAGTestClock()
	started := make(chan struct{}, 1)
	networkDone := make(chan struct{}, 1)
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		networkDone <- struct{}{}
	})
	v := tagTLSVerifier(t, server, clock, nil)
	result := make(chan error, 1)
	go func() { _, err := v.key(context.Background(), "key-a"); result <- err }()
	tagReceive(t, started)
	closed := make(chan struct{}, 1)
	go func() { v.Close(); closed <- struct{}{} }()
	tagReceive(t, closed)
	tagReceive(t, networkDone)
	if err := tagReceive(t, result); err != errAuthentication {
		t.Fatal("close did not reject waiter")
	}
	v.mu.Lock()
	if !v.closed || v.flight != nil || len(v.slots) != 0 {
		t.Error("Close did not reclaim flight/slot")
	}
	v.mu.Unlock()
	tagExpectKey(t, v, "key-a", nil)
}

func TestTAGJWKSCloseAdmissionRaceAndRootCancellation(t *testing.T) {
	for iteration := 0; iteration < 50; iteration++ {
		root, cancel := context.WithCancel(context.Background())
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		v := newTAGVerifier(root, tagTestConfig("https://jwks.invalid/keys"), slots)
		var requests atomic.Int64
		v.client.Transport = tagTestRoundTripper(func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			return nil, errors.New("blocked synthetic network")
		})
		start := make(chan struct{})
		var group sync.WaitGroup
		for i := 0; i < 16; i++ {
			group.Add(1)
			go func() {
				defer group.Done()
				<-start
				_, _ = v.key(context.Background(), "key-a")
			}()
		}
		for i := 0; i < 4; i++ {
			group.Add(1)
			go func() { defer group.Done(); <-start; v.Close() }()
		}
		close(start)
		cancel()
		group.Wait()
		v.Close()
		tagExpectKey(t, v, "key-a", nil)
		if requests.Load() != 0 || len(slots) != 1 {
			t.Fatal("Close/root cancellation admitted network or lost another profile's slot")
		}
	}
}

func TestTAGJWKSFreshKnownKeyDuringRefresh(t *testing.T) {
	clock := newTAGTestClock()
	var requests atomic.Int64
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	initial := tagJWKDocument(t, tagJWK(t, 0, "key-a"))
	rotated := tagJWKDocument(t, tagJWK(t, 1, "key-b"))
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			_, _ = w.Write(initial)
			return
		}
		started <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write(rotated)
		case <-r.Context().Done():
		}
	})
	defer close(release)
	v := tagTLSVerifier(t, server, clock, nil)
	tagExpectKey(t, v, "key-a", &tagTestRSA(t, 0).PublicKey)
	clock.Add(30 * time.Second)
	refreshResult := make(chan error, 1)
	go func() { _, err := v.key(context.Background(), "key-b"); refreshResult <- err }()
	tagReceive(t, started)
	// This cannot wait for the blocked network handler or hold a network lock.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	key, err := v.key(ctx, "key-a")
	if err != nil || key == nil || ctx.Err() != nil {
		t.Fatalf("fresh old key blocked by unrelated refresh: %v", err)
	}
	release <- struct{}{}
	if err := tagReceive(t, refreshResult); err != nil {
		t.Fatal(err)
	}
	tagExpectKey(t, v, "key-a", nil)
	tagExpectKey(t, v, "key-b", &tagTestRSA(t, 1).PublicKey)
	if requests.Load() != 2 {
		t.Fatal("removed key initiated another refresh inside the throttle window")
	}
}

func TestTAGJWKSSameKIDRotationRequiresTTL(t *testing.T) {
	clock := newTAGTestClock()
	var requests, activeKey atomic.Int64
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(tagJWKDocument(t, tagJWK(t, int(activeKey.Load()), "key-a")))
	})
	v := tagTLSVerifier(t, server, clock, nil)
	if _, err := v.Verify(context.Background(), tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 0), tagTestClaims(clock), nil)); err != nil {
		t.Fatal(err)
	}
	clock.Add(30 * time.Second)
	activeKey.Store(1)
	tagAssertError(t, v, tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 1), tagTestClaims(clock), nil), errAuthentication)
	if requests.Load() != 1 {
		t.Fatal("same-kid signature mismatch caused refresh")
	}
	clock.Add(tagJWKSTTL - 30*time.Second)
	if _, err := v.Verify(context.Background(), tagSign(t, jwt.SigningMethodRS256, tagTestRSA(t, 1), tagTestClaims(clock), nil)); err != nil {
		t.Fatalf("expired key did not rotate at the hard TTL: %v", err)
	}
	if requests.Load() != 2 {
		t.Fatal("TTL rotation did not perform exactly one refresh")
	}
}

func TestTAGJWKSTLSNetworkTimeout(t *testing.T) {
	t.Parallel()
	clock := newTAGTestClock()
	started := make(chan struct{}, 1)
	finished := make(chan struct{}, 1)
	server := tagTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		finished <- struct{}{}
	})
	v := tagTLSVerifier(t, server, clock, nil)
	result := make(chan error, 1)
	start := time.Now()
	go func() { _, err := v.key(context.Background(), "key-a"); result <- err }()
	tagReceive(t, started)
	if err := tagReceive(t, result); err != errAuthentication {
		t.Fatal("network timeout did not return the safe authentication error")
	}
	tagReceive(t, finished)
	elapsed := time.Since(start)
	if elapsed < 4500*time.Millisecond || elapsed > 7*time.Second {
		t.Fatalf("network was not bounded by the 5s refresh deadline: %v", elapsed)
	}
	v.mu.Lock()
	if v.flight != nil || len(v.slots) != 0 {
		t.Error("timed-out refresh leaked a flight or slot")
	}
	v.mu.Unlock()
	tagExpectKey(t, v, "key-a", nil)
	select {
	case <-started:
		t.Fatal("network timeout did not throttle another attempt")
	default:
	}
}

func TestTAGJWKSNetworkDeadlineAndOldCache(t *testing.T) {
	clock := newTAGTestClock()
	v, calls := tagCachedVerifier(t, clock)
	clock.Add(30 * time.Second)
	v.client.Transport = tagTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if _, ok := req.Context().Deadline(); !ok {
			t.Error("refresh did not have an independent deadline")
		}
		return nil, errors.New("private network cause")
	})
	tagExpectKey(t, v, "unknown", nil)
	tagExpectKey(t, v, "key-a", &tagTestRSA(t, 0).PublicKey)
	clock.Add(tagJWKSTTL)
	tagExpectKey(t, v, "key-a", nil)
	if calls.Load() != 2 {
		t.Fatal("network failure retried in one request or stale key accepted")
	}
}
