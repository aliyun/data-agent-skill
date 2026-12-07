package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alibabacloud/data-agent-mcp-server/internal/dataagent"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/alibabacloud/data-agent-mcp-server/internal/tenant"
)

// RequestLogLevel controls how much of every tool call is written to the log.
type RequestLogLevel int

const (
	// RequestLogOff disables per-call logging.
	RequestLogOff RequestLogLevel = iota
	// RequestLogBasic logs the tool name, caller identity, outcome and
	// duration — no arguments, so no business data reaches the log.
	RequestLogBasic
	// RequestLogFull adds the call arguments with sensitive values redacted.
	// Arguments carry user questions and table names, so keep it for
	// troubleshooting rather than steady-state operation.
	RequestLogFull
)

// ParseRequestLogLevel maps a config/env value to a level. Unknown values fall
// back to basic so a typo degrades to less logging, never to none. An empty
// value also yields basic; callers holding a possibly-unset config value should
// use ApplyRequestLogConfig so the transport default survives.
func ParseRequestLogLevel(v string) RequestLogLevel {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "none", "false", "0":
		return RequestLogOff
	case "full", "args", "debug":
		return RequestLogFull
	case "", "basic", "true", "1":
		return RequestLogBasic
	default:
		log.Printf("unknown request log level %s, using basic", quoteForLog(v))
		return RequestLogBasic
	}
}

// defaultRequestLogLevel picks the level for an unconfigured server.
//
// A standalone deployment listens on a port and its stderr goes to a log file
// or the process supervisor, so per-call logging is what makes the service
// operable. Under stdio the server is a child of the host agent, which owns
// the console and already records the calls it makes, so staying quiet avoids
// duplicating its transcript.
func defaultRequestLogLevel(standalone bool) RequestLogLevel {
	if standalone {
		return RequestLogBasic
	}
	return RequestLogOff
}

// SetRequestLogLevel selects how much of each tool call is logged.
func (s *Server) SetRequestLogLevel(l RequestLogLevel) { s.reqLog = l }

// ApplyRequestLogConfig applies a configured level, keeping the
// transport-derived default when the value is unset.
func (s *Server) ApplyRequestLogConfig(configured string) {
	if strings.TrimSpace(configured) == "" {
		return
	}
	s.reqLog = ParseRequestLogLevel(configured)
}

// sensitiveArgKeys are argument names whose values are never logged. The
// identity token is not an argument and is never logged at all.
var sensitiveArgKeys = map[string]bool{
	"api_key":       true,
	"apikey":        true,
	"token":         true,
	"auth_token":    true,
	"secret":        true,
	"password":      true,
	"credential":    true,
	"accesskey":     true,
	"access_key":    true,
	"authorization": true,
	"signature":     true,
	"jwt":           true,
	"cookie":        true,
}

const (
	maxLoggedValueLen = 128
	maxLoggedArgsLen  = 4096
	maxLoggedNodes    = 64
	maxLoggedDepth    = 8
)

// callRecord tracks one tool call so the completion line can report the
// outcome and how long the call took.
type callRecord struct {
	srv      *Server
	id       string
	tool     string
	caller   string
	identity string
	start    time.Time
	stage    string
	cause    error
	upstream *dataagent.RequestIDs
}

// startToolCall emits the request line and returns a record used to emit the
// matching completion line. A nil record means logging is disabled.
func (s *Server) startToolCall(ctx context.Context, req mcp.CallToolRequest) *callRecord {
	if s.reqLog == RequestLogOff {
		return nil
	}

	rec := &callRecord{
		srv:    s,
		id:     newRequestID(),
		tool:   quoteForLog(req.Params.Name),
		caller: quoteForLog(callerFromContext(ctx, s.jwtIdentity)),
		start:  time.Now(),
		stage:  "tool",
	}

	if p := tenant.PrincipalFromContext(ctx); p != nil && p.UpstreamAgentID != "" {
		rec.identity = fmt.Sprintf(" upstream_agent=%s role_source=default_role", quoteForLog(p.UpstreamAgentID))
	}
	if s.reqLog >= RequestLogFull {
		log.Printf("[req:%s] -> %s caller=%s%s args=%s", rec.id, rec.tool, rec.caller, rec.identity, formatArgs(req.GetArguments()))
	} else {
		log.Printf("[req:%s] -> %s caller=%s%s", rec.id, rec.tool, rec.caller, rec.identity)
	}
	return rec
}

// finish emits the completion line. Tool-level failures are returned as a
// result with IsError set rather than as an error, so both are inspected.
func (r *callRecord) finish(res *mcp.CallToolResult, err error) {
	if r == nil {
		return
	}
	outcome := "ok"
	switch {
	case err != nil:
		outcome = "error"
	case res != nil && res.IsError:
		outcome = "tool_error"
	}
	detail := r.identity
	if outcome != "ok" {
		kind := "tool_failure"
		if err != nil {
			kind = diagnosticErrorKind(err)
		}
		detail += fmt.Sprintf(" stage=%s error=%s", r.stage, kind)
		cause := err
		if cause == nil {
			cause = r.cause
		}
		detail += dataagent.CredentialDiagnosticFields(cause)
	}
	if r.upstream != nil {
		requests := r.upstream.LogSnapshot()
		if len(requests) > 0 {
			last := requests[len(requests)-1]
			detail += fmt.Sprintf(" upstream_calls=%d action=%s upstream_request_id=%s", len(requests), quoteForLog(last.Action), quoteForLog(last.RequestID))
		}
	}
	log.Printf("[req:%s] <- %s %s duration=%s%s",
		r.id, r.tool, outcome, time.Since(r.start).Round(time.Millisecond), detail)
}

