package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/alibabacloud/data-agent-mcp-server/internal/config"
	"github.com/alibabacloud/data-agent-mcp-server/internal/dataagent"
	"github.com/alibabacloud/data-agent-mcp-server/internal/session"
	"github.com/alibabacloud/data-agent-mcp-server/internal/tenant"
)

type Server struct {
	mgr           sessionManager
	client        dataAgentClient
	version       string
	mcp           *server.MCPServer
	resolve       Resolver
	defaults      SessionDefaults // tenant group defaults for the current request
	gatewayClient gatewayClient
	gatewayRemote bool
	// customAgentID is the server-wide default custom agent, below any
	// identity group default.
	customAgentID string
	mode          string

	// identity header names copied into the request context on HTTP/SSE
	// transports; default to the Feishu Aily convention (x-aily-*).
	hdrUser  string
	hdrEmail string
	hdrToken string
	hdrJWT   string
	// jwtIdentity is true when identity comes from a signed token, so the
	// plain identity headers must not be treated as the caller.
	jwtIdentity        bool
	multiAgentIdentity bool
	agentHeaderNames   []string

	// reqLog controls how much of each tool call reaches the log.
	reqLog RequestLogLevel
	// waitCap bounds server-side blocking waits so responses beat the MCP
	// client transport timeout (see waits.go).
	waitCap time.Duration
	// waits tracks in-flight blocking waits per session; shared across
	// tenant-scoped copies (pointer field).
	waits *waitRegistry
	// stats counts tool calls for the perf log; shared like waits.
	stats *toolStats
	// transport is the live remote transport, published by runHTTP so the
	// perf log can read protocol-session counts (pointer: Server is copied).
	transport *atomic.Pointer[remoteTransport]

	// Remote entrypoints remain disabled until ConfigureHTTP installs pure authentication.
	httpLimits   config.HTTP
	authenticate func(context.Context) (context.Context, error)
}

// SessionDefaults are group-level fallbacks applied when a tool call omits
// the corresponding argument (identity multi-tenant mode).
type SessionDefaults struct {
	Mode          string // default session mode (auto / lite / pro / ultra)
	CustomAgentID string // default custom agent
}

// SetCustomAgentID sets the server-wide default custom agent, used when
// neither the tool call nor the caller's identity group names one.
func (s *Server) SetCustomAgentID(id string) { s.customAgentID = id }

func (s *Server) SetMode(mode string) { s.mode = mode }

// resolveCustomAgentID picks the custom agent for a new session: the explicit
// tool argument, else the caller's identity group default, else the
// server-wide default. Empty means the backend's built-in agent.
//
// This mirrors how workspace_id resolves, except there is no auto-discovery
// step — no agent is a valid state, so an empty result is not an error.
func (s *Server) resolveCustomAgentID(arg string) string {
	if arg != "" {
		return arg
	}
	if s.defaults.CustomAgentID != "" {
		return s.defaults.CustomAgentID
	}
	return s.customAgentID
}

// Resolver maps a trusted request context to a tenant-scoped session manager,
// client and defaults. Remote requests never fall back to the process identity
// when resolution is missing or returns nil.
type Resolver func(ctx context.Context) (*session.Manager, *dataagent.Client, SessionDefaults, error)

type sessionManager interface {
	CreateSession(context.Context, session.CreateOpts) (*session.State, error)
	GetStatus(string) (*session.StateSnapshot, error)
	WaitForChange(context.Context, string, int, time.Duration) (*session.StateSnapshot, bool, error)
	WaitForResult(context.Context, string, time.Duration) (*session.StateSnapshot, string, error)
	WatchSession(context.Context, session.WatchOpts) (*session.StateSnapshot, error)
	SendMessage(context.Context, string, string) error
	GetResult(string) (*session.StateSnapshot, error)
	ListSessions() []*session.StateSnapshot
	ListAllSessions() []*session.StateSnapshot
	StopSession(string) error
	IncrPollSeq(string) int
	ReadImages(string) ([]session.Image, error)
}

