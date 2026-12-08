package dataagent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	credential "github.com/aliyun/credentials-go/credentials"
)

func isolateCredentialChain(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{
		"DEBUG", "ALIBABA_CLOUD_ACCESS_KEY_ID", "ALIBABA_CLOUD_ACCESS_KEY_SECRET", "ALIBABA_CLOUD_SECURITY_TOKEN",
		"ALIBABA_CLOUD_ROLE_ARN", "ALIBABA_CLOUD_OIDC_PROVIDER_ARN", "ALIBABA_CLOUD_OIDC_TOKEN_FILE",
		"ALIBABA_CLOUD_PROFILE", "ALIBABA_CLOUD_CONFIG_FILE", "ALIBABA_CLOUD_ECS_METADATA", "ALIBABA_CLOUD_CREDENTIALS_URI",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("ALIBABA_CLOUD_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("ALIBABA_CLOUD_CLI_PROFILE_DISABLED", "true")
	t.Setenv("ALIBABA_CLOUD_ECS_METADATA_DISABLED", "true")
}

func TestLoadCredentialUsesSDKEnvironmentProvider(t *testing.T) {
	isolateCredentialChain(t)
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_ID", "test-ak")
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET", "test-sk")
	t.Setenv("ALIBABA_CLOUD_SECURITY_TOKEN", "test-sts")
	c, err := LoadCredential()
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessKeyID != "test-ak" || c.AccessKeySecret != "test-sk" || c.SecurityToken != "test-sts" {
		t.Fatal("SDK credential tuple not preserved")
	}
}

func TestLoadCredentialUsesSDKCLIProfile(t *testing.T) {
	isolateCredentialChain(t)
	t.Setenv("ALIBABA_CLOUD_CLI_PROFILE_DISABLED", "false")
	configDir := filepath.Join(os.Getenv("HOME"), ".aliyun")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"current":"test","profiles":[{"name":"test","mode":"AK","access_key_id":"profile-ak","access_key_secret":"profile-sk"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadCredential()
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessKeyID != "profile-ak" || c.AccessKeySecret != "profile-sk" {
		t.Fatal("SDK profile not selected")
	}
}

func TestSDKCLIProfileUpgradeCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, current, selected, mode, token  string
		environment, emptyCurrent, customPath bool
	}{
		{name: "current AK profile", current: "legacy", mode: "AK"},
		{name: "current STS profile", current: "legacy", mode: "StsToken", token: "synthetic-legacy-sts"},
		{name: "default AK profile without current", mode: "AK"},
		{name: "default STS profile without current", mode: "StsToken", token: "synthetic-legacy-sts"},
		{name: "default AK profile with empty current", mode: "AK", emptyCurrent: true},
		{name: "explicit CLI config file", mode: "StsToken", token: "synthetic-legacy-sts", customPath: true},
		{name: "explicit SDK profile", current: "legacy", selected: "selected", mode: "AK"},
		{name: "environment retains priority", current: "legacy", mode: "StsToken", token: "synthetic-legacy-sts", environment: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCredentialChain(t)
			t.Setenv("ALIBABA_CLOUD_CLI_PROFILE_DISABLED", "false")
			t.Setenv("ALIBABA_CLOUD_PROFILE", tc.selected)
			profileName := tc.current
			if profileName == "" {
				profileName = "default"
			}
			profiles := []map[string]string{{"name": profileName, "mode": tc.mode, "access_key_id": "synthetic-legacy-ak", "access_key_secret": "synthetic-legacy-sk", "sts_token": tc.token}}
			if tc.selected != "" {
				profiles = append(profiles, map[string]string{"name": tc.selected, "mode": "AK", "access_key_id": "synthetic-selected-ak", "access_key_secret": "synthetic-selected-sk"})
			}
			body := map[string]any{"profiles": profiles}
			if tc.current != "" || tc.emptyCurrent {
				body["current"] = tc.current
			}
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			configDir := filepath.Join(os.Getenv("HOME"), ".aliyun")
			if err := os.MkdirAll(configDir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(configDir, "config.json")
			if tc.customPath {
				path = filepath.Join(t.TempDir(), "legacy-cli.json")
				t.Setenv("ALIBABA_CLOUD_CONFIG_FILE", path)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			wantAK, wantSK, wantToken := "synthetic-legacy-ak", "synthetic-legacy-sk", tc.token
			if tc.selected != "" {
				wantAK, wantSK, wantToken = "synthetic-selected-ak", "synthetic-selected-sk", ""
			}
			if tc.environment {
				wantAK, wantSK, wantToken = "synthetic-env-ak", "synthetic-env-sk", "synthetic-env-sts"
				t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_ID", wantAK)
				t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET", wantSK)
				t.Setenv("ALIBABA_CLOUD_SECURITY_TOKEN", wantToken)
			}
			provider, err := NewCredentialProvider()
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				got, err := CredentialFromProvider(provider)
				if err != nil {
					t.Fatalf("SDK profile read failed: %v", err)
				}
				if got.AccessKeyID != wantAK || got.AccessKeySecret != wantSK || got.SecurityToken != wantToken {
					t.Fatal("SDK did not preserve the selected credential tuple")
				}
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(data) {
				t.Fatal("credential loading changed the CLI configuration")
			}
		})
	}
}

func TestSDKCLIProfileInvalidSelectionFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, mode, selected string
		disabled             bool
	}{
		{name: "unsupported mode", mode: "unsupported"},
		{name: "missing mode"},
		{name: "missing explicit profile", mode: "AK", selected: "missing"},
		{name: "disabled CLI profile", mode: "AK", disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCredentialChain(t)
			t.Setenv("ALIBABA_CLOUD_PROFILE", tc.selected)
			if !tc.disabled {
				t.Setenv("ALIBABA_CLOUD_CLI_PROFILE_DISABLED", "false")
			}
			configDir := filepath.Join(os.Getenv("HOME"), ".aliyun")
			if err := os.MkdirAll(configDir, 0700); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]any{"profiles": []map[string]string{{"name": "default", "mode": tc.mode, "access_key_id": "synthetic-private-ak", "access_key_secret": "synthetic-private-sk"}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(configDir, "config.json"), body, 0600); err != nil {
				t.Fatal(err)
			}
			provider, err := NewCredentialProvider()
			if err != nil {
				t.Fatal(err)
			}
			got, err := CredentialFromProvider(provider)
			if got != nil || !errors.Is(err, errCredentialUnavailable) || strings.Contains(err.Error(), "synthetic-private") {
				t.Fatal("invalid or disabled CLI selection did not fail safely")
			}
		})
	}
}

