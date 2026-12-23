package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	mcpclient "github.com/mark3labs/mcp-go/client"
	mcptransport "github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	installationTAGToken      = "synthetic-installation-tag-token"
	installationTAGOtherToken = "synthetic-installation-tag-other-token"
	installationTAGAudience   = "https://mcp.installation.invalid/mcp"
	installationTAGSubject    = "wimse://ai.feishu.cn/tenant/installation-tenant/agent/installation-agent"
	installationTAGJWKSPath   = "/tag/jwks"
	installationNotification  = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	installationToolsList     = `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`
	installationSalesToken    = "synthetic-installation-sales-token"
	installationPortalToken   = "synthetic-installation-portal-token"
	installationJWTSecret     = "synthetic-installation-jwt-signing-secret"
	installationLegacyToken   = "synthetic-installation-legacy-token"
	installationBaseAK        = "synthetic-installation-base-ak"
	installationBaseSK        = "synthetic-installation-base-sk"
	installationBaseSTS       = "synthetic-installation-base-sts"
	installationRoleAK        = "synthetic-installation-role-ak"
	installationRoleSK        = "synthetic-installation-role-sk"
	installationRoleSTS       = "synthetic-installation-role-sts"
	installationRole          = "acs:ram::123456789012:role/installation-shared"
	installationWorkspace     = "installation-root-workspace"
	installationConclusion    = "installation fixture analysis completed"
	installationInitialize    = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"installation-e2e","version":"1"}}}`
	installationToolCall      = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"data_agent_list_workspaces","arguments":{}}}`
)

// Only this test subprocess trusts the fixture CA and blocks non-fixture egress.
func TestInstallationE2ESubprocess(t *testing.T) {
	if os.Getenv("MCP_INSTALLATION_E2E_HELPER") != "1" {
		return
	}
	ca, err := os.ReadFile(os.Getenv("MCP_INSTALLATION_E2E_CA"))
	if err != nil {
		t.Fatal(err)
	}
	transport, err := installationFixtureTransport(os.Getenv("MCP_INSTALLATION_E2E_ENDPOINT"), ca)
	if err != nil {
		t.Fatal(err)
	}
	http.DefaultTransport = transport
	main()
	transport.CloseIdleConnections()
	os.Exit(0) // Do not contaminate stdio JSON-RPC with the test runner's PASS line.
}

func installationFixtureTransport(address string, ca []byte) (*http.Transport, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return nil, fmt.Errorf("fixture endpoint must be a literal loopback host:port")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("invalid fixture CA")
	}
	return &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		// SDK timeout setup can replace DialContext, so Proxy must also reject non-fixture traffic.
		Proxy: func(r *http.Request) (*url.URL, error) {
			if r.URL.Scheme != "https" || r.URL.Host != address || (r.URL.EscapedPath() != "" && r.URL.EscapedPath() != "/" && r.URL.EscapedPath() != installationTAGJWKSPath) {
				return nil, fmt.Errorf("installation fixture blocked outbound request")
			}
			return nil, nil
		},
		DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
			if target != address || (network != "tcp" && network != "tcp4" && network != "tcp6") {
				return nil, fmt.Errorf("installation fixture blocked outbound dial")
			}
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, target)
		},
		TLSHandshakeTimeout:   2 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	}, nil
}

type installationRecord struct {
	Action                       string
	Params                       url.Values
	Authorization, SecurityToken string
}

type installationFixture struct {
	server       *httptest.Server
	mu           sync.Mutex
	records      []installationRecord
	nextSession  int
	local        bool
	jwks         []byte
	jwksRequests int
}

func newInstallationFixture(t *testing.T, local bool) *installationFixture {
	t.Helper()
	f := &installationFixture{local: local}
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == installationTAGJWKSPath {
			if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Tag-Identity-Token") != "" || r.Header.Get("x-acs-security-token") != "" {
				t.Error("JWKS request used unexpected method/query or leaked inbound/cloud credentials")
			}
			f.mu.Lock()
			f.jwksRequests++
			body := append([]byte(nil), f.jwks...)
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
		if r.URL.Path != "/" {
			t.Error("unexpected fixture upstream path")
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Error("fixture cannot decode upstream form")
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		action := r.Form.Get("Action")
		f.mu.Lock()
		f.records = append(f.records, installationRecord{action, r.Form, r.Header.Get("Authorization"), r.Header.Get("x-acs-security-token")})
		if action == "CreateDataAgentSession" {
			f.nextSession++
		}
		sid := fmt.Sprintf("installation-session-%d", f.nextSession)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-acs-request-id", "installation-fixture-request")
		respond := func(data any) { _ = json.NewEncoder(w).Encode(data) }
		if action == "AssumeRole" {
			if local || r.Form.Get("RoleArn") != installationRole || r.Form.Get("AccessKeyId") != installationBaseAK || r.Form.Get("SecurityToken") != installationBaseSTS || r.Form.Get("Signature") == "" {
				t.Error("SDK AssumeRole used unexpected role, base credentials or missing signature")
			}
			respond(map[string]any{"Credentials": map[string]string{
				"AccessKeyId": installationRoleAK, "AccessKeySecret": installationRoleSK, "SecurityToken": installationRoleSTS,
				"Expiration": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			}})
			return
		}
		ak, token := installationRoleAK, installationRoleSTS
		if local {
			ak, token = installationBaseAK, installationBaseSTS
		}
		if !strings.Contains(r.Header.Get("Authorization"), "Credential="+ak) || !strings.Contains(r.Header.Get("Authorization"), "Signature=") || r.Header.Get("x-acs-security-token") != token {
			t.Error("Data Agent request did not use expected signed SDK credentials")
		}
		if r.URL.Query().Get("Action") != action || r.Form.Get("DmsUnit") != "cn-hangzhou" {
			t.Error("Data Agent request lost action or configured dms_unit")
		}
		switch action {
		case "ListDataAgentWorkspace":
			respond(map[string]any{"Data": map[string]any{"Total": 1, "Content": []map[string]string{{"WorkspaceId": installationWorkspace, "WorkspaceName": "Installation fixture", "Type": "MY"}}}})
		case "CreateDataAgentSession":
			respond(map[string]any{"Data": map[string]string{"SessionId": sid, "AgentId": "installation-backend-agent"}})
		case "DescribeDataAgentSession":
			respond(map[string]any{"Data": map[string]string{"SessionStatus": "RUNNING", "AgentStatus": "running", "AgentId": "installation-backend-agent"}})
		case "SendChatMessage":
			respond(map[string]any{"Success": true})
		case "GetChatContent":
			w.Header().Set("Content-Type", "text/event-stream")
			// Only chat_finish makes the watcher terminal; SSE_FINISH just ends transport.
			for _, event := range []struct {
				kind string
				data map[string]any
			}{
				{"chat_start", map[string]any{"checkpoint": 1}},
				{"content_start", map[string]any{"checkpoint": 2, "category": "task_finish"}},
				{"data", map[string]any{"checkpoint": 3, "category": "task_finish", "content": installationConclusion, "content_type": "str"}},
				{"content_finish", map[string]any{"checkpoint": 4, "category": "task_finish"}},
				{"chat_finish", map[string]any{"checkpoint": 5, "category": "chat"}},
				{"SSE_FINISH", map[string]any{"checkpoint": 6}},
			} {
				encoded, _ := json.Marshal(event.data)
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.kind, encoded)
			}
		default:
			t.Errorf("unexpected upstream action %q", action)
			http.Error(w, "unexpected action", http.StatusBadRequest)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *installationFixture) snapshot() []installationRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]installationRecord(nil), f.records...)
}

