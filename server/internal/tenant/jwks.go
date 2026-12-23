package tenant

import (
	"compress/gzip"
	"context"
	"crypto/rsa"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/alibabacloud/data-agent-mcp-server/internal/config"
)

const (
	tagJWKSMaxBody      = 1024 * 1024
	tagJWKSMaxKeys      = 32
	tagJWKSMaxWaiters   = 32
	tagJWKSTTL          = 5 * time.Minute
	tagJWKSMinAttempt   = 30 * time.Second
	tagJWKSFetchTimeout = 5 * time.Second
)

// Published key maps and RSA keys are immutable.
type tagVerifier struct {
	root            context.Context
	cancel          context.CancelFunc
	client          *http.Client
	jwksURL         string
	audience        string
	subjects        map[string]struct{}
	allowedTenantID string
	slots           chan struct{}
	now             func() time.Time

	mu          sync.Mutex
	keys        map[string]*rsa.PublicKey
	expiresAt   time.Time
	lastAttempt time.Time
	attempted   bool
	flight      *tagJWKSFlight
	closed      bool
	refreshes   sync.WaitGroup
}

type tagJWKSFlight struct {
	done    chan struct{}
	waiters int // guarded by the owning verifier's mu, including the initiating caller
}

func newTAGVerifier(baseCtx context.Context, cfg config.TAGJWTConfig, refreshSlots chan struct{}) *tagVerifier {
	root, cancel := context.WithCancel(baseCtx)
	transport := http.DefaultTransport
	if standard, ok := transport.(*http.Transport); ok {
		cloned := standard.Clone()
		if cloned.TLSClientConfig != nil {
			cloned.TLSClientConfig = cloned.TLSClientConfig.Clone()
			cloned.TLSClientConfig.InsecureSkipVerify = false
		}
		transport = cloned
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   tagJWKSFetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if refreshSlots == nil {
		refreshSlots = make(chan struct{}, 4)
	}
	v := &tagVerifier{
		root: root, cancel: cancel, client: client, audience: cfg.Audience,
		subjects: make(map[string]struct{}, len(cfg.AllowedSubjects)),
		slots:    refreshSlots, now: time.Now,
	}
	u, err := url.Parse(cfg.JWKSURL)
	if err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.Opaque == "" {
		v.jwksURL = cfg.JWKSURL
	}
	for _, subject := range cfg.AllowedSubjects {
		v.subjects[subject] = struct{}{}
	}
	if cfg.AllowedSubjects == nil {
		v.allowedTenantID = cfg.AllowedTenantID
	}
	return v
}

func (v *tagVerifier) active(ctx context.Context) bool {
	if ctx.Err() != nil || v.root.Err() != nil {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return !v.closed
}

// Seal admission under Add's lock before waiting for refreshes.
func (v *tagVerifier) Close() {
	v.mu.Lock()
	v.closed = true
	v.cancel()
	v.mu.Unlock()
	v.refreshes.Wait()
	v.client.CloseIdleConnections()
}

func (v *tagVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if ctx.Err() != nil || !tagValidKID(kid) {
		return nil, errAuthentication
	}
	v.mu.Lock()
	if v.closed || v.root.Err() != nil {
		v.mu.Unlock()
		return nil, errAuthentication
	}
	now := v.now()
	if key := v.keys[kid]; key != nil && now.Before(v.expiresAt) {
		v.mu.Unlock()
		return key, nil
	}
	flight := v.flight
	if flight == nil {
		if v.jwksURL == "" || (v.attempted && now.Sub(v.lastAttempt) < tagJWKSMinAttempt) {
			v.mu.Unlock()
			return nil, errAuthentication
		}
		flight = &tagJWKSFlight{done: make(chan struct{})}
		v.flight = flight
		v.attempted, v.lastAttempt = true, now
		// The registry owns refresh cancellation, including time spent waiting for a slot.
		flightCtx, cancel := context.WithTimeout(v.root, tagJWKSFetchTimeout)
		v.refreshes.Add(1)
		go v.refresh(flightCtx, cancel, flight)
	}
	if flight.waiters >= tagJWKSMaxWaiters {
		v.mu.Unlock()
		return nil, errAuthentication
	}
	flight.waiters++
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		flight.waiters--
		v.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return nil, errAuthentication
	case <-v.root.Done():
		return nil, errAuthentication
	case <-flight.done:
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	// Expired keys never become a fallback after a failed refresh.
	if ctx.Err() != nil || v.closed || v.root.Err() != nil || !v.now().Before(v.expiresAt) {
		return nil, errAuthentication
	}
	if key := v.keys[kid]; key != nil {
		return key, nil
	}
	return nil, errAuthentication
}

func (v *tagVerifier) refresh(ctx context.Context, cancel context.CancelFunc, flight *tagJWKSFlight) {
	defer v.refreshes.Done()
	defer cancel()
	var keys map[string]*rsa.PublicKey
	select {
	case v.slots <- struct{}{}:
		keys, _ = v.fetchJWKS(ctx)
		<-v.slots
	case <-ctx.Done():
	}
	v.mu.Lock()
	if keys != nil && ctx.Err() == nil && !v.closed && v.root.Err() == nil {
		v.keys = keys
		v.expiresAt = v.now().Add(tagJWKSTTL)
	}
	v.flight = nil
	close(flight.done)
	v.mu.Unlock()
}

func (v *tagVerifier) fetchJWKS(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return nil, errAuthentication
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, errAuthentication
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errAuthentication
	}
	var reader io.Reader = resp.Body
	// Bound decoded bytes even when a custom transport leaves gzip encoding intact.
	if !resp.Uncompressed && resp.Header.Get("Content-Encoding") != "" {
		if resp.Header.Get("Content-Encoding") != "gzip" {
			return nil, errAuthentication
		}
		decoded, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, errAuthentication
		}
		defer decoded.Close()
		reader = decoded
	}
	body, err := io.ReadAll(io.LimitReader(reader, tagJWKSMaxBody+1))
	if err != nil || len(body) > tagJWKSMaxBody {
		return nil, errAuthentication
	}
	return parseTAGJWKS(body)
}