func TestSDKUnsafeCredentialCommand(t *testing.T) {
	if os.Getenv("MCP_UNSAFE_SDK_PROFILE_HELPER") != "1" {
		return
	}
	if err := os.WriteFile(os.Getenv("MCP_UNSAFE_SDK_PROFILE_MARKER"), []byte("executed"), 0600); err != nil {
		os.Exit(2)
	}
	fmt.Print(`{"access_key_id":"synthetic-stdout-ak","access_key_secret":"synthetic-stdout-sk","sts_token":"synthetic-stdout-token",invalid`)
	os.Exit(0)
}

func TestSDKUnsafeCredentialProvider(t *testing.T) {
	if os.Getenv("MCP_UNSAFE_SDK_PROFILE_HELPER") != "1" {
		return
	}
	http.DefaultTransport = &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
		_ = os.WriteFile(os.Getenv("MCP_UNSAFE_SDK_PROFILE_MARKER"), []byte("network"), 0600)
		return nil, errors.New("synthetic credential request blocked")
	}}
	provider, err := NewCredentialProvider()
	if err != nil {
		os.Exit(2)
	}
	got, err := CredentialFromProvider(provider)
	if got != nil || !errors.Is(err, errCredentialUnavailable) || strings.Contains(err.Error(), "synthetic-stdout-") {
		os.Exit(3)
	}
	os.Exit(0)
}

func TestSDKUnsupportedProfilesDoNotWriteStdout(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"External", "OAuth"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			configDir := filepath.Join(home, ".aliyun")
			if err := os.Mkdir(configDir, 0700); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]any{"current": "default", "profiles": []map[string]string{{
				"name": "default", "mode": mode, "process_command": executable + " -test.run=^TestSDKUnsafeCredentialCommand$",
				"oauth_site_type": "CN", "oauth_refresh_token": "synthetic-stdout-refresh-token",
			}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(configDir, "config.json"), body, 0600); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(home, "provider-executed")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestSDKUnsafeCredentialProvider$")
			cmd.Env = []string{
				"HOME=" + home, "USERPROFILE=" + home, "MCP_UNSAFE_SDK_PROFILE_HELPER=1", "MCP_UNSAFE_SDK_PROFILE_MARKER=" + marker,
				"ALIBABA_CLOUD_CLI_PROFILE_DISABLED=false", "ALIBABA_CLOUD_ECS_METADATA_DISABLED=true",
				"ALIBABA_CLOUD_CREDENTIALS_FILE=" + filepath.Join(home, "missing-credentials"),
			}
			output, err := cmd.CombinedOutput()
			if err != nil || len(output) != 0 {
				t.Fatal("SDK credential failure wrote non-protocol output or exited unexpectedly")
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("unsupported CLI profile executed a command or attempted a network request")
			}
		})
	}
}