type dataAgentClient interface {
	ListDatabases(context.Context, string) ([]dataagent.DatabaseInfo, error)
	ListFiles(context.Context, string, string, string, string) ([]dataagent.FileInfo, error)
	ListTables(context.Context, string) ([]dataagent.TableInfo, error)
	ListImportedTables(context.Context, string, string) ([]dataagent.TableInfo, error)
	ImportDatabase(context.Context, dataagent.ImportDatabaseOpts) error
	ListInstances(context.Context, string, string, int, int) ([]dataagent.InstanceInfo, error)
	SearchDatabases(context.Context, string, int, int) ([]dataagent.SearchDBInfo, error)
	ListWorkspaces(context.Context, string) ([]dataagent.WorkspaceInfo, error)
	ListCustomAgents(context.Context, string, string) ([]dataagent.AgentInfo, error)
	GetFileUploadSignature(context.Context, string, int64) (*dataagent.UploadSignature, error)
	FileUploadCallback(context.Context, string, string, int64) (string, error)
	ListRemoteSessions(context.Context, string) ([]dataagent.RemoteSessionSummary, error)
}

func New(mgr *session.Manager, client *dataagent.Client, version string) *Server {
	standalone := isRemoteTransport(os.Getenv("MCP_TRANSPORT"))
	s := &Server{
		mgr: mgr, client: client, version: version,
		hdrUser: "x-aily-user", hdrEmail: "x-aily-email", hdrToken: "x-aily-token",
		hdrJWT:    tenant.DefaultJWTHeader,
		reqLog:    defaultRequestLogLevel(standalone),
		waitCap:   waitCapFromEnv(),
		waits:     newWaitRegistry(),
		stats:     newToolStats(),
		transport: new(atomic.Pointer[remoteTransport]),
	}
	if client != nil {
		s.gatewayClient = client
	}

	mcpServer := server.NewMCPServer(
		"data-agent-mcp-server",
		version,
		server.WithToolCapabilities(true),
		server.WithHooks(remoteHooks()),
		server.WithToolHandlerMiddleware(remoteLeaseMiddleware),
	)

	mcpServer.AddTool(listWorkspaceDatabasesTool, s.withTenant((*Server).handleListDatabases))
	mcpServer.AddTool(createSessionTool, s.withTenant((*Server).handleCreateSession))
	mcpServer.AddTool(statusTool, s.withTenant((*Server).handleStatus))
	mcpServer.AddTool(waitResultTool, s.withTenant((*Server).handleWaitResult))
	mcpServer.AddTool(watchSessionTool, s.withTenant((*Server).handleWatchSession))
	mcpServer.AddTool(sendTool, s.withTenant((*Server).handleSend))
	mcpServer.AddTool(resultTool, s.withTenant((*Server).handleResult))
	mcpServer.AddTool(listSessionsTool, s.withTenant((*Server).handleListSessions))
	mcpServer.AddTool(stopSessionTool, s.withTenant((*Server).handleStopSession))
	mcpServer.AddTool(listFilesTool, s.withTenant((*Server).handleListFiles))
	mcpServer.AddTool(listTablesTool, s.withTenant((*Server).handleListTables))
	mcpServer.AddTool(listImportedTablesTool, s.withTenant((*Server).handleListImportedTables))
	mcpServer.AddTool(importDatabaseTool, s.withTenant((*Server).handleImportDatabase))
	mcpServer.AddTool(searchInstancesTool, s.withTenant((*Server).handleSearchInstances))
	mcpServer.AddTool(searchDMSDatabasesTool, s.withTenant((*Server).handleSearchDatabases))
	mcpServer.AddTool(listWorkspacesTool, s.withTenant((*Server).handleListWorkspaces))
	mcpServer.AddTool(listAgentsTool, s.withTenant((*Server).handleListAgents))
	mcpServer.AddTool(getUploadSignatureTool, s.withTenant((*Server).handleGetUploadSignature))
	mcpServer.AddTool(uploadCallbackTool, s.withTenant((*Server).handleUploadCallback))

	s.mcp = mcpServer
	return s
}

// SetResolver enables per-request tenant resolution (identity multi-tenant mode).
func (s *Server) SetResolver(r Resolver) { s.resolve = r }

// PerfStats returns the server-level counters for the perf log: tool calls,
// in-flight blocking waits, and (remote transports) protocol sessions.
func (s *Server) PerfStats() map[string]any {
	out := map[string]any{
		"tool_calls":     s.stats.snapshot(),
		"blocking_waits": s.waits.inflightCount(),
		"wait_cap_s":     s.effectiveWaitCap().Seconds(),
	}
	if s.transport != nil {
		if t := s.transport.Load(); t != nil {
			out["transport"] = t.kind
			out["protocol_sessions"] = t.sessions.stats()
		}
	}
	return out
}