func strictJWKSJSON(data []byte) bool { return strictJWTJSON(data) }

func parseTAGJWKS(body []byte) (map[string]*rsa.PublicKey, error) {
	if len(body) > tagJWKSMaxBody || !strictJWKSJSON(body) {
		return nil, errAuthentication
	}
	var document map[string]json.RawMessage
	if json.Unmarshal(body, &document) != nil || document == nil {
		return nil, errAuthentication
	}
	var entries []json.RawMessage
	if json.Unmarshal(document["keys"], &entries) != nil || len(entries) == 0 || len(entries) > tagJWKSMaxKeys {
		return nil, errAuthentication
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, entry := range entries {
		var fields map[string]json.RawMessage
		if json.Unmarshal(entry, &fields) != nil || fields == nil {
			return nil, errAuthentication
		}
		kty, ok := tagJWKString(fields, "kty", true)
		if !ok || kty == "" {
			return nil, errAuthentication
		}
		kid, kidOK := tagJWKString(fields, "kid", kty == "RSA")
		alg, algOK := tagJWKString(fields, "alg", false)
		use, useOK := tagJWKString(fields, "use", false)
		if !kidOK || !algOK || !useOK {
			return nil, errAuthentication
		}
		if _, present := fields["kid"]; present && !tagValidKID(kid) {
			return nil, errAuthentication
		}
		var operations []string
		if raw, present := fields["key_ops"]; present {
			if string(raw) == "null" || json.Unmarshal(raw, &operations) != nil || len(operations) == 0 {
				return nil, errAuthentication
			}
			seen := make(map[string]bool, len(operations))
			for _, operation := range operations {
				if operation == "" || seen[operation] {
					return nil, errAuthentication
				}
				seen[operation] = true
			}
		}
		if kty != "RSA" {
			continue
		}
		if !tagValidKID(kid) || (fields["alg"] != nil && alg != "RS256") || (fields["use"] != nil && use != "sig") ||
			(fields["key_ops"] != nil && (len(operations) != 1 || operations[0] != "verify")) {
			return nil, errAuthentication
		}
		for _, name := range []string{"d", "p", "q", "dp", "dq", "qi", "oth"} {
			if _, private := fields[name]; private {
				return nil, errAuthentication
			}
		}
		n, nOK := tagJWKString(fields, "n", true)
		e, eOK := tagJWKString(fields, "e", true)
		if !nOK || !eOK || len(n) > 1366 || len(e) > 6 {
			return nil, errAuthentication
		}
		modulus, nOK := tagDecodeBase64URL(n)
		exponent, eOK := tagDecodeBase64URL(e)
		if !nOK || !eOK || len(modulus) == 0 || len(exponent) == 0 || modulus[0] == 0 || exponent[0] == 0 {
			return nil, errAuthentication
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(modulus)}
		eValue := new(big.Int).SetBytes(exponent)
		if pub.N.BitLen() < 2048 || pub.N.BitLen() > 8192 || pub.N.Bit(0) == 0 ||
			!eValue.IsInt64() || eValue.Int64() < 3 || eValue.Int64() > 1<<31-1 || eValue.Bit(0) == 0 {
			return nil, errAuthentication
		}
		pub.E = int(eValue.Int64())
		if _, duplicate := keys[kid]; duplicate {
			return nil, errAuthentication
		}
		keys[kid] = pub
	}
	if len(keys) == 0 {
		return nil, errAuthentication
	}
	return keys, nil
}

func tagJWKString(fields map[string]json.RawMessage, name string, required bool) (string, bool) {
	raw, present := fields[name]
	if !present {
		return "", !required
	}
	var value string
	// JSON null is not an absent optional field.
	if string(raw) == "null" || json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}