// Read documentation fixtures directly so installation examples cannot silently drift.
func installationExamples(t *testing.T) (string, string, string) {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "alibabacloud-data-agent-mcp-skill", "references", "INSTALLATION.md"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(data), "```yaml\n")
	if len(parts) != 4 {
		t.Fatalf("INSTALLATION must contain exactly the three reviewed YAML examples, got %d", len(parts)-1)
	}
	var examples []string
	for _, part := range parts[1:] {
		end := strings.Index(part, "```")
		if end < 0 {
			t.Fatal("unterminated installation YAML")
		}
		examples = append(examples, part[:end])
	}
	if !strings.Contains(examples[0], "aily_sales:") || !strings.Contains(examples[0], "portal_finance:") || !strings.Contains(examples[1], "  default:") {
		t.Fatal("installation identity examples changed; review E2E expectations")
	}
	for _, required := range []string{"    feishu_tag:", "auth_token_env: FEISHU_MCP_TOKEN", "token_format: bearer", "token: Authorization", "enabled: true", "provider: feishu_tag", "header: X-Tag-Identity-Token", "token_format: raw", "jwks_url: \"<jwks-url-from-feishu-admin>\"", "audience: \"<registered-public-mcp-url-with-path>\"", "allowed_subjects:", "wimse://ai.feishu.cn/tenant/<tenant-id>/agent/<agent-id>", "session_name_claim: user_id"} {
		if !strings.Contains(examples[2], required) {
			t.Fatalf("TAG installation example changed (%s); review E2E expectations", required)
		}
	}
	return examples[0], examples[1], examples[2]
}

type installationBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *installationBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *installationBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

type installationProcess struct {
	ctx                         context.Context
	cmd                         *exec.Cmd
	done                        chan struct{}
	err                         error
	stdin                       io.WriteCloser
	stdout                      io.ReadCloser
	stderr, remoteOutput        installationBuffer
	dir, address, baseURL, kind string
	rootMode, rootAgent         string
	http                        *http.Client
	secrets                     []string
}

func installationWrite(t *testing.T, path, text string) {
	t.Helper()
	if !filepath.IsAbs(path) {
		t.Fatal("fixture paths must be absolute")
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func startInstallationProcess(t *testing.T, f *installationFixture, kind, example string, legacy bool) *installationProcess {
	t.Helper()
	return startInstallationProcessIn(t, f, kind, example, legacy, t.TempDir(), "environment")
}

func startInstallationProcessIn(t *testing.T, f *installationFixture, kind, example string, legacy bool, dir, source string) *installationProcess {
	t.Helper()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	endpoint := strings.TrimPrefix(f.server.URL, "https://")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.server.Certificate().Raw})
	installationWrite(t, filepath.Join(dir, "fixture-ca.pem"), string(ca))
	body := strings.NewReplacer(
		"<workspace-id>", installationWorkspace, "<account-id>", "123456789012", "<default-role>", "installation-shared",
		"<jwks-url-from-feishu-admin>", f.server.URL+installationTAGJWKSPath,
		"<registered-public-mcp-url-with-path>", installationTAGAudience,
		"<tenant-id>", "installation-tenant", "<agent-id>", "installation-agent",
	).Replace(example)
	body += fmt.Sprintf("\ndms_unit: cn-hangzhou\ndata_agent_endpoint: %q\ndms_enterprise_endpoint: %q\nsts:\n  endpoint: %q\n", endpoint, endpoint, endpoint)
	installationWrite(t, filepath.Join(dir, "installation.yaml"), body)
	env := "SALES_MCP_TOKEN=" + installationSalesToken + "\nFINANCE_MCP_TOKEN=" + installationPortalToken + "\nSALES_JWT_SECRET=" + installationJWTSecret + "\n"
	if strings.Contains(example, "provider: feishu_tag") {
		env += "FEISHU_MCP_TOKEN=" + installationTAGToken + "\nFEISHU_SECOND_MCP_TOKEN=" + installationTAGOtherToken + "\n"
	}
	if legacy {
		env = "IDENTITY_AUTH_TOKEN=" + installationLegacyToken + "\n"
	}
	if kind == "stdio" {
		env = "# Local SDK credentials are supplied by the isolated process environment.\n"
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	t.Cleanup(cancel)
	p := &installationProcess{ctx: ctx, dir: dir, kind: kind, rootMode: "auto", done: make(chan struct{}), secrets: []string{
		installationSalesToken, installationPortalToken, installationJWTSecret, installationLegacyToken, installationTAGToken, installationTAGOtherToken,
		installationBaseAK, installationBaseSK, installationBaseSTS, installationRoleAK, installationRoleSK, installationRoleSTS,
	}}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestInstallationE2ESubprocess$")
	p.cmd = cmd
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	// Do not inherit secrets or the empty audit prefix forbidden in multi-agent mode.
	cmd.Env = []string{
		"HOME=" + dir, "TMPDIR=" + dir,
		"MCP_INSTALLATION_E2E_HELPER=1", "MCP_INSTALLATION_E2E_CA=" + filepath.Join(dir, "fixture-ca.pem"), "MCP_INSTALLATION_E2E_ENDPOINT=" + endpoint,
		"MCP_TRANSPORT=" + kind, "DATA_AGENT_CONFIG=" + filepath.Join(dir, "installation.yaml"), "DATA_AGENT_ENV_FILE=" + filepath.Join(dir, "installation.env"),
		"DATA_AGENT_SESSIONS_DIR=" + filepath.Join(dir, "sessions"), "DATA_AGENT_LOG=1", "DATA_AGENT_LOG_FILE=" + filepath.Join(dir, "server.log"), "DATA_AGENT_LOG_REQUESTS=basic",
		"ALIBABA_CLOUD_ECS_METADATA_DISABLED=true", "ALIBABA_CLOUD_ECS_METADATA=", "ALIBABA_CLOUD_CREDENTIALS_URI=",
		"ALIBABA_CLOUD_ROLE_ARN=", "ALIBABA_CLOUD_OIDC_PROVIDER_ARN=", "ALIBABA_CLOUD_OIDC_TOKEN_FILE=",
		"ALIBABA_CLOUD_CONFIG_FILE=", "ALIBABA_CLOUD_PROFILE=", "ALIBABA_CLOUD_CREDENTIALS_FILE=" + filepath.Join(dir, "missing-credentials"),
	}
	baseEnv := "ALIBABA_CLOUD_ACCESS_KEY_ID=" + installationBaseAK + "\nALIBABA_CLOUD_ACCESS_KEY_SECRET=" + installationBaseSK + "\nALIBABA_CLOUD_SECURITY_TOKEN=" + installationBaseSTS + "\n"
	cliDisabled := "true"
	switch source {
	case "environment":
		cmd.Env = append(cmd.Env, "ALIBABA_CLOUD_ACCESS_KEY_ID="+installationBaseAK, "ALIBABA_CLOUD_ACCESS_KEY_SECRET="+installationBaseSK, "ALIBABA_CLOUD_SECURITY_TOKEN="+installationBaseSTS)
	case "missing-explicit-env":
		installationWrite(t, filepath.Join(dir, ".env"), env+baseEnv)
	case "split-dotenv-empty-env":
		installationWrite(t, filepath.Join(dir, ".env"), baseEnv)
		cmd.Env = append(cmd.Env, "ALIBABA_CLOUD_ACCESS_KEY_ID=", "ALIBABA_CLOUD_ACCESS_KEY_SECRET=", "ALIBABA_CLOUD_SECURITY_TOKEN=")
	case "cli-current-sts", "cli-default-sts":
		cliDisabled = "false"
		profileName := "installation"
		if source == "cli-default-sts" {
			profileName = "default"
		}
		configuration := map[string]any{"profiles": []map[string]string{{
			"name": profileName, "mode": "StsToken", "access_key_id": installationBaseAK,
			"access_key_secret": installationBaseSK, "sts_token": installationBaseSTS,
		}}}
		if source == "cli-current-sts" {
			configuration["current"] = profileName
		}
		data, err := json.Marshal(configuration)
		if err != nil {
			t.Fatal("cannot encode synthetic CLI profile")
		}
		cliDir := filepath.Join(dir, ".aliyun")
		if err := os.Mkdir(cliDir, 0700); err != nil {
			t.Fatal(err)
		}
		installationWrite(t, filepath.Join(cliDir, "config.json"), string(data))
	default:
		t.Fatal("unknown installation credential source")
	}
	if source != "missing-explicit-env" {
		installationWrite(t, filepath.Join(dir, "installation.env"), env)
	}
	cmd.Env = append(cmd.Env, "ALIBABA_CLOUD_CLI_PROFILE_DISABLED="+cliDisabled)
	cmd.Stderr = &p.stderr
	if kind == "stdio" {
		p.stdin, err = cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		p.stdout, err = cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
	} else {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p.address = listener.Addr().String()
		_, port, _ := net.SplitHostPort(p.address)
		_ = listener.Close() // main must do the real bind; startup failure is explicit.
		cmd.Env = append(cmd.Env, "MCP_PORT="+port)
		p.baseURL = "http://" + p.address
		cmd.Stdout = &p.remoteOutput
		tr := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != p.address {
				return nil, fmt.Errorf("MCP fixture blocked nonlocal client dial")
			}
			return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, address)
		}}
		p.http = &http.Client{Transport: tr, Timeout: 8 * time.Second}
		t.Cleanup(tr.CloseIdleConnections)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if kind != "stdio" {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case <-p.done:
		case <-time.After(6 * time.Second):
			_ = cmd.Process.Kill()
			<-p.done
			t.Error("installation main did not shut down within six seconds")
		}
		if p.err != nil {
			t.Errorf("installation subprocess exit: %v; stderr=%s", p.err, p.stderr.String())
		}
		logs, err := os.ReadFile(filepath.Join(dir, "server.log"))
		if err != nil {
			t.Errorf("read server logs: %v", err)
		}
		allLogs := string(logs) + p.stderr.String() + p.remoteOutput.String()
		for _, secret := range p.secrets {
			if strings.Contains(allLogs, secret) {
				t.Error("installation logs exposed synthetic credential")
			}
		}
		if !strings.Contains(string(logs), "data_agent_list_workspaces") && !t.Failed() {
			t.Error("request logging was not exercised")
		}
		if p.remoteOutput.String() != "" {
			t.Error("remote main unexpectedly wrote to stdout")
		}
	})
	if kind != "stdio" {
		deadline := time.NewTimer(8 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			conn, err := net.DialTimeout("tcp", p.address, 100*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				break
			}
			select {
			case <-p.done:
				t.Fatalf("main exited before binding: %v; stderr=%s", p.err, p.stderr.String())
			case <-deadline.C:
				t.Fatal("main did not bind the chosen port within eight seconds")
			case <-ticker.C:
			}
		}
	}
	return p
}