func (s *Server) SetIdentityConfig(identity config.Identity) {
	s.multiAgentIdentity = identity.MultiAgent()
	s.agentHeaderNames = nil
	if s.multiAgentIdentity {
		s.agentHeaderNames = identity.HeaderNames()
		return
	}
	s.SetIdentityHeaders(identity.Headers.User, identity.Headers.Email, identity.Headers.Token)
	if identity.JWT.Enabled {
		s.EnableJWTIdentity(identity.JWT.Header)
	}
}

func (s *Server) identityHeaderNames() []string {
	if s.multiAgentIdentity {
		return s.agentHeaderNames
	}
	return []string{s.hdrUser, s.hdrEmail, s.hdrToken, s.hdrJWT}
}

// SetIdentityHeaders overrides the HTTP header names carrying the end-user
// identity (defaults: x-aily-user / x-aily-email / x-aily-token).
func (s *Server) SetIdentityHeaders(user, email, token string) {
	if user != "" {
		s.hdrUser = user
	}
	if email != "" {
		s.hdrEmail = email
	}
	if token != "" {
		s.hdrToken = token
	}
}

// EnableJWTIdentity switches identity intake to the upstream-signed token and
// names the header carrying it (empty keeps the x-aily-jwt default).
func (s *Server) EnableJWTIdentity(header string) {
	s.jwtIdentity = true
	if header != "" {
		s.hdrJWT = header
	}
}

const tenantUnavailableMessage = "Tenant resolution unavailable."