func TestCredentialChainUnavailableFailsWithoutSecrets(t *testing.T) {
	isolateCredentialChain(t)
	t.Setenv("ALIBABA_CLOUD_CLI_PROFILE_DISABLED", "false")
	configDir := filepath.Join(os.Getenv("HOME"), ".aliyun")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"secret":"profile-secret",malformed`), 0600); err != nil {
		t.Fatal(err)
	}
	provider, err := NewCredentialProvider()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		c, err := CredentialFromProvider(provider)
		if c != nil || err == nil || strings.Contains(err.Error(), "profile-secret") {
			t.Fatalf("got %v", err)
		}
	}
}

type changingCredentialProvider struct {
	credential.Credential // deprecated per-field access must never be used
	mu                    sync.Mutex
	model                 *credential.CredentialModel
	err                   error
	calls                 int
}

func (p *changingCredentialProvider) GetCredential() (*credential.CredentialModel, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.model, p.err
}

func credentialTestModel(ak, sk, token string) *credential.CredentialModel {
	return &credential.CredentialModel{AccessKeyId: &ak, AccessKeySecret: &sk, SecurityToken: &token}
}

func TestRetainedCredentialProviderRotatesAndFailsClosed(t *testing.T) {
	isolateCredentialChain(t)
	fake := &changingCredentialProvider{model: credentialTestModel("first-ak", "first-sk", "first-token")}
	provider := &lockedCredentialProvider{Credential: fake}
	first, err := CredentialFromProvider(provider)
	if err != nil || first.AccessKeyID != "first-ak" {
		t.Fatalf("first fetch: %v", err)
	}
	fake.model = credentialTestModel("second-ak", "second-sk", "second-token")
	second, err := CredentialFromProvider(provider)
	if err != nil || second.AccessKeyID != "second-ak" || second.SecurityToken != "second-token" {
		t.Fatalf("rotation: %v", err)
	}
	fake.err = errors.New("https://sts/?AccessKeyId=secret-ak&Signature=secret-signature raw-profile-secret")
	failed, err := CredentialFromProvider(provider)
	if failed != nil || !errors.Is(err, errCredentialUnavailable) {
		t.Fatalf("failure did not fail closed: %v", err)
	}
	if fake.calls != 3 {
		t.Fatalf("wanted one coherent SDK read per access, got %d", fake.calls)
	}
}

func TestCredentialProviderRejectsInvalidResults(t *testing.T) {
	isolateCredentialChain(t)
	for _, tc := range []struct {
		name  string
		model *credential.CredentialModel
	}{
		{"nil", nil},
		{"empty key", credentialTestModel("", "sk", "token")},
		{"empty secret", credentialTestModel("ak", "", "token")},
		{"whitespace key", credentialTestModel(" ", "sk", "token")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &changingCredentialProvider{model: tc.model}
			c, err := CredentialFromProvider(provider)
			if c != nil || !errors.Is(err, errCredentialUnavailable) {
				t.Fatalf("got %v", err)
			}
		})
	}
	if c, err := CredentialFromProvider(nil); c != nil || err == nil {
		t.Fatal("nil provider accepted")
	}
}

func TestCredentialSDKDebugModeRejected(t *testing.T) {
	isolateCredentialChain(t)
	t.Setenv("DEBUG", "other,credential")
	if _, err := NewCredentialProvider(); err == nil {
		t.Fatal("unsafe SDK debug accepted")
	}
	fake := &changingCredentialProvider{model: credentialTestModel("ak", "sk", "token")}
	if _, err := CredentialFromProvider(fake); err == nil || fake.calls != 0 {
		t.Fatal("SDK called with unsafe debug enabled")
	}
}

func TestSDKDefaultChainURIRefreshFailsClosed(t *testing.T) {
	isolateCredentialChain(t)
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n > 2 {
			http.Error(w, "raw-provider-secret", http.StatusInternalServerError)
			return
		}
		ak := "first-ak"
		if n == 2 {
			ak = "rotated-ak"
		}
		json.NewEncoder(w).Encode(map[string]string{
			"AccessKeyId": ak, "AccessKeySecret": "test-sk", "SecurityToken": "test-sts",
			"Expiration": time.Now().Add(time.Minute).UTC().Format("2006-01-02T15:04:05Z"),
		})
	}))
	defer endpoint.Close()
	t.Setenv("ALIBABA_CLOUD_CREDENTIALS_URI", endpoint.URL)
	provider, err := NewCredentialProvider()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first-ak", "rotated-ak"} {
		c, err := CredentialFromProvider(provider)
		if err != nil || c.AccessKeyID != want {
			t.Fatalf("SDK refresh: credential=%v error=%v", c != nil, err)
		}
	}
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_ID", "fallback-ak")
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET", "fallback-sk")
	for i := 0; i < 2; i++ {
		if c, err := CredentialFromProvider(provider); c != nil || !errors.Is(err, errCredentialUnavailable) {
			t.Fatalf("selected SDK provider silently fell back: credential=%v error=%v", c != nil, err)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("SDK cached failed credentials: calls=%d", calls.Load())
	}
}

func TestSDKDefaultChainHTTPTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("exercises the SDK's 15-second default HTTP budget")
	}
	isolateCredentialChain(t)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(25 * time.Second):
			http.Error(w, "test deadline", http.StatusGatewayTimeout)
		}
	}))
	defer endpoint.Close()
	t.Setenv("ALIBABA_CLOUD_CREDENTIALS_URI", endpoint.URL)
	provider, err := NewCredentialProvider()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	c, err := CredentialFromProvider(provider)
	elapsed := time.Since(start)
	if c != nil || !errors.Is(err, errCredentialUnavailable) || elapsed < 14*time.Second || elapsed > 23*time.Second {
		t.Fatalf("SDK HTTP budget: elapsed=%s credential=%v error=%v", elapsed, c != nil, err)
	}
}

func TestCredentialDiagnosticsPreserveOnlySafeDetails(t *testing.T) {
	known := &Credential{AccessKeyID: "synthetic-source-ak", AccessKeySecret: "synthetic-source-sk", SecurityToken: "synthetic-source-sts"}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"timeout", &url.Error{Op: "Post", URL: "https://sts/?Signature=synthetic-signature", Err: context.DeadlineExceeded}, "credential_error=timeout"},
		{"dns", &net.DNSError{Err: "synthetic-private-error", Name: "synthetic-private-host", IsNotFound: true}, "credential_error=dns"},
		{"connection", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, "credential_error=connection_refused"},
		{"TLS", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, "credential_error=tls_verification"},
		{"permission", &os.PathError{Op: "open", Path: "synthetic-private-path", Err: os.ErrPermission}, "credential_error=local_permission"},
		{"expiry", &time.ParseError{Value: "synthetic-private-expiry"}, "credential_error=invalid_expiration"},
		{"generic SDK", errors.New("failed to parse profile: {\"secret\":\"synthetic-private-profile\"}"), "credential_error=provider_error"},
		{"STS denial", errors.New(`refresh session token failed: {"Code":"NoPermission","RequestId":"11111111-2222-3333-4444-555555555555","Message":"synthetic-private-message https://sts/?Signature=synthetic-signature"}`), `sts_code="NoPermission" sts_request_id="11111111-2222-3333-4444-555555555555"`},
		{"untrusted STS code", errors.New(`refresh session token failed: {"Code":"synthetic-private-code","RequestId":"11111111-2222-3333-4444-555555555555"}`), `sts_code="UpstreamError"`},
		{"secret request ID", errors.New(`refresh session token failed: {"Code":"NoPermission","RequestId":"synthetic-source-sk"}`), `sts_request_id=""`},
		{"body secret request ID", errors.New(`refresh session token failed: {"Code":"NoPermission","RequestId":"11111111-2222-3333-4444-555555555555","AccessKeySecret":"11111111-2222-3333-4444-555555555555"}`), `sts_request_id=""`},
		{"nested secret request ID", errors.New(`refresh session token failed: {"Code":"NoPermission","RequestId":"11111111-2222-3333-4444-555555555555","Credentials":{"AccessKeySecret":"11111111-2222-3333-4444-555555555555"}}`), `sts_request_id=""`},
		{"secret array request ID", errors.New(`refresh session token failed: {"Code":"NoPermission","RequestId":"11111111-2222-3333-4444-555555555555","Credentials":[{"security_token":"11111111-2222-3333-4444-555555555555"}]}`), `sts_request_id=""`},
		{"duplicate secret field", errors.New(`refresh session token failed: {"Code":"NoPermission","RequestId":"11111111-2222-3333-4444-555555555555","AccessKeySecret":"11111111-2222-3333-4444-555555555555","AccessKeySecret":""}`), `sts_code="UpstreamError" sts_request_id=""`},
		{"arbitrary non-UUID ID", errors.New(`refresh session token failed: {"Code":"NoPermission","RequestId":"synthetic-unknown-secret"}`), `sts_request_id=""`},
		{"malformed STS body", errors.New(`refresh session token failed: {"Code":"synthetic-private-code"`), `sts_code="UpstreamError" sts_request_id=""`},
		{"oversized STS body", errors.New("refresh session token failed: " + strings.Repeat("synthetic-private", 1024)), `sts_code="UpstreamError" sts_request_id=""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CredentialFailure("sts_assume_role", tc.err, known)
			if !errors.Is(err, errCredentialUnavailable) || err.Error() != errCredentialUnavailable.Error() {
				t.Fatal("credential failure changed the safe public contract")
			}
			fields := CredentialDiagnosticFields(err)
			if !strings.Contains(fields, tc.want) || !strings.Contains(fields, "credential_stage=sts_assume_role") {
				t.Fatalf("missing diagnostic fields: %s", fields)
			}
			for _, value := range []string{"synthetic-private", "synthetic-signature", "synthetic-source", "synthetic-body-secret", "https://"} {
				if strings.Contains(fields, value) || strings.Contains(fmt.Sprintf("%+v", err), value) {
					t.Fatal("credential diagnostics retained secret-bearing error text")
				}
			}
			if CredentialDiagnosticFields(GatewayCredentialError(err)) != fields {
				t.Fatal("gateway wrapper lost credential diagnostics")
			}
		})
	}
	unknown := CredentialFailure("synthetic-private-stage", errors.New("synthetic-private-error"), nil)
	if !strings.Contains(CredentialDiagnosticFields(unknown), "credential_stage=credential_fetch") {
		t.Fatal("untrusted stage was retained")
	}
	if CredentialDiagnosticFields(errors.New("synthetic-private-error")) != "" {
		t.Fatal("raw error was reflected as diagnostics")
	}
}

