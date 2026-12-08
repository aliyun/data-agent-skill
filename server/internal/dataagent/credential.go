package dataagent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	credential "github.com/aliyun/credentials-go/credentials"
)

var errCredentialUnavailable = errors.New("Alibaba Cloud credential provider unavailable")

type credentialFailure struct {
	stage, reason, code, requestID string
}

func (e *credentialFailure) Error() string { return errCredentialUnavailable.Error() }
func (e *credentialFailure) Unwrap() error { return errCredentialUnavailable }

// Keep only bounded diagnostics, never the SDK error or its secret-bearing cause.
func CredentialFailure(stage string, err error, known *Credential) error {
	var previous *credentialFailure
	failure := &credentialFailure{reason: "provider_error"}
	if errors.As(err, &previous) {
		*failure = *previous
	} else if err != nil {
		var dns *net.DNSError
		var transport net.Error
		var certificate *tls.CertificateVerificationError
		var unknownAuthority x509.UnknownAuthorityError
		var hostname x509.HostnameError
		var parseTime *time.ParseError
		switch {
		case errors.Is(err, context.Canceled):
			failure.reason = "canceled"
		case errors.Is(err, context.DeadlineExceeded):
			failure.reason = "timeout"
		case errors.As(err, &dns):
			failure.reason = "dns"
			if dns.Timeout() {
				failure.reason = "timeout"
			}
		case errors.As(err, &certificate), errors.As(err, &unknownAuthority), errors.As(err, &hostname):
			failure.reason = "tls_verification"
		case errors.Is(err, syscall.ECONNREFUSED):
			failure.reason = "connection_refused"
		case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
			failure.reason = "local_permission"
		case errors.As(err, &transport):
			failure.reason = "network"
			if transport.Timeout() {
				failure.reason = "timeout"
			}
		case errors.As(err, &parseTime):
			failure.reason = "invalid_expiration"
		default:
			body, ok := strings.CutPrefix(err.Error(), "refresh session token failed: ")
			if ok {
				failure.reason = "sts_api_error"
				failure.code = "UpstreamError"
				if fields, secrets, ok := credentialErrorPayload(body); ok {
					code, _ := fields["Code"].(string)
					id, _ := fields["RequestId"].(string)
					switch code {
					case "NoPermission", "Forbidden", "Forbidden.RAM", "AccessDenied", "InvalidAccessKeyId", "InvalidAccessKeyId.NotFound", "InvalidSecurityToken", "InvalidSecurityToken.Expired", "SignatureDoesNotMatch", "InvalidParameter", "InvalidParameter.RoleArn", "InvalidParameter.RoleSessionName", "InvalidParameter.DurationSeconds", "MissingParameter", "Throttling", "InternalError", "ServiceUnavailable":
						failure.code = code
					}
					if len(id) == 36 && id[8] == '-' && id[13] == '-' && id[18] == '-' && id[23] == '-' {
						if decoded, err := hex.DecodeString(strings.ReplaceAll(id, "-", "")); err == nil && len(decoded) == 16 {
							failure.requestID = gatewaySafeRequestID(id, known)
						}
					}
					for _, secret := range secrets {
						if secret != "" && strings.Contains(failure.requestID, secret) {
							failure.requestID = ""
						}
					}
				}
			}
		}
	}
	switch stage {
	case "provider_init", "credential_fetch", "base_credential", "sts_provider_init", "sts_assume_role":
		failure.stage = stage
	default:
		failure.stage = "credential_fetch"
	}
	failure.requestID = gatewaySafeRequestID(failure.requestID, known)
	return failure
}