type installationWireRecord struct {
	method, path, rpc string
	status            int
	dualToken         bool
}

// mcp-go v0.32 Close omits credentials, so the transport must attach them even to DELETE.
type installationProtocol struct {
	client     *mcpclient.Client
	base       http.RoundTripper
	headers    http.Header
	mu         sync.Mutex
	path, id   string
	deleteDone chan struct{}
	deleteOnce sync.Once
	wire       []installationWireRecord
}

func (p *installationProtocol) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	p.mu.Lock()
	for key, values := range p.headers {
		r.Header[key] = append([]string(nil), values...)
	}
	p.mu.Unlock()
	wire := installationWireRecord{method: r.Method, path: r.URL.Path, dualToken: r.Header.Get("Authorization") != "" && r.Header.Get("X-Tag-Identity-Token") != ""}
	if r.GetBody != nil {
		body, bodyErr := r.GetBody()
		if bodyErr == nil {
			var message struct{ Method string }
			_ = json.NewDecoder(body).Decode(&message)
			wire.rpc = message.Method
			_ = body.Close()
		}
	}
	response, err := p.base.RoundTrip(r)
	p.mu.Lock()
	if response != nil {
		wire.status = response.StatusCode
	}
	p.wire = append(p.wire, wire)
	if r.URL.Path == "/message" {
		p.path = r.URL.RequestURI()
		p.id = r.URL.Query().Get("sessionId")
	}
	if response != nil && response.Header.Get("Mcp-Session-Id") != "" {
		p.id = response.Header.Get("Mcp-Session-Id")
	}
	p.mu.Unlock()
	if r.Method == "DELETE" {
		p.deleteOnce.Do(func() { close(p.deleteDone) })
	}
	return response, err
}
func (p *installationProtocol) route() (string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.path, p.id
}

func installationConnect(t *testing.T, p *installationProcess, headers http.Header) *installationProtocol {
	t.Helper()
	protocol := &installationProtocol{headers: headers.Clone(), path: "/mcp", deleteDone: make(chan struct{})}
	var err error
	if p.kind == "stdio" {
		protocol.client = mcpclient.NewClient(mcptransport.NewIO(p.stdout, p.stdin, io.NopCloser(strings.NewReader(""))))
	} else {
		protocol.base = p.http.Transport
		client := &http.Client{Transport: protocol} // no total timeout on SSE's lifetime
		if p.kind == "sse" {
			protocol.client, err = mcpclient.NewSSEMCPClient(p.baseURL+"/sse", mcpclient.WithHTTPClient(client))
		} else {
			protocol.client, err = mcpclient.NewStreamableHttpClient(p.baseURL+"/mcp", mcptransport.WithHTTPBasicClient(client))
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, id := protocol.route()
		if err := protocol.client.Close(); err != nil {
			t.Errorf("MCP client close: %v", err)
		}
		if p.kind == "streamable-http" && id != "" {
			select {
			case <-protocol.deleteDone:
			case <-time.After(6 * time.Second):
				t.Error("MCP DELETE cleanup timed out")
			}
		}
	})
	if err := protocol.client.Start(p.ctx); err != nil {
		t.Fatalf("MCP start: %v", err)
	}
	var initialize mcp.InitializeRequest
	initialize.Params.ProtocolVersion = "2024-11-05"
	initialize.Params.ClientInfo = mcp.Implementation{Name: "installation-e2e", Version: "1"}
	if _, err := protocol.client.Initialize(p.ctx, initialize); err != nil {
		t.Fatalf("MCP initialize: %v", err)
	}
	tools, err := protocol.client.ListTools(p.ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(tools.Tools) != 19 {
		t.Fatalf("installation promises 19 tools, got %d", len(tools.Tools))
	}
	if p.kind != "stdio" {
		_, id := protocol.route()
		if id == "" {
			t.Fatal("MCP initialize did not create a protocol session")
		}
	}
	return protocol
}

func installationCall(t *testing.T, p *installationProcess, client *installationProtocol, name string, args map[string]any, wantError bool) json.RawMessage {
	t.Helper()
	var request mcp.CallToolRequest
	request.Params.Name, request.Params.Arguments = name, args
	result, err := client.client.CallTool(p.ctx, request)
	if err != nil {
		t.Fatalf("%s protocol error: %v", name, err)
	}
	if result == nil || result.IsError != wantError || len(result.Content) == 0 {
		t.Fatalf("%s unexpected result: %+v", name, result)
	}
	text, ok := result.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("%s did not return text content", name)
	}
	return json.RawMessage(text.Text)
}