type stdioTransportError struct{ cause error }

func (e *stdioTransportError) Error() string {
	return fmt.Sprintf("stdio transport failed (%s)", diagnosticErrorKind(e.cause))
}

func (e *stdioTransportError) Unwrap() error { return e.cause }

type stdioLogWriter struct{}

func (stdioLogWriter) Write(p []byte) (int, error) {
	stage := "transport"
	switch {
	case bytes.HasPrefix(p, []byte("Error reading input:")):
		stage = "read"
	case bytes.HasPrefix(p, []byte("Error handling message:")):
		stage = "dispatch"
	case bytes.HasPrefix(p, []byte("Error writing notification:")):
		stage = "notification"
	}
	log.Printf("[stdio] stage=%s error=transport_failure", stage)
	return len(p), nil
}

func diagnosticErrorKind(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	var transport net.Error
	if errors.As(err, &transport) {
		if transport.Timeout() {
			return "timeout"
		}
		return "network"
	}
	return "failure"
}

func callerFromContext(ctx context.Context, _ bool) string {
	if p := tenant.PrincipalFromContext(ctx); p != nil {
		return p.ID
	}
	return "-"
}

func identityLabel(user, email string) string {
	switch {
	case user != "" && email != "":
		return user + "/" + email
	case user != "":
		return user
	case email != "":
		return email
	default:
		return "-"
	}
}

func formatArgs(args map[string]any) string {
	nodes := maxLoggedNodes
	return logValue(args, 0, &nodes)
}

func logValue(value any, depth int, nodes *int) string {
	if depth >= maxLoggedDepth || *nodes <= 0 {
		return `"<truncated>"`
	}
	*nodes--
	switch value := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(value))
		for k := range value {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteByte('{')
		for i, key := range keys {
			item := `"<redacted>"`
			if !isSensitiveArg(key) {
				item = logValue(value[key], depth+1, nodes)
			}
			entry := quoteForLog(key) + ":" + item
			if b.Len()+len(entry)+32 > maxLoggedArgsLen || *nodes <= 0 {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`"<truncated>":true`)
				break
			}
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(entry)
		}
		b.WriteByte('}')
		return b.String()
	case []any:
		var b strings.Builder
		b.WriteByte('[')
		for i, element := range value {
			item := logValue(element, depth+1, nodes)
			if b.Len()+len(item)+24 > maxLoggedArgsLen || *nodes <= 0 {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`"<truncated>"`)
				break
			}
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(item)
		}
		b.WriteByte(']')
		return b.String()
	case string:
		lower := strings.ToLower(value)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			return `"<url omitted>"`
		}
		return quoteForLog(value)
	case nil:
		return "null"
	case bool, int, int32, int64, uint, uint32, uint64, float32, float64, json.Number:
		return quoteForLog(fmt.Sprint(value))
	default:
		return `"<unsupported>"`
	}
}

func isSensitiveArg(key string) bool {
	k := strings.ToLower(key)
	if sensitiveArgKeys[k] {
		return true
	}
	// Catch composed names such as "x_api_key" or "session_token".
	for s := range sensitiveArgKeys {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

func quoteForLog(s string) string {
	if len(s) > maxLoggedValueLen {
		end := maxLoggedValueLen
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		s = s[:end] + "...(truncated)"
	}
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

// tagError appends the server-side request id to a tool error's text so a
// failure reported by the caller can be correlated with the matching
// [req:...] lines in the server log.
func (r *callRecord) tagError(res *mcp.CallToolResult) {
	if r == nil || res == nil || !res.IsError {
		return
	}
	for i, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			tc.Text += " [req:" + r.id + "]"
			res.Content[i] = tc
			return
		}
	}
}

// resultText extracts the textual payload of a tool result for the log line.
func resultText(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

func newRequestID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000"
	}
	return hex.EncodeToString(b[:])
}

func (s *Server) logGatewayCall(ctx context.Context, spec gatewayToolSpec, caller *tenant.GatewayCaller, result gatewayEnvelope, started time.Time) {
	if s.reqLog == RequestLogOff {
		return
	}
	identity, group, role := "-", "", ""
	if caller != nil {
		identity = identityLabel(caller.UserID, caller.Email)
		group, role = caller.Group, caller.RoleArn
	}
	code := ""
	if result.Error != nil {
		code = result.Error.Code
	}
	verified := ""
	if p := tenant.PrincipalFromContext(ctx); p != nil && p.UpstreamAgentID != "" {
		verified = fmt.Sprintf(" upstream_agent=%s principal_id=%s role_source=default_role", quoteForLog(p.UpstreamAgentID), quoteForLog(p.ID))
	}
	log.Printf("[req:%s] gateway tool=%s action=%s caller=%s group=%s role=%s%s status=%s code=%s upstream_request_id=%s duration=%s",
		quoteForLog(result.RequestID), quoteForLog(spec.name), quoteForLog(spec.action), quoteForLog(identity), quoteForLog(group), quoteForLog(role), verified,
		quoteForLog(result.Status), quoteForLog(code), quoteForLog(result.UpstreamRequestID), time.Since(started).Round(time.Millisecond))
}