func credentialErrorPayload(body string) (map[string]any, []string, bool) {
	if len(body) > 8192 {
		return nil, nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	var secrets []string
	var parse func(int, bool) (any, error)
	parse = func(depth int, secretField bool) (any, error) {
		if depth > 16 {
			return nil, errors.New("credential diagnostic nesting limit")
		}
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		delimiter, compound := token.(json.Delim)
		if !compound {
			if value, ok := token.(string); ok && secretField {
				secrets = append(secrets, value)
			}
			return token, nil
		}
		switch delimiter {
		case '{':
			fields := map[string]any{}
			for decoder.More() {
				keyToken, err := decoder.Token()
				key, ok := keyToken.(string)
				if err != nil || !ok {
					return nil, errors.New("invalid credential diagnostic key")
				}
				if _, exists := fields[key]; exists {
					return nil, errors.New("duplicate credential diagnostic key")
				}
				sensitive := secretField
				switch strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "_", ""), "-", "")) {
				case "accesskeyid", "accesskeysecret", "securitytoken", "signature", "token", "secret", "password", "apikey", "authorization", "jwt", "credentials":
					sensitive = true
				}
				value, err := parse(depth+1, sensitive)
				if err != nil {
					return nil, err
				}
				fields[key] = value
			}
			closing, err := decoder.Token()
			if err != nil || closing != json.Delim('}') {
				return nil, errors.New("invalid credential diagnostic object")
			}
			return fields, nil
		case '[':
			for decoder.More() {
				if _, err := parse(depth+1, secretField); err != nil {
					return nil, err
				}
			}
			closing, err := decoder.Token()
			if err != nil || closing != json.Delim(']') {
				return nil, errors.New("invalid credential diagnostic array")
			}
			return nil, nil
		default:
			return nil, errors.New("invalid credential diagnostic delimiter")
		}
	}
	value, err := parse(0, false)
	if err != nil {
		return nil, nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, nil, false
	}
	fields, ok := value.(map[string]any)
	return fields, secrets, ok
}

func CredentialDiagnosticFields(err error) string {
	var failure *credentialFailure
	if !errors.As(err, &failure) {
		return ""
	}
	message := "Credential provider could not return usable credentials."
	switch failure.reason {
	case "dns":
		message = "Credential endpoint DNS lookup failed."
	case "timeout":
		message = "Credential request timed out."
	case "network":
		message = "Credential endpoint connection failed."
	case "connection_refused":
		message = "Credential endpoint refused the connection."
	case "tls_verification":
		message = "Credential endpoint TLS verification failed."
	case "sts_api_error":
		message = "STS rejected the AssumeRole request."
	case "invalid_expiration":
		message = "Credential response has an invalid expiration."
	case "invalid_model":
		message = "Credential provider returned an empty or incomplete credential model."
	case "sdk_debug_disabled":
		message = "Unsafe credential SDK debug logging is enabled."
	case "local_permission":
		message = "Credential provider encountered a local permission error."
	case "canceled":
		message = "Credential request was canceled."
	}
	return fmt.Sprintf(" credential_stage=%s credential_error=%s error_message=%q sts_code=%q sts_request_id=%q", failure.stage, failure.reason, message, failure.code, failure.requestID)
}

func GatewayCredentialError(err error) *GatewayError {
	failure := gatewayError(gatewayCredential, "", false)
	var diagnostic *credentialFailure
	if errors.As(err, &diagnostic) {
		failure.cause = diagnostic
	}
	return failure
}

// The SDK captures DEBUG at startup and can print secret-bearing headers to stdout.
var credentialDebugAtStartup = credentialDebugEnabled()

func credentialDebugEnabled() bool {
	for _, flag := range strings.Split(os.Getenv("DEBUG"), ",") {
		if flag == "credential" {
			return true
		}
	}
	return false
}

// Retain the SDK chain for renewal; its HTTP budgets are separate from the gateway budget.
func NewCredentialProvider() (credential.Credential, error) {
	if credentialDebugAtStartup || credentialDebugEnabled() {
		return nil, errors.New("credential SDK debug logging must be disabled")
	}
	if err := useDefaultCLIProfile(); err != nil {
		return nil, CredentialFailure("provider_init", err, nil)
	}
	provider, err := credential.NewCredential(nil)
	if err != nil {
		return nil, CredentialFailure("provider_init", err, nil)
	}
	if provider == nil {
		return nil, &credentialFailure{stage: "provider_init", reason: "invalid_model"}
	}
	return &lockedCredentialProvider{Credential: provider}, nil
}