func installationReject(t *testing.T, p *installationProcess, f *installationFixture, headers http.Header, method, path, id, body string, status int) {
	t.Helper()
	before := len(f.snapshot())
	req, err := http.NewRequestWithContext(p.ctx, method, p.baseURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = headers.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if id != "" && p.kind == "streamable-http" {
		req.Header.Set("Mcp-Session-Id", id)
	}
	response, err := p.http.Do(req)
	if err != nil {
		t.Fatalf("denial probe %s %s: %v", method, path, err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != status {
		t.Fatalf("denial %s %s: got %d, want %d", method, path, response.StatusCode, status)
	}
	if len(f.snapshot()) != before {
		t.Fatal("rejected request reached STS/Data Agent fixture")
	}
}

func installationPreflight(t *testing.T, p *installationProcess, f *installationFixture, good http.Header, multi bool) {
	t.Helper()
	path, method, body := "/mcp", "POST", installationInitialize
	if p.kind == "sse" {
		path, method, body = "/sse", "GET", ""
	}
	cases := []struct {
		name    string
		headers http.Header
		status  int
	}{
		{"missing-token", nil, 401},
		{"wrong-token-header", http.Header{"X-Other-Token": {good.Get("x-aily-token")}, "X-Aily-User": {"same-user"}}, 401},
		{"no-user", http.Header{"X-Aily-Token": {good.Get("x-aily-token")}}, 401},
	}
	if multi {
		for _, value := range []string{"", "malformed-jwt"} {
			h := good.Clone()
			h.Set("x-aily-jwt", value)
			cases = append(cases, struct {
				name    string
				headers http.Header
				status  int
			}{"invalid-jwt-" + value, h, 401})
		}
		h := good.Clone()
		h.Set("Authorization", "unexpected-credential-channel")
		cases = append(cases, struct {
			name    string
			headers http.Header
			status  int
		}{"extra-credential-channel", h, 400})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { installationReject(t, p, f, tc.headers, method, path, "", body, tc.status) })
	}
	if len(f.snapshot()) != 0 {
		t.Fatal("preflight authentication initialized cloud credentials")
	}
}

func installationReadOnly(t *testing.T, p *installationProcess, protocol *installationProtocol) {
	t.Helper()
	payload := installationCall(t, p, protocol, "data_agent_list_workspaces", map[string]any{"type": "ALL"}, false)
	var workspaces []struct {
		ID   string `json:"workspace_id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(payload, &workspaces); err != nil || len(workspaces) != 1 || workspaces[0].ID != installationWorkspace {
		t.Fatalf("signed workspace list did not return fixture data: %s (%v)", payload, err)
	}
}

func installationBusiness(t *testing.T, p *installationProcess, f *installationFixture, protocol *installationProtocol, override bool) string {
	t.Helper()
	before := len(f.snapshot())
	args := map[string]any{"query": "Analyze the synthetic fixture", "database_id": "fixture-database", "db_name": "fixture_db", "tables": "fixture_table"}
	workspace, mode, custom := installationWorkspace, p.rootMode, p.rootAgent
	if override {
		workspace, mode, custom = "installation-explicit-workspace", "lite", "installation-explicit-agent"
		args["workspace_id"], args["mode"], args["custom_agent_id"], args["work_mode"] = workspace, mode, custom, "CHAT"
	}
	var created struct {
		ID   string `json:"session_id"`
		Mode string `json:"mode"`
	}
	payload := installationCall(t, p, protocol, "data_agent_create_session", args, false)
	if err := json.Unmarshal(payload, &created); err != nil || created.ID == "" || created.Mode != mode {
		t.Fatalf("create session payload: %s (%v)", payload, err)
	}
	payload = installationCall(t, p, protocol, "data_agent_wait_result", map[string]any{"session_id": created.ID, "timeout": 5}, false)
	var state struct {
		Status, Reason string
		Conclusions    int
	}
	if err := json.Unmarshal(payload, &state); err != nil || state.Status != "completed" || state.Reason != "completed" || state.Conclusions != 1 {
		t.Fatalf("finite SSE watcher did not complete: %s (%v)", payload, err)
	}
	payload = installationCall(t, p, protocol, "data_agent_result", map[string]any{"session_id": created.ID}, false)
	if !bytes.Contains(payload, []byte(installationConclusion)) {
		t.Fatalf("result missing fixture conclusion: %s", payload)
	}
	payload = installationCall(t, p, protocol, "data_agent_status", map[string]any{"session_id": created.ID}, false)
	if err := json.Unmarshal(payload, &state); err != nil || state.Status != "completed" {
		t.Fatalf("status: %s (%v)", payload, err)
	}
	// Durability checks must not mask immediate API result failures.
	installationAwaitPersisted(t, p, created.ID)
	var actions []string
	for _, record := range f.snapshot()[before:] {
		actions = append(actions, record.Action)
		if record.Action != "GetChatContent" && record.Params.Get("WorkspaceId") != workspace {
			t.Errorf("%s lost root/explicit workspace", record.Action)
		}
		if record.Action == "CreateDataAgentSession" {
			var cfg map[string]any
			if err := json.Unmarshal([]byte(record.Params.Get("SessionConfig")), &cfg); err != nil {
				t.Fatal(err)
			}
			if cfg["Mode"] != mode || (custom == "" && cfg["CustomAgentId"] != nil) || (custom != "" && cfg["CustomAgentId"] != custom) {
				t.Errorf("root/explicit session configuration mismatch: %+v", cfg)
			}
		}
		if record.Action == "SendChatMessage" && override {
			var cfg map[string]any
			if err := json.Unmarshal([]byte(record.Params.Get("SessionConfig")), &cfg); err != nil || cfg["WorkMode"] != "chat" {
				t.Errorf("CHAT first-message configuration mismatch")
			}
		}
	}
	want := []string{"CreateDataAgentSession", "DescribeDataAgentSession", "SendChatMessage", "GetChatContent"}
	if !reflect.DeepEqual(actions, want) {
		t.Fatalf("business loop changed or re-assumed a role: got %v, want %v", actions, want)
	}
	return created.ID
}

func installationAwaitPersisted(t *testing.T, p *installationProcess, id string) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, layout := range []string{"", "identity-v2/*", "identity-v3/*"} {
			paths, err := filepath.Glob(filepath.Join(p.dir, "sessions", layout, id, "status.json"))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				data, err := os.ReadFile(path)
				var state struct {
					Status      string
					Conclusions []string
				}
				if err == nil && json.Unmarshal(data, &state) == nil && state.Status == "completed" && strings.Contains(strings.Join(state.Conclusions, "\n"), installationConclusion) {
					return
				}
			}
		}
		select {
		case <-deadline.C:
			t.Fatal("completed session was not persisted within three seconds")
		case <-p.ctx.Done():
			t.Fatal("subprocess deadline expired while waiting for persisted result")
		case <-ticker.C:
		}
	}
}

func installationPrincipal(namespace, upstream, mode, user string) string {
	canonical := []string{"principal-v2", namespace, mode, "", "", "user_id", user}
	if upstream != "" {
		canonical = []string{"principal-v3", namespace, upstream, mode, "", "", "user_id", user}
	}
	encoded, _ := json.Marshal(canonical)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func installationHistory(t *testing.T, p *installationProcess, protocol *installationProtocol, principal string, version int, ids []string) {
	t.Helper()
	payload := installationCall(t, p, protocol, "data_agent_list_sessions", map[string]any{"include_history": true}, false)
	var history []struct {
		ID string `json:"session_id"`
	}
	if err := json.Unmarshal(payload, &history); err != nil {
		t.Fatal(err)
	}
	want := make(map[string]bool)
	for _, id := range ids {
		want[id] = true
	}
	if len(history) != len(want) {
		t.Fatalf("history leaked/missed sessions: got %s", payload)
	}
	for _, entry := range history {
		if !want[entry.ID] {
			t.Fatal("history crossed principal boundary")
		}
	}
	root := filepath.Join(p.dir, "sessions")
	if version > 0 {
		root = filepath.Join(root, fmt.Sprintf("identity-v%d", version), principal)
		data, err := os.ReadFile(filepath.Join(root, "owner.json"))
		if err != nil {
			t.Fatal(err)
		}
		var owner struct {
			Version   int    `json:"version"`
			Principal string `json:"principal_id"`
		}
		if err := json.Unmarshal(data, &owner); err != nil || owner.Version != version || owner.Principal != principal {
			t.Fatal("wrong persisted principal/layout owner")
		}
	}
	for _, id := range ids {
		data, err := os.ReadFile(filepath.Join(root, id, "status.json"))
		if err != nil {
			t.Fatal(err)
		}
		var state struct {
			Status      string
			Conclusions []string
		}
		if err := json.Unmarshal(data, &state); err != nil || state.Status != "completed" || !strings.Contains(strings.Join(state.Conclusions, "\n"), installationConclusion) {
			t.Fatal("business result was not persisted in the expected principal directory")
		}
	}
}

func TestInstallationE2E(t *testing.T) {
	multi, legacyIdentity, _ := installationExamples(t)
	identityAt := strings.Index(multi, "identity:\n")
	if identityAt < 0 {
		t.Fatal("missing root business configuration")
	}
	root := multi[:identityAt]
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run("multi-agent/"+kind, func(t *testing.T) {
			f := newInstallationFixture(t, false)
			p := startInstallationProcess(t, f, kind, multi, false)
			sales := http.Header{"X-Aily-Token": {installationSalesToken}, "X-Aily-User": {"same-user"}}
			portal := http.Header{"Authorization": {"Bearer " + installationPortalToken}, "X-Portal-User": {"same-user"}}
			installationPreflight(t, p, f, sales, true)
			salesProtocol := installationConnect(t, p, sales)
			path, sid := salesProtocol.route()
			// Wrong owner is rejected even before any tenant/STS initialization.
			installationReject(t, p, f, portal, "POST", path, sid, installationToolCall, 404)
			installationReject(t, p, f, nil, "POST", path, sid, installationToolCall, 401)
			if kind == "streamable-http" {
				for _, method := range []string{"GET", "DELETE"} {
					installationReject(t, p, f, portal, method, path, sid, "", 404)
					installationReject(t, p, f, nil, method, path, sid, "", 401)
				}
			} else {
				installationReject(t, p, f, portal, "GET", "/sse?sessionId="+sid, "", "", 404)
			}
			if len(f.snapshot()) != 0 {
				t.Fatal("initialize/tools-list/denial invoked upstream")
			}
			jwtToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"user_id": "same-user", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(installationJWTSecret))
			if err != nil {
				t.Fatal(err)
			}
			p.secrets = append(p.secrets, jwtToken)
			jwtHeaders := sales.Clone()
			jwtHeaders.Set("x-aily-jwt", jwtToken)
			jwtHeaders.Set("x-aily-user", "spoofed-user")
			otherPortal := portal.Clone()
			otherPortal.Set("X-Portal-User", "finance-user")
			callers := []struct {
				name, upstream, mode, user, prefix string
				headers                            http.Header
				protocol                           *installationProtocol
				ids                                []string
			}{
				{"aily-absent-jwt-trusted-headers", "aily_sales", "headers", "same-user", "sales", sales, salesProtocol, nil},
				{"portal-bearer-same-user", "portal_finance", "headers", "same-user", "finance", portal, nil, nil},
				{"aily-jwt-overrides-user-header", "aily_sales", "jwt", "same-user", "sales", jwtHeaders, nil, nil},
				{"portal-bearer-different-user", "portal_finance", "headers", "finance-user", "finance", otherPortal, nil, nil},
			}
			for i := range callers {
				c := &callers[i]
				t.Run(c.name, func(t *testing.T) {
					// Only the initial sales client outlives its subtest.
					if c.protocol == nil {
						c.protocol = installationConnect(t, p, c.headers)
					}
					before := len(f.snapshot())
					installationReadOnly(t, p, c.protocol)
					records := f.snapshot()[before:]
					if len(records) != 2 || records[0].Action != "AssumeRole" || records[0].Params.Get("RoleSessionName") != c.prefix+"-"+c.user || records[1].Action != "ListDataAgentWorkspace" {
						t.Fatal("SDK role/session prefix/read-only chain mismatch")
					}
					c.ids = append(c.ids, installationBusiness(t, p, f, c.protocol, false))
					if i == 0 {
						c.ids = append(c.ids, installationBusiness(t, p, f, c.protocol, true))
					}
					installationHistory(t, p, c.protocol, installationPrincipal("production", c.upstream, c.mode, c.user), 3, c.ids)
					if i > 0 {
						before := len(f.snapshot())
						installationCall(t, p, c.protocol, "data_agent_result", map[string]any{"session_id": callers[0].ids[0]}, true)
						if len(f.snapshot()) != before {
							t.Fatal("cross-principal local lookup called upstream")
						}
					}
				})
				if t.Failed() {
					return
				}
			}
			installationHistory(t, p, salesProtocol, installationPrincipal("production", "aily_sales", "headers", "same-user"), 3, callers[0].ids)
			entries, err := os.ReadDir(filepath.Join(p.dir, "sessions", "identity-v3"))
			if err != nil || len(entries) != len(callers) {
				t.Fatalf("expected four distinct v3 principal directories: %v, %v", entries, err)
			}
			if _, err := os.Stat(filepath.Join(p.dir, "sessions", "identity-v2")); !os.IsNotExist(err) {
				t.Fatal("multi-agent mode used legacy v2 directory")
			}
		})
	}
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run("legacy-single-agent/"+kind, func(t *testing.T) {
			f := newInstallationFixture(t, false)
			p := startInstallationProcess(t, f, kind, root+legacyIdentity, true)
			headers := http.Header{"X-Aily-Token": {installationLegacyToken}, "X-Aily-User": {"legacy-user"}}
			installationPreflight(t, p, f, headers, false)
			protocol := installationConnect(t, p, headers)
			installationReadOnly(t, p, protocol)
			records := f.snapshot()
			if len(records) != 2 || records[0].Action != "AssumeRole" || records[0].Params.Get("RoleSessionName") != "aily-legacy-user" {
				t.Fatal("legacy SDK role session changed")
			}
			ids := []string{installationBusiness(t, p, f, protocol, false), installationBusiness(t, p, f, protocol, true)}
			installationHistory(t, p, protocol, installationPrincipal("default", "", "headers", "legacy-user"), 2, ids)
			if _, err := os.Stat(filepath.Join(p.dir, "sessions", "identity-v3")); !os.IsNotExist(err) {
				t.Fatal("legacy unexpectedly migrated to v3")
			}
		})
	}
	t.Run("local-sdk/stdio", func(t *testing.T) {
		f := newInstallationFixture(t, true)
		p := startInstallationProcess(t, f, "stdio", root, false)
		protocol := installationConnect(t, p, nil)
		installationReadOnly(t, p, protocol)
		if records := f.snapshot(); len(records) != 1 || records[0].Action != "ListDataAgentWorkspace" {
			t.Fatal("stdio unexpectedly assumed a remote role")
		}
		ids := []string{installationBusiness(t, p, f, protocol, false), installationBusiness(t, p, f, protocol, true)}
		installationHistory(t, p, protocol, "", 0, ids)
	})
}

func TestInstallationE2ECredentialSources(t *testing.T) {
	multi, legacy, _ := installationExamples(t)
	identityAt := strings.Index(multi, "identity:\n")
	if identityAt < 0 {
		t.Fatal("missing root business configuration")
	}
	legacy = multi[:identityAt] + legacy
	for _, source := range []string{"missing-explicit-env", "split-dotenv-empty-env", "cli-current-sts", "cli-default-sts"} {
		t.Run(source, func(t *testing.T) {
			for _, configuration := range []struct {
				name, example string
				legacy        bool
			}{
				{"legacy-single-agent", legacy, true},
				{"multi-agent", multi, false},
			} {
				t.Run(configuration.name, func(t *testing.T) {
					f := newInstallationFixture(t, false)
					p := startInstallationProcessIn(t, f, "streamable-http", configuration.example, configuration.legacy, t.TempDir(), source)
					namespace, user, version := "production", "same-user", 3
					callers := []struct {
						name, upstream, prefix string
						headers                http.Header
					}{
						{"sales-header", "aily_sales", "sales", http.Header{"X-Aily-Token": {installationSalesToken}, "X-Aily-User": {user}}},
						{"portal-bearer", "portal_finance", "finance", http.Header{"Authorization": {"Bearer " + installationPortalToken}, "X-Portal-User": {user}}},
					}
					if configuration.legacy {
						namespace, user, version = "default", "legacy-user", 2
						callers = callers[:1]
						callers[0].name, callers[0].upstream, callers[0].prefix = "legacy-header", "", "aily"
						callers[0].headers = http.Header{"X-Aily-Token": {installationLegacyToken}, "X-Aily-User": {user}}
					}
					installationPreflight(t, p, f, callers[0].headers, !configuration.legacy)
					var previousID string
					for _, caller := range callers {
						if !t.Run(caller.name, func(t *testing.T) {
							before := len(f.snapshot())
							protocol := installationConnect(t, p, caller.headers)
							if len(f.snapshot()) != before {
								t.Fatal("initialize/tools-list invoked upstream")
							}
							installationReadOnly(t, p, protocol)
							records := f.snapshot()[before:]
							if len(records) != 2 || records[0].Action != "AssumeRole" || records[1].Action != "ListDataAgentWorkspace" {
								t.Fatal("credential source did not exercise the SDK role/read-only chain")
							}
							if records[0].Params.Get("RoleArn") != installationRole || records[0].Params.Get("RoleSessionName") != caller.prefix+"-"+user || records[0].Params.Get("AccessKeyId") != installationBaseAK || records[0].Params.Get("SecurityToken") != installationBaseSTS {
								t.Fatal("SDK AssumeRole lost synthetic base AK/STS or the configured audit name")
							}
							id := installationBusiness(t, p, f, protocol, false)
							installationHistory(t, p, protocol, installationPrincipal(namespace, caller.upstream, "headers", user), version, []string{id})
							if previousID != "" {
								before = len(f.snapshot())
								installationCall(t, p, protocol, "data_agent_result", map[string]any{"session_id": previousID}, true)
								if len(f.snapshot()) != before {
									t.Fatal("cross-agent result lookup invoked upstream")
								}
							}
							previousID = id
						}) {
							return
						}
					}
				})
			}
		})
	}
}

func TestInstallationE2ELegacyJWTAndHistory(t *testing.T) {
	multi, legacy, _ := installationExamples(t)
	identityAt := strings.Index(multi, "identity:\n")
	if identityAt < 0 {
		t.Fatal("missing root business configuration")
	}
	legacy = multi[:identityAt] + legacy + fmt.Sprintf("\n  session_name_claim: user_id\n  jwt:\n    enabled: true\n    secret: %q\n", installationJWTSecret)
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"user_id": "legacy-user", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(installationJWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			f := newInstallationFixture(t, false)
			dir := t.TempDir()
			ids := make(map[string]string)
			for _, phase := range []string{"create", "restart-with-aily-alias"} {
				if !t.Run(phase, func(t *testing.T) {
					configuration := legacy
					if phase != "create" {
						configuration = strings.Replace(configuration, "identity:\n", "aily:\n", 1)
						configuration = strings.Replace(configuration, "  auth_token:", "  shared_secret:", 1)
					}
					p := startInstallationProcessIn(t, f, kind, configuration, true, dir, "environment")
					p.secrets = append(p.secrets, signed)
					plain := http.Header{"X-Aily-Token": {installationLegacyToken}, "X-Aily-User": {"legacy-user"}}
					path, method, body := "/mcp", "POST", installationInitialize
					if kind == "sse" {
						path, method, body = "/sse", "GET", ""
					}
					for _, invalid := range []string{"", "invalid-jwt"} {
						headers := plain.Clone()
						headers.Set("x-aily-jwt", invalid)
						installationReject(t, p, f, headers, method, path, "", body, 401)
					}
					for _, mode := range []string{"headers", "jwt"} {
						headers := plain.Clone()
						other := plain.Clone()
						other.Set("x-aily-jwt", signed)
						if mode == "jwt" {
							headers, other = other, headers
							headers.Set("x-aily-user", "untrusted-user")
						}
						protocol := installationConnect(t, p, headers)
						path, sid := protocol.route()
						installationReject(t, p, f, other, "POST", path, sid, installationToolCall, 404)
						before := len(f.snapshot())
						installationReadOnly(t, p, protocol)
						records := f.snapshot()[before:]
						if len(records) != 2 || records[0].Action != "AssumeRole" || records[0].Params.Get("RoleSessionName") != "aily-legacy-user" || records[1].Action != "ListDataAgentWorkspace" {
							t.Fatal("legacy JWT/header identity or SDK role session changed")
						}
						if phase == "create" {
							ids[mode] = installationBusiness(t, p, f, protocol, false)
						}
						before = len(f.snapshot())
						installationHistory(t, p, protocol, installationPrincipal("default", "", mode, "legacy-user"), 2, []string{ids[mode]})
						payload := installationCall(t, p, protocol, "data_agent_result", map[string]any{"session_id": ids[mode]}, false)
						if !bytes.Contains(payload, []byte(installationConclusion)) {
							t.Fatal("v2 history lost its completed result after restart")
						}
						for otherMode, otherID := range ids {
							if otherMode != mode {
								installationCall(t, p, protocol, "data_agent_result", map[string]any{"session_id": otherID}, true)
							}
						}
						if len(f.snapshot()) != before {
							t.Fatal("v2 history lookup invoked upstream after restart")
						}
					}
					if _, err := os.Stat(filepath.Join(dir, "sessions", "identity-v3")); !os.IsNotExist(err) {
						t.Fatal("legacy restart unexpectedly migrated history to v3")
					}
				}) {
					break
				}
			}
		})
	}
}

func TestInstallationE2ERootDefaults(t *testing.T) {
	multi, _, _ := installationExamples(t)
	configured := strings.Replace(multi, `custom_agent_id: ""`, `custom_agent_id: "installation-root-agent"`, 1)
	configured = strings.Replace(configured, `mode: ""`, `mode: pro`, 1)
	f := newInstallationFixture(t, false)
	p := startInstallationProcess(t, f, "streamable-http", configured, false)
	p.rootMode, p.rootAgent = "pro", "installation-root-agent"
	headers := http.Header{"Authorization": {"Bearer " + installationPortalToken}, "X-Portal-User": {"configured-user"}}
	protocol := installationConnect(t, p, headers)
	installationReadOnly(t, p, protocol)
	ids := []string{installationBusiness(t, p, f, protocol, false), installationBusiness(t, p, f, protocol, true)}
	installationHistory(t, p, protocol, installationPrincipal("production", "portal_finance", "headers", "configured-user"), 3, ids)
	var assumed int
	for _, record := range f.snapshot() {
		if record.Action == "AssumeRole" {
			assumed++
			if record.Params.Get("RoleArn") != installationRole || record.Params.Get("RoleSessionName") != "finance-configured-user" {
				t.Fatal("business defaults or explicit arguments changed authorization")
			}
		}
	}
	if assumed != 1 {
		t.Fatal("business parameter overrides changed the credential provider")
	}
}

func TestInstallationE2ESTSFailureDiagnostics(t *testing.T) {
	multi, _, _ := installationExamples(t)
	f := newInstallationFixture(t, false)
	original := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		if r.Form.Get("Action") != "AssumeRole" {
			original.ServeHTTP(w, r)
			return
		}
		f.mu.Lock()
		f.records = append(f.records, installationRecord{Action: "AssumeRole", Params: r.Form})
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"Code": "NoPermission", "RequestId": "33333333-4444-5555-6666-777777777777", "Message": installationBaseSK + " " + installationSalesToken + " https://sts/?Signature=private"})
	})
	p := startInstallationProcess(t, f, "streamable-http", multi, false)
	headers := http.Header{"X-Aily-Token": {installationSalesToken}, "X-Aily-User": {"synthetic-private-user"}}
	protocol := installationConnect(t, p, headers)
	payload := installationCall(t, p, protocol, "data_agent_list_workspaces", nil, true)
	if !strings.HasPrefix(string(payload), "Gateway credentials unavailable.") || bytes.Contains(payload, []byte("NoPermission")) {
		t.Fatal("safe caller error contract changed")
	}
	if records := f.snapshot(); len(records) != 1 || records[0].Action != "AssumeRole" {
		t.Fatal("failed STS initialization called Data Agent")
	}
	logs, err := os.ReadFile(filepath.Join(p.dir, "server.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"tenant resolution failed", "credential_stage=sts_assume_role", "credential_error=sts_api_error", `sts_code="NoPermission"`, `sts_request_id="33333333-4444-5555-6666-777777777777"`, `upstream_agent="aily_sales"`, "role_arn=", "sts_endpoint=", "sessions_dir=", "process_uid="} {
		if !bytes.Contains(logs, []byte(field)) {
			t.Fatalf("missing %s in diagnostics", field)
		}
	}
	for _, line := range strings.Split(string(logs), "\n") {
		if strings.Contains(line, "tenant resolution failed") {
			end := strings.IndexByte(line, ']')
			start := strings.LastIndex(line[:end], "[req:")
			if start < 0 || !bytes.Contains(payload, []byte(line[start:end+1])) {
				t.Fatal("tenant failure log is not correlated with the caller error")
			}
		}
	}
	for _, secret := range []string{installationBaseAK, installationBaseSK, installationBaseSTS, installationSalesToken, "synthetic-private-user", "Signature=private"} {
		if bytes.Contains(logs, []byte(secret)) {
			t.Fatal("STS diagnostic log leaked credential or raw identity")
		}
	}
}

// Keys are generated solely for local fixtures; no real Feishu or cloud credentials are used.
func installationTAGKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func installationTAGPublish(t *testing.T, f *installationFixture, keys map[string]*rsa.PrivateKey) {
	t.Helper()
	var public []map[string]any
	for kid, key := range keys {
		public = append(public, map[string]any{
			"kty": "RSA", "kid": kid, "alg": "RS256", "use": "sig", "key_ops": []string{"verify"},
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		})
	}
	encoded, err := json.Marshal(map[string]any{"keys": public})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.jwks = encoded
	f.mu.Unlock()
}

func installationTAGClaims(sub, user string, lifetime time.Duration) jwt.MapClaims {
	now := time.Now().Unix()
	return jwt.MapClaims{
		"iss": "https://ai.feishu.cn", "aud": installationTAGAudience, "sub": sub,
		"iat": now, "nbf": now - 1, "exp": now + int64(lifetime/time.Second),
		"jti": fmt.Sprintf("synthetic-%d", time.Now().UnixNano()), "lark_user_id": user,
	}
}

func installationTAGHeaders(t *testing.T, p *installationProcess, key *rsa.PrivateKey, kid string, claims jwt.MapClaims, platform string) http.Header {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["typ"], token.Header["kid"] = "tag-identity+jwt", kid
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	p.secrets = append(p.secrets, signed)
	return http.Header{"Authorization": {"Bearer " + platform}, "X-Tag-Identity-Token": {signed}}
}

func installationTAGPrincipal(party, sub, user string) string {
	parts := strings.Split(sub, "/")
	encoded, _ := json.Marshal([]string{"principal-v3", "production", party, "tag_jwt", parts[4], parts[6], "user_id", user})
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func installationTAGWire(t *testing.T, protocol *installationProtocol, kind string) {
	t.Helper()
	protocol.mu.Lock()
	records := append([]installationWireRecord(nil), protocol.wire...)
	protocol.mu.Unlock()
	seen := make(map[string]bool)
	for _, record := range records {
		if !record.dualToken || record.status < 200 || record.status >= 300 {
			t.Fatalf("TAG protocol request lacked dual credentials or failed: %s %s %s (%d)", record.method, record.path, record.rpc, record.status)
		}
		seen[record.rpc] = true
		seen[record.method+" "+record.path] = true
	}
	for _, method := range []string{"initialize", "notifications/initialized", "tools/list", "tools/call"} {
		if !seen[method] {
			t.Errorf("TAG wire did not exercise %s", method)
		}
	}
	if kind == "sse" {
		if !seen["GET /sse"] || !seen["POST /message"] {
			t.Error("TAG SSE did not exercise stream and message endpoint")
		}
	} else if !seen["DELETE /mcp"] {
		t.Error("TAG HTTP owner DELETE was not successful")
	}
}

type installationTAGDenial struct {
	name    string
	headers http.Header
	status  int
}

func TestInstallationTAGE2E(t *testing.T) {
	_, _, example := installationExamples(t)
	for _, kind := range []string{"streamable-http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			f := newInstallationFixture(t, false)
			key, renewedKey, badKey := installationTAGKey(t), installationTAGKey(t), installationTAGKey(t)
			// Both public keys are trusted initially: exercise key/expiry renewal without waiting 300 seconds or bypassing JWKS TTL.
			installationTAGPublish(t, f, map[string]*rsa.PrivateKey{"primary": key, "renewed": renewedKey})
			otherTenant := "wimse://ai.feishu.cn/tenant/other-tenant/agent/installation-agent"
			otherAgent := "wimse://ai.feishu.cn/tenant/installation-tenant/agent/other-agent"
			configuration := strings.Replace(example,
				`            - "wimse://ai.feishu.cn/tenant/<tenant-id>/agent/<agent-id>"`,
				`            - "wimse://ai.feishu.cn/tenant/<tenant-id>/agent/<agent-id>"`+"\n            - \""+otherTenant+"\"\n            - \""+otherAgent+"\"", 1)
			profileAt := strings.Index(configuration, "    feishu_tag:\n")
			if profileAt < 0 {
				t.Fatal("missing reviewed TAG profile")
			}
			second := strings.NewReplacer(
				"    feishu_tag:\n", "    feishu_second:\n",
				"FEISHU_MCP_TOKEN", "FEISHU_SECOND_MCP_TOKEN",
				"session_name_prefix: feishu", "session_name_prefix: second",
				"          allowed_subjects:\n            - \"wimse://ai.feishu.cn/tenant/<tenant-id>/agent/<agent-id>\"", "          allowed_tenant_id: \"installation-tenant\"",
			).Replace(example[profileAt:])
			configuration += second
			p := startInstallationProcess(t, f, kind, configuration, false)
			good := installationTAGHeaders(t, p, key, "primary", installationTAGClaims(installationTAGSubject, "tag-user", 120*time.Second), installationTAGToken)
			entry, method, body := "/mcp", "POST", installationInitialize
			if kind == "sse" {
				entry, method, body = "/sse", "GET", ""
			}
			var invalid []installationTAGDenial
			for _, name := range []string{"missing-platform-token", "wrong-platform-token", "missing-tag-jwt", "empty-tag-jwt", "malformed-tag-jwt"} {
				h := good.Clone()
				switch name {
				case "missing-platform-token":
					h.Del("Authorization")
				case "wrong-platform-token":
					h.Set("Authorization", "Bearer synthetic-wrong-token")
				case "missing-tag-jwt":
					h.Del("X-Tag-Identity-Token")
				case "empty-tag-jwt":
					h.Set("X-Tag-Identity-Token", "")
				case "malformed-tag-jwt":
					h.Set("X-Tag-Identity-Token", "invalid-jwt")
				}
				invalid = append(invalid, installationTAGDenial{name, h, 401})
			}
			for _, name := range []string{"bad-signature", "unknown-kid", "invalid-audience", "audience-trailing-slash", "invalid-sub", "unauthorized-full-sub", "missing-employee", "email-not-employee", "missing-nbf", "missing-iat", "missing-exp", "missing-jti", "expired", "future-nbf", "overlong-lifetime"} {
				claims := installationTAGClaims(installationTAGSubject, "tag-user", 120*time.Second)
				signingKey, kid, status := key, "primary", 401
				switch name {
				case "bad-signature":
					signingKey = badKey
				case "unknown-kid":
					kid = "unknown"
				case "invalid-audience":
					claims["aud"] = "https://mcp.installation.invalid/other"
				case "audience-trailing-slash":
					claims["aud"] = installationTAGAudience + "/"
				case "invalid-sub":
					claims["sub"] = "installation-agent"
				case "unauthorized-full-sub":
					claims["sub"], status = "wimse://ai.feishu.cn/tenant/unknown-tenant/agent/installation-agent", 403
				case "missing-employee":
					delete(claims, "lark_user_id")
				case "email-not-employee":
					delete(claims, "lark_user_id")
					claims["lark_user_email"], claims["user_id"] = "fixture@example.invalid", "tag-user"
				case "missing-nbf":
					delete(claims, "nbf")
				case "missing-iat":
					delete(claims, "iat")
				case "missing-exp":
					delete(claims, "exp")
				case "missing-jti":
					delete(claims, "jti")
				case "expired":
					claims["iat"], claims["nbf"], claims["exp"] = time.Now().Add(-120*time.Second).Unix(), time.Now().Add(-121*time.Second).Unix(), time.Now().Add(-time.Second).Unix()
				case "future-nbf":
					claims["nbf"] = time.Now().Add(time.Minute).Unix()
				case "overlong-lifetime":
					claims["exp"] = claims["iat"].(int64) + 301
				}
				invalid = append(invalid, installationTAGDenial{name, installationTAGHeaders(t, p, signingKey, kid, claims, installationTAGToken), status})
			}
			outsideTenant := installationTAGClaims(otherTenant, "tag-user", 120*time.Second)
			invalid = append(invalid, installationTAGDenial{"outside-allowed-tenant", installationTAGHeaders(t, p, key, "primary", outsideTenant, installationTAGOtherToken), 403})
			// Denials must be before any Tenant/STS or Data Agent initialization.
			for _, tc := range invalid {
				if !t.Run("preflight/"+tc.name, func(t *testing.T) { installationReject(t, p, f, tc.headers, method, entry, "", body, tc.status) }) {
					return
				}
			}
			if len(f.snapshot()) != 0 {
				t.Fatal("TAG preflight reached cloud mock")
			}
			var owner *installationProtocol
			// Registered before client cleanup so wire assertions include its real HTTP DELETE.
			t.Cleanup(func() {
				if owner != nil {
					installationTAGWire(t, owner, kind)
				}
			})
			owner = installationConnect(t, p, good)
			path, sid := owner.route()
			cross := []struct{ name, party, sub, user, platform string }{
				{"user", "feishu_tag", installationTAGSubject, "other-user", installationTAGToken},
				{"tenant", "feishu_tag", otherTenant, "tag-user", installationTAGToken},
				{"agent", "feishu_tag", otherAgent, "tag-user", installationTAGToken},
				{"access-party", "feishu_second", installationTAGSubject, "tag-user", installationTAGOtherToken},
			}
			for _, tc := range cross {
				h := installationTAGHeaders(t, p, key, "primary", installationTAGClaims(tc.sub, tc.user, 180*time.Second), tc.platform)
				if !t.Run("cross-session/"+tc.name, func(t *testing.T) {
					for _, payload := range []string{installationInitialize, installationNotification, installationToolsList, installationToolCall} {
						installationReject(t, p, f, h, "POST", path, sid, payload, 404)
					}
					if kind == "streamable-http" {
						for _, method := range []string{"GET", "DELETE"} {
							installationReject(t, p, f, h, method, path, sid, "", 404)
						}
					} else {
						installationReject(t, p, f, h, "GET", "/sse?sessionId="+sid, "", "", 404)
					}
				}) {
					return
				}
			}
			// Every protocol method re-authenticates; none may rely only on initialize.
			for _, tc := range invalid {
				if !t.Run("live-session/"+tc.name, func(t *testing.T) {
					for _, payload := range []string{installationNotification, installationToolsList, installationToolCall} {
						installationReject(t, p, f, tc.headers, "POST", path, sid, payload, tc.status)
					}
					if kind == "streamable-http" {
						for _, method := range []string{"GET", "DELETE"} {
							installationReject(t, p, f, tc.headers, method, path, sid, "", tc.status)
						}
					} else {
						installationReject(t, p, f, tc.headers, "GET", "/sse", "", "", tc.status)
					}
				}) {
					return
				}
			}
			before := len(f.snapshot())
			installationReadOnly(t, p, owner) // Original owner still succeeds after every denial.
			records := f.snapshot()[before:]
			if len(records) != 2 || records[0].Action != "AssumeRole" || records[0].Params.Get("RoleArn") != installationRole || records[0].Params.Get("RoleSessionName") != "feishu-tag-user" || records[1].Action != "ListDataAgentWorkspace" {
				t.Fatal("TAG authentication did not reach SDK STS audit/shared-role and local Data Agent result")
			}
			id := installationBusiness(t, p, f, owner, false)
			principal := installationTAGPrincipal("feishu_tag", installationTAGSubject, "tag-user")
			installationHistory(t, p, owner, principal, 3, []string{id})
			// New signature key, expiry and chat context keep the same protocol, Tenant and history.
			claims := installationTAGClaims(installationTAGSubject, "tag-user", 240*time.Second)
			claims["lark_user_email"], claims["lark_chat_type"], claims["lark_user_attended"] = "renewed@example.invalid", "none", false
			renewed := installationTAGHeaders(t, p, renewedKey, "renewed", claims, installationTAGToken)
			owner.mu.Lock()
			owner.headers = renewed.Clone()
			owner.mu.Unlock()
			before = len(f.snapshot())
			installationReadOnly(t, p, owner)
			installationHistory(t, p, owner, principal, 3, []string{id})
			if records := f.snapshot()[before:]; len(records) != 1 || records[0].Action != "ListDataAgentWorkspace" {
				t.Fatal("TAG renewal changed Tenant or re-assumed role")
			}
			_, renewedSID := owner.route()
			if renewedSID != sid {
				t.Fatal("TAG renewal replaced live protocol session")
			}
			// Other authenticated scopes really have distinct Tenant/STS/history roots, not just failed auth.
			for _, tc := range cross {
				if !t.Run("independent-owner/"+tc.name, func(t *testing.T) {
					h := installationTAGHeaders(t, p, key, "primary", installationTAGClaims(tc.sub, tc.user, 180*time.Second), tc.platform)
					protocol := installationConnect(t, p, h)
					before := len(f.snapshot())
					installationReadOnly(t, p, protocol)
					records := f.snapshot()[before:]
					prefix := "feishu"
					if tc.party == "feishu_second" {
						prefix = "second"
					}
					if len(records) != 2 || records[0].Action != "AssumeRole" || records[0].Params.Get("RoleArn") != installationRole || records[0].Params.Get("RoleSessionName") != prefix+"-"+tc.user {
						t.Fatal("TAG isolated scope did not use its own audit session and shared role")
					}
					installationHistory(t, p, protocol, installationTAGPrincipal(tc.party, tc.sub, tc.user), 3, nil)
					before = len(f.snapshot())
					installationCall(t, p, protocol, "data_agent_result", map[string]any{"session_id": id}, true)
					if len(f.snapshot()) != before {
						t.Fatal("TAG cross-scope local history lookup reached upstream")
					}
				}) {
					return
				}
			}
			installationHistory(t, p, owner, principal, 3, []string{id})
			f.mu.Lock()
			jwksRequests := f.jwksRequests
			f.mu.Unlock()
			if jwksRequests != 2 {
				t.Fatalf("expected one TLS JWKS fetch per selected access party, got %d", jwksRequests)
			}
		})
	}
}

func TestInstallationOutboundIsolation(t *testing.T) {
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer fixture.Close()
	address := strings.TrimPrefix(fixture.URL, "https://")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fixture.Certificate().Raw})
	transport, err := installationFixtureTransport(address, ca)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: time.Second}
	response, err := client.Get(fixture.URL)
	if err != nil {
		t.Fatalf("fixture CA verification failed: %v", err)
	}
	_ = response.Body.Close()
	response, err = client.Get(fixture.URL + installationTAGJWKSPath)
	if err != nil {
		t.Fatalf("fixture JWKS path failed TLS verification: %v", err)
	}
	_ = response.Body.Close()
	if transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("TLS verification must not be disabled")
	}
	// The SDK may replace the dialer; the Proxy guard must still reject before dialing.
	cloned := transport.Clone()
	defer cloned.CloseIdleConnections()
	cloned.DialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Error("blocked destination reached SDK-overridden dialer")
		return nil, fmt.Errorf("unexpected dial")
	}
	client.Transport = cloned
	for _, target := range []string{"https://sts.aliyuncs.com/", "https://ai.feishu.cn/tag/jwks", "https://127.0.0.1:1/", "http://" + address + "/", "https://169.254.169.254/", fixture.URL + "/tag/unknown", fixture.URL + "/tag/jwks/", fixture.URL + "/tag/%6awks"} {
		if response, err := client.Get(target); err == nil {
			_ = response.Body.Close()
			t.Fatalf("non-fixture destination was accepted: %s", target)
		}
	}
	if _, err := transport.DialContext(context.Background(), "tcp", "127.0.0.1:1"); err == nil {
		t.Fatal("dial guard accepted another loopback port")
	}
}