// withTenant wraps a tool handler so it runs against the tenant resolved from
// the request context. The Server is shallow-copied with the tenant's manager,
// client, and session defaults swapped in, keeping the handlers themselves
// tenant-agnostic.
func (s *Server) withTenant(h func(*Server, context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (res *mcp.CallToolResult, err error) {
		ctx, requestIDs := dataagent.WithRequestIDs(ctx)
		rec := s.startToolCall(ctx, req)
		if rec != nil {
			rec.stage, rec.upstream = "validation", requestIDs
			requestIDs.SetLogID(rec.id)
		}
		started := time.Now()
		s.stats.begin(req.Params.Name)
		defer func() {
			if err == nil {
				addUpstreamRequests(res, requestIDs.Snapshot())
			}
			s.stats.end(req.Params.Name, time.Since(started), err != nil, err == nil && res != nil && res.IsError)
			rec.finish(res, err)
			if err != nil && leaseFrom(ctx) != nil {
				res, err = nil, errors.New("tool execution failed")
			}
			// After logging: stamp tool errors with the request id so the
			// caller-visible message links back to the server log.
			rec.tagError(res)
		}()

		rawID, supplied := req.GetArguments()["session_id"]
		switch req.Params.Name {
		case "data_agent_status", "data_agent_wait_result", "data_agent_watch_session", "data_agent_send", "data_agent_result", "data_agent_stop_session", "data_agent_list_files":
			supplied = true
		}
		if supplied {
			id, ok := rawID.(string)
			if !ok || session.ValidateSessionID(id) != nil {
				return mcp.NewToolResultError(session.ErrInvalidSessionID.Error()), nil
			}
		}

		if s.resolve == nil {
			if leaseFrom(ctx) != nil {
				return mcp.NewToolResultError(tenantUnavailableMessage), nil
			}
			if rec != nil {
				rec.stage = "tool"
			}
			return h(s, ctx, req)
		}
		if rec != nil {
			rec.stage = "tenant"
		}
		mgr, client, defaults, err := s.resolve(ctx)
		if err != nil {
			if rec != nil {
				rec.cause = err
			}
			if leaseFrom(ctx) != nil {
				var gatewayErr *dataagent.GatewayError
				if errors.As(err, &gatewayErr) && gatewayErr != nil {
					// Error maps the typed code to a fixed message, unlike Message.
					return mcp.NewToolResultError(gatewayErr.Error()), nil
				}
				return mcp.NewToolResultError(tenantUnavailableMessage), nil
			}
			return mcp.NewToolResultError(err.Error()), nil
		}
		if mgr == nil || client == nil {
			if leaseFrom(ctx) != nil {
				return mcp.NewToolResultError(tenantUnavailableMessage), nil
			}
			if rec != nil {
				rec.stage = "tool"
			}
			return h(s, ctx, req) // local process identity only
		}
		scoped := *s
		scoped.mgr = mgr
		scoped.client = client
		scoped.defaults = defaults
		if rec != nil {
			rec.stage = "tool"
		}
		return h(&scoped, ctx, req)
	}
}

// identityHTTPContext copies unverified transport inputs for the pure
// authentication callback. These values confer no authority: Authenticate must
// install a trusted Principal before dispatch, and tool-time Resolve consumes
// only that verified context.
func (s *Server) identityHTTPContext(ctx context.Context, r *http.Request) context.Context {
	if s.multiAgentIdentity {
		return tenant.WithIdentityHeaders(ctx, r.Header)
	}
	if len(r.Header.Values(s.hdrJWT)) != 0 {
		ctx = tenant.WithJWT(ctx, strings.TrimSpace(r.Header.Get(s.hdrJWT)))
	}
	return tenant.WithIdentity(ctx,
		r.Header.Get(s.hdrUser),
		r.Header.Get(s.hdrEmail),
		r.Header.Get(s.hdrToken),
	)
}

func (s *Server) runStdio(ctx context.Context, input io.Reader, output io.Writer) error {
	stdio := server.NewStdioServer(s.mcp)
	stdio.SetErrorLogger(log.New(stdioLogWriter{}, "", 0))
	if err := stdio.Listen(ctx, input, output); err != nil {
		return &stdioTransportError{cause: err}
	}
	return nil
}

func (s *Server) Run(ctx context.Context) error {
	transport := os.Getenv("MCP_TRANSPORT")
	switch transport {
	case "sse", "streamable-http":
		return s.runHTTP(ctx, transport)
	case "", "stdio":
		return s.runStdio(ctx, os.Stdin, os.Stdout)
	default:
		return fmt.Errorf("unsupported MCP transport")
	}
}

// mcpAddr returns the listen address from MCP_PORT. HTTP transports require
// the host agent/runtime to choose and pass an available port explicitly.
func mcpAddr() (string, error) {
	port := os.Getenv("MCP_PORT")
	if port == "" {
		return "", fmt.Errorf("MCP_PORT must be set for %s transport; choose an available local port in the agent runtime", os.Getenv("MCP_TRANSPORT"))
	}
	return ":" + port, nil
}

// isRemoteTransport reports whether the transport serves callers over the
// network rather than the local process on stdin/stdout.
func isRemoteTransport(transport string) bool {
	return transport == "sse" || transport == "streamable-http"
}

var listWorkspaceDatabasesTool = mcp.NewTool(
	"data_agent_list_workspace_databases",
	mcp.WithDescription("List databases imported into a workspace's Data Agent Data Center. MANDATORY first step before data_agent_create_session — always call this in the same turn. Never create a session from guessed or memorized database parameters."),
	mcp.WithString("workspace_id", mcp.Description("Workspace ID to list databases for. Defaults to the configured workspace. Resolve names to IDs via data_agent_list_workspaces; never pass a workspace name.")),
)

var createSessionTool = mcp.NewTool(
	"data_agent_create_session",
	mcp.WithDescription("Create a Data Agent analysis session. Supports database analysis (database_id) or file analysis (file_id from data_agent_upload_callback). MANDATORY: before calling this tool for database analysis, you MUST call data_agent_list_workspace_databases in this same turn and use its returned values — never guess or reuse database_id/instance_id/engine from memory or prior conversations. Mode selection: quick factual question → mode=lite; deep analysis/report requested → mode=pro (or ultra for the most thorough); unsure → omit mode and the backend decides. For more interaction and back-and-forth conversation, set work_mode=CHAT when creating the session. For pro/ultra mode with auto_confirm=true, only plan/SQL confirmations are handled automatically; web report rendering (ask_report_render) requires explicit user confirmation."),
	mcp.WithString("database_id", mcp.Description("DMS database ID — MUST come from a data_agent_list_workspace_databases call in this turn (required for database analysis, or use file_id for file analysis; not needed when a custom agent supplies the data source)")),
	mcp.WithString("db_name", mcp.Description("Database schema name from data_agent_list_workspace_databases (required for database analysis, unless a custom agent supplies the data source)")),
	mcp.WithString("tables", mcp.Description("Comma-separated table names to analyze (required for database analysis, unless a custom agent supplies the data source)")),
	mcp.WithString("query", mcp.Required(), mcp.Description("Natural language analysis query")),
	mcp.WithString("file_id", mcp.Description("Uploaded file ID from data_agent_upload_callback (alternative to database_id). File analysis defaults to pro mode.")),
	mcp.WithString("file_name", mcp.Description("Original filename (e.g. sales.csv). Required when using file_id.")),
	mcp.WithString("mode", mcp.Description("Session mode tier: auto (default for database — backend decides), lite (quick Q&A, single SQL, ~seconds), pro (deep multi-step analysis with reports, minutes; default for file), ultra (most thorough multi-dimensional insights). Legacy values ASK_DATA/ANALYSIS/INSIGHT are auto-mapped to lite/pro/ultra.")),
	mcp.WithString("work_mode", mcp.Enum("ANALYSIS", "CHAT"), mcp.Description("Interaction mode, independent of mode (auto/lite/pro/ultra). Use CHAT when the user wants more interaction, clarification, and back-and-forth conversation; ANALYSIS is the upstream default. Omit to keep the default. Sent as SessionConfig.WorkMode on the first SendChatMessage; only that first message's configuration takes effect for a session. Does not change auto_confirm.")),
	mcp.WithString("plan_mode", mcp.Description("Plan mode for pro/ultra sessions: 'force' (always generate an execution plan) or 'disable' (skip planning, execute directly). Empty = server default.")),
	mcp.WithBoolean("auto_confirm", mcp.Description("Auto-confirm plans/SQL only (default true); web reports require explicit user confirmation")),
	mcp.WithString("instance_id", mcp.Description("DMS instance ID from data_agent_list_workspace_databases, not from DMS search results")),
	mcp.WithString("instance_name", mcp.Description("Instance resource ID from data_agent_list_workspace_databases.instance_resource_id (e.g. rm-xxx)")),
	mcp.WithString("engine", mcp.Description("Database engine from data_agent_list_workspace_databases.db_type (default mysql)")),
	mcp.WithString("workspace_id", mcp.Description("Workspace ID for team collaboration")),
	mcp.WithString("custom_agent_id", mcp.Description("Custom agent ID. A custom agent carries its own data source, so database_id/db_name/tables and file_id are not required when one is used. Falls back to the identity group default, then the server default.")),
)

var statusTool = mcp.NewTool(
	"data_agent_status",
	mcp.WithDescription("Get current status of a Data Agent session including step progress, waiting state, and confirmations. Pass wait_timeout to block server-side until status changes — eliminates LLM roundtrip cost during polling."),
	mcp.WithString("session_id", mcp.Required(), mcp.Description("Session ID to check")),
	mcp.WithNumber("wait_timeout", mcp.Description("Seconds to block waiting for a status change (0=immediate snapshot). Recommended: 30. Capped server-side (default 55s) so the response beats reverse-proxy read timeouts (nginx default 60s) and MCP transport timeouts. Returns changed=true when status advances, changed=false on timeout. Never call in parallel for the same session.")),
	mcp.WithString("poll_hint", mcp.Description("Caller-supplied differentiation hint to avoid identical consecutive calls. Pass the current step or an incrementing counter (e.g. check-1, check-2). The server ignores this value.")),
)

var waitResultTool = mcp.NewTool(
	"data_agent_wait_result",
	mcp.WithDescription("Block until the session needs LLM attention: completed, error, canceled, or waiting for manual input. Even with auto_confirm=true, human-input requests and ready web-report confirmations (ask_report_render) return waiting_input. Web reports require explicit user confirmation. Returns reason: 'completed'|'error'|'canceled'|'waiting_input'|'timeout'. On reason=timeout the session is still running: report the returned progress (checkpoint_delta, new_conclusions) to the user, then call this tool again with the same session_id. Never call in parallel for the same session."),
	mcp.WithString("session_id", mcp.Required(), mcp.Description("Session ID to wait for")),
	mcp.WithNumber("timeout", mcp.Description("Max seconds to block. Default and ceiling: the server wait cap (55s unless DATA_AGENT_WAIT_CAP overrides it), chosen to finish before nginx default proxy_read_timeout (60s) and MCP client transport timeouts (~120s); larger values are clamped. On reason=timeout just call again.")),
)

var watchSessionTool = mcp.NewTool(
	"data_agent_watch_session",
	mcp.WithDescription("Attach the MCP server to an existing remote Data Agent session and start background SSE monitoring. Returns immediately after the server-side watcher is registered."),
	mcp.WithString("session_id", mcp.Required(), mcp.Description("Existing Data Agent session ID to watch")),
	mcp.WithString("agent_id", mcp.Description("Agent ID for the session. Optional; resolved via DescribeDataAgentSession when omitted.")),
	mcp.WithString("workspace_id", mcp.Description("Workspace ID for the session. Defaults to configured workspace.")),
	mcp.WithString("mode", mcp.Description("Session mode tier (auto/lite/pro/ultra). Optional metadata for follow-up sends; legacy ASK_DATA/ANALYSIS values are auto-mapped.")),
	mcp.WithBoolean("auto_confirm", mcp.Description("Auto-confirm plans/SQL only while watching (default true); web reports require explicit user confirmation")),
)

var sendTool = mcp.NewTool(
	"data_agent_send",
	mcp.WithDescription("Send a message to a Data Agent session: confirm a plan, answer a question, or ask a follow-up. For a ready ask_report_render, send message='confirm' only after explicit user approval to request web report rendering. Works on finished sessions too — the server transparently revives a completed session and the remote session keeps the full conversation context, so pronouns resolve against earlier turns. Prefer this over creating a new session when the user follows up on the same data. After sending, use data_agent_wait_result as usual; each turn appends to conclusions."),
	mcp.WithString("session_id", mcp.Required(), mcp.Description("Target session ID (running, waiting for input, or already completed)")),
	mcp.WithString("message", mcp.Required(), mcp.Description("Message to send")),
)

var resultTool = mcp.NewTool(
	"data_agent_result",
	mcp.WithDescription("Get the analysis result of a Data Agent session. Returns structured JSON metadata (conclusions, artifacts, confirmations) as text, plus any chart images as ImageContent (base64). This is the primary tool for retrieving completed analysis output including visual charts."),
	mcp.WithString("session_id", mcp.Required(), mcp.Description("Session ID to get results for")),
)

var listSessionsTool = mcp.NewTool(
	"data_agent_list_sessions",
	mcp.WithDescription("List Data Agent sessions. By default returns active sessions; set include_history=true to also include completed/errored sessions from disk. Set include_remote=true to also fetch sessions from the server API (required for DataBuddy watcher to discover sessions created by Console/Web UI)."),
	mcp.WithBoolean("include_history", mcp.Description("Include historical sessions persisted on disk (default false)")),
	mcp.WithBoolean("include_remote", mcp.Description("Also fetch sessions from the server API, not just locally tracked ones (default false)")),
	mcp.WithString("workspace_id", mcp.Description("Workspace ID for remote session listing (default: configured workspace)")),
)

var stopSessionTool = mcp.NewTool(
	"data_agent_stop_session",
	mcp.WithDescription("Stop the server-side monitoring (SSE watcher) of a session and release local resources. This does NOT cancel the remote Data Agent session itself; follow-ups via data_agent_send still work later. Only needed when abandoning a session early — completed sessions are cleaned up automatically."),
	mcp.WithString("session_id", mcp.Required(), mcp.Description("Session ID to stop monitoring")),
)

var listFilesTool = mcp.NewTool(
	"data_agent_list_files",
	mcp.WithDescription("List files and reports generated by a Data Agent session. Returns file IDs, names, types, and download URLs."),
	mcp.WithString("session_id", mcp.Required(), mcp.Description("Session ID to list files for")),
	mcp.WithString("category", mcp.Description("File category filter. Usually omit this to get all artifacts (.md/.html reports, .xlsx exports); 'WebReport' matches only interactive web-rendered reports and is often empty")),
)

var listTablesTool = mcp.NewTool(
	"data_agent_list_tables",
	mcp.WithDescription("List all tables in a DMS database (for discovering tables before import). Queries DMS directly, not workspace-scoped."),
	mcp.WithString("database_id", mcp.Required(), mcp.Description("DMS database ID")),
)

var listImportedTablesTool = mcp.NewTool(
	"data_agent_list_imported_tables",
	mcp.WithDescription("List tables already imported into a workspace's Data Center. Only shows tables tagged for that workspace."),
	mcp.WithString("database_id", mcp.Description("DMS database ID. Omit to list imported tables across all databases in the workspace.")),
	mcp.WithString("workspace_id", mcp.Description("Workspace ID to list imported tables for. Defaults to the configured workspace.")),
)

var importDatabaseTool = mcp.NewTool(
	"data_agent_import_database",
	mcp.WithDescription("Import database tables into a Data Agent workspace via DMS TagMetaAsset. Makes tables visible in data_agent_list_workspace_databases for that workspace. Use data_agent_search_dms_databases and data_agent_list_tables to find database_id and table names, then call data_agent_list_workspace_databases before create_session."),
	mcp.WithString("database_id", mcp.Required(), mcp.Description("DMS database ID")),
	mcp.WithString("tables", mcp.Required(), mcp.Description("Comma-separated table names to import (each table tagged as META_TABLE)")),
	mcp.WithString("workspace_id", mcp.Description("Target workspace ID (default: configured workspace)")),
)

var searchInstancesTool = mcp.NewTool(
	"data_agent_search_instances",
	mcp.WithDescription("Search DMS-managed database instances. Use to discover databases not yet in Data Center."),
	mcp.WithString("search_key", mcp.Description("Search keyword (instance name, host, etc.)")),
	mcp.WithString("db_type", mcp.Description("Database type filter (mysql, postgresql, etc.)")),
)

var searchDMSDatabasesTool = mcp.NewTool(
	"data_agent_search_dms_databases",
	mcp.WithDescription("Search DMS-managed databases by schema name for discovery/import only. Do not use returned instance_id for create_session; call data_agent_list_workspace_databases after import and use that row."),
	mcp.WithString("search_key", mcp.Required(), mcp.Description("Database schema name to search")),
)

var listWorkspacesTool = mcp.NewTool(
	"data_agent_list_workspaces",
	mcp.WithDescription("List Data Agent workspaces (collaborative spaces) for the current account. Use this to resolve a workspace display name to its workspace_id; never pass a workspace name as workspace_id."),
	mcp.WithString("type", mcp.Description("Workspace type: MY (default, personal) or ALL (including shared)")),
)

var listAgentsTool = mcp.NewTool(
	"data_agent_list_agents",
	mcp.WithDescription("List custom Data Agent agents with specialized instructions and knowledge bases. Agents belong to a workspace; if the user gives a workspace name, first call data_agent_list_workspaces(type=\"ALL\") and pass the matched workspace_id."),
	mcp.WithString("status", mcp.Description("Agent status filter (default: RELEASED)")),
	mcp.WithString("workspace_id", mcp.Description("Workspace ID returned by data_agent_list_workspaces, not the workspace display name (default: personal workspace)")),
)

var getUploadSignatureTool = mcp.NewTool(
	"data_agent_get_upload_signature",
	mcp.WithDescription("Step 1/2 of file upload: get a pre-signed OSS POST policy for uploading a file (CSV, XLSX, XLS, JSON, TXT) for Data Agent analysis. The caller performs the upload itself: POST multipart/form-data to the returned upload_host with every form_fields entry as a form field, then the file bytes as the final part named 'file' using the returned file_content_type. On HTTP 200, call data_agent_upload_callback with the returned oss_key to obtain the file_id for data_agent_create_session."),
	mcp.WithString("file_name", mcp.Required(), mcp.Description("Bare filename including extension (e.g. sales.csv); no path components")),
	mcp.WithNumber("file_size", mcp.Required(), mcp.Description("File size in bytes; must match the content actually uploaded")),
)

var uploadCallbackTool = mcp.NewTool(
	"data_agent_upload_callback",
	mcp.WithDescription("Step 2/2 of file upload: register a completed OSS upload with the Data Center and get the file_id for data_agent_create_session. Call only after the multipart POST from data_agent_get_upload_signature returned HTTP 200."),
	mcp.WithString("file_name", mcp.Required(), mcp.Description("The same filename passed to data_agent_get_upload_signature")),
	mcp.WithString("oss_key", mcp.Required(), mcp.Description("The oss_key returned by data_agent_get_upload_signature")),
	mcp.WithNumber("file_size", mcp.Required(), mcp.Description("Uploaded file size in bytes")),
)