func useDefaultCLIProfile() error {
	if os.Getenv("ALIBABA_CLOUD_PROFILE") != "" || strings.EqualFold(os.Getenv("ALIBABA_CLOUD_CLI_PROFILE_DISABLED"), "true") {
		return nil
	}
	path := os.Getenv("ALIBABA_CLOUD_CONFIG_FILE")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		path = filepath.Join(home, ".aliyun", "config.json")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	var selection struct {
		Current  string `json:"current"`
		Profiles []struct {
			Name string `json:"name"`
		} `json:"profiles"`
	}
	if err := json.NewDecoder(io.LimitReader(file, 4*1024*1024)).Decode(&selection); err != nil || selection.Current != "" {
		return nil
	}
	for _, profile := range selection.Profiles {
		if profile.Name == "default" {
			// The SDK leaves an omitted current profile unset; legacy selection uses default.
			return os.Setenv("ALIBABA_CLOUD_PROFILE", "default")
		}
	}
	return nil
}

// Runtime callers must retain NewCredentialProvider instead of this snapshot.
func LoadCredential() (*Credential, error) {
	provider, err := NewCredentialProvider()
	if err != nil {
		return nil, err
	}
	return CredentialFromProvider(provider)
}

// SDK errors can contain profile secrets or signed URLs, so expose only generic failures.
func CredentialFromProvider(provider credential.Credential) (*Credential, error) {
	model, err := credentialModel(provider)
	if err != nil {
		return nil, err
	}
	return &Credential{
		AccessKeyID:     derefStr(model.AccessKeyId),
		AccessKeySecret: derefStr(model.AccessKeySecret),
		SecurityToken:   derefStr(model.SecurityToken),
	}, nil
}

func credentialModel(provider credential.Credential) (*credential.CredentialModel, error) {
	if credentialDebugAtStartup || credentialDebugEnabled() {
		return nil, &credentialFailure{stage: "credential_fetch", reason: "sdk_debug_disabled"}
	}
	if provider == nil {
		return nil, &credentialFailure{stage: "credential_fetch", reason: "invalid_model"}
	}
	model, err := provider.GetCredential()
	if err != nil {
		var diagnostic *credentialFailure
		if errors.As(err, &diagnostic) {
			return nil, diagnostic
		}
		return nil, CredentialFailure("credential_fetch", err, nil)
	}
	if model == nil || strings.TrimSpace(derefStr(model.AccessKeyId)) == "" ||
		strings.TrimSpace(derefStr(model.AccessKeySecret)) == "" {
		return nil, &credentialFailure{stage: "credential_fetch", reason: "invalid_model"}
	}
	return model, nil
}

// The SDK mutates its provider cache, so serialize shared reads across tenants.
type lockedCredentialProvider struct {
	credential.Credential
	mu sync.Mutex
}

func (p *lockedCredentialProvider) GetCredential() (*credential.CredentialModel, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return credentialModel(p.Credential)
}

func (p *lockedCredentialProvider) GetAccessKeyId() (*string, error) {
	m, err := p.GetCredential()
	if err != nil {
		return nil, err
	}
	return m.AccessKeyId, nil
}
func (p *lockedCredentialProvider) GetAccessKeySecret() (*string, error) {
	m, err := p.GetCredential()
	if err != nil {
		return nil, err
	}
	return m.AccessKeySecret, nil
}
func (p *lockedCredentialProvider) GetSecurityToken() (*string, error) {
	m, err := p.GetCredential()
	if err != nil {
		return nil, err
	}
	return m.SecurityToken, nil
}

// derefStr safely dereferences a *string, returning "" for nil.
func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