func TestCredentialProviderKeepsFailureStage(t *testing.T) {
	isolateCredentialChain(t)
	cause := CredentialFailure("base_credential", context.DeadlineExceeded, nil)
	for _, wrapped := range []error{cause, fmt.Errorf("synthetic-private-wrapper: %w", cause), errors.Join(cause, errors.New("synthetic-private-joined-error"))} {
		provider := &lockedCredentialProvider{Credential: &changingCredentialProvider{err: wrapped}}
		_, err := CredentialFromProvider(provider)
		if !strings.Contains(CredentialDiagnosticFields(err), "credential_stage=base_credential") {
			t.Fatal("nested SDK wrapper lost the failure stage")
		}
		if strings.Contains(fmt.Sprintf("%+v", err), "synthetic-private") {
			t.Fatal("raw error wrapper or sibling was retained")
		}
	}
	for _, provider := range []credential.Credential{nil, &changingCredentialProvider{model: credentialTestModel("", "", "")}} {
		_, err := CredentialFromProvider(provider)
		if !strings.Contains(CredentialDiagnosticFields(err), "credential_error=invalid_model") {
			t.Fatal("invalid model diagnostic missing")
		}
	}
}

func TestRequestLogIDRejectsUntrustedValues(t *testing.T) {
	ctx, ids := WithRequestIDs(context.Background())
	for _, value := range []string{"", "private-id", "2566d55e\nFORGED", "https://secret", "2566d55e"} {
		ids.SetLogID(value)
		want := "-"
		if value == "2566d55e" {
			want = value
		}
		if got := RequestLogID(ctx); got != want {
			t.Fatalf("log ID: got %q want %q", got, want)
		}
	}
}

func TestCredentialProviderConcurrentReads(t *testing.T) {
	isolateCredentialChain(t)
	fake := &changingCredentialProvider{model: credentialTestModel("ak", "sk", "token")}
	provider := &lockedCredentialProvider{Credential: fake}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := CredentialFromProvider(provider); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if fake.calls != 20 {
		t.Fatalf("got %d reads", fake.calls)
	}
}
