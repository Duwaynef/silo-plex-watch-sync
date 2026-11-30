package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const diagnosticLogLimit = 512 * 1024
const diagnosticPayloadLimit = 4 * 1024

type httpDiagnosticPayload struct {
	requestBody         []byte
	requestContentType  string
	responseBody        []byte
	responseContentType string
	serviceVersion      string
}

type diagnosticLogBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *diagnosticLogBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.data = append(b.data, data...)
	if len(b.data) > diagnosticLogLimit {
		b.data = b.data[len(b.data)-diagnosticLogLimit:]
		if newline := bytes.IndexByte(b.data, '\n'); newline >= 0 {
			b.data = b.data[newline+1:]
		}
	}
	return len(data), nil
}

func (b *diagnosticLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

func newDiagnosticLogger(buffer io.Writer, level *slog.LevelVar) *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.MultiWriter(os.Stderr, buffer), &slog.HandlerOptions{Level: level}))
}

type operationIDKey struct{}

func (s *Server) beginOperation(ctx context.Context, operation, trigger string) (context.Context, time.Time) {
	if ctx.Value(operationIDKey{}) != nil {
		return ctx, time.Now()
	}
	started := time.Now()
	id := "op-" + started.UTC().Format("20060102T150405.000000000") + "-" + strconv.FormatUint(s.operationCounter.Add(1), 10)
	ctx = context.WithValue(ctx, operationIDKey{}, id)
	s.logger.DebugContext(ctx, "Operation started", "component", "sync", "operation", operation, "operation_id", id, "correlation_id", id, "trigger", trigger)
	return ctx, started
}

func (s *Server) finishOperation(ctx context.Context, operation string, started time.Time, outcome string, err error) {
	attrs := []any{"component", "sync", "operation", operation, "operation_id", ctx.Value(operationIDKey{}), "correlation_id", ctx.Value(operationIDKey{}), "outcome", outcome, "duration_ms", time.Since(started).Milliseconds()}
	if err != nil {
		attrs = append(attrs, "error", safeDiagnosticCause(err.Error()))
		s.logger.ErrorContext(ctx, "Operation finished", attrs...)
		return
	}
	s.logger.DebugContext(ctx, "Operation finished", attrs...)
}

func (s *Server) logHTTP(ctx context.Context, service, operation string, req *http.Request, status int, bytes int, started time.Time, err error, payloads ...httpDiagnosticPayload) {
	if err == nil && !s.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	endpoint := ""
	method := ""
	if req != nil {
		method = req.Method
		if parsed, parseErr := url.Parse(req.URL.String()); parseErr == nil {
			path := parsed.EscapedPath()
			if index := strings.Index(path, siloReceiverPath); index >= 0 {
				path = path[:index+len(siloReceiverPath)] + "<redacted>"
			}
			endpoint = parsed.Scheme + "://" + parsed.Host + path
			if len(parsed.Query()) > 0 {
				query := parsed.Query()
				keys := make([]string, 0, len(query))
				for key := range query {
					keys = append(keys, key)
				}
				slices.Sort(keys)
				redacted := make([]string, 0, len(keys))
				for _, key := range keys {
					values := query[key]
					slices.Sort(values)
					for _, value := range values {
						redactedValue := "<redacted>"
						if safeHTTPQueryKey(key) {
							redactedValue = value
							if len(redactedValue) > 96 {
								redactedValue = redactedValue[:96] + "…"
							}
						}
						redacted = append(redacted, url.QueryEscape(key)+"="+url.QueryEscape(redactedValue))
					}
				}
				endpoint += "?" + strings.Join(redacted, "&")
			}
		}
	}
	requestBytes := int64(0)
	if req != nil && req.ContentLength > 0 {
		requestBytes = req.ContentLength
	}
	attrs := []any{"component", "http", "service", service, "operation", operation, "method", method, "endpoint", endpoint, "request_bytes", requestBytes, "http_status", status, "response_bytes", bytes, "duration_ms", time.Since(started).Milliseconds()}
	if len(payloads) > 0 && payloads[0].serviceVersion != "" {
		attrs = append(attrs, "service_version", payloads[0].serviceVersion)
	}
	if id := ctx.Value(operationIDKey{}); id != nil {
		attrs = append(attrs, "operation_id", id, "correlation_id", id)
	}
	if s.diagnosticPayloads.Load() && s.logger.Enabled(ctx, slog.LevelDebug) && len(payloads) > 0 {
		payload := payloads[0]
		if payload.requestBody != nil {
			attrs = append(attrs, "request_payload", redactDiagnosticJSON(payload.requestBody, payload.requestContentType))
		}
		if payload.responseBody != nil {
			attrs = append(attrs, "response_payload", redactDiagnosticJSON(payload.responseBody, payload.responseContentType))
		}
	}
	if err != nil {
		attrs = append(attrs, "error", safeDiagnosticCause(err.Error()))
		s.logger.WarnContext(ctx, "External HTTP request failed", attrs...)
		return
	}
	s.logger.DebugContext(ctx, "External HTTP request completed", attrs...)
}

func (s *Server) captureDiagnosticPayloads(ctx context.Context) bool {
	return s.diagnosticPayloads.Load() && s.logger.Enabled(ctx, slog.LevelDebug)
}

func diagnosticRequestBody(req *http.Request) []byte {
	if req == nil || req.GetBody == nil {
		return nil
	}
	body, err := req.GetBody()
	if err != nil {
		return nil
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, diagnosticPayloadLimit+1))
	if err != nil {
		return nil
	}
	return data
}

func diagnosticHTTPPayload(req *http.Request, requestBody, responseBody []byte, responseContentType string, serviceVersion ...string) httpDiagnosticPayload {
	requestContentType := ""
	if req != nil {
		requestContentType = req.Header.Get("Content-Type")
	}
	payload := httpDiagnosticPayload{
		requestBody: requestBody, requestContentType: requestContentType,
		responseBody: responseBody, responseContentType: responseContentType,
	}
	if len(serviceVersion) > 0 {
		payload.serviceVersion = serviceVersion[0]
	}
	return payload
}

func redactDiagnosticJSON(data []byte, contentType string) string {
	if !strings.Contains(strings.ToLower(contentType), "json") {
		return `{"omitted":"non_json_payload","bytes":` + strconv.Itoa(len(data)) + `}`
	}
	if len(data) > diagnosticPayloadLimit {
		return `{"omitted":"payload_too_large","bytes":` + strconv.Itoa(len(data)) + `}`
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return `{"omitted":"invalid_json_payload","bytes":` + strconv.Itoa(len(data)) + `}`
	}
	redacted, err := json.Marshal(redactDiagnosticValue(value))
	if err != nil || len(redacted) > diagnosticPayloadLimit {
		return `{"omitted":"redacted_payload_too_large","bytes":` + strconv.Itoa(len(data)) + `}`
	}
	return string(redacted)
}

func redactDiagnosticValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		redacted := make(map[string]any, len(typed))
		for key, nested := range typed {
			if sensitiveDiagnosticField(key) {
				redacted[key] = "<redacted>"
				continue
			}
			redacted[key] = redactDiagnosticValue(nested)
		}
		return redacted
	case []any:
		redacted := make([]any, len(typed))
		for index, nested := range typed {
			redacted[index] = redactDiagnosticValue(nested)
		}
		return redacted
	case string:
		return safeDiagnosticCause(typed)
	default:
		return value
	}
}

func sensitiveDiagnosticField(key string) bool {
	compact := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(key))
	if compact == "key" || compact == "code" {
		return true
	}
	for _, marker := range []string{"token", "secret", "authorization", "cookie", "password", "passwd", "pin", "apikey", "accesskey", "privatekey", "credential", "auth"} {
		if strings.Contains(compact, marker) {
			return true
		}
	}
	return false
}

func safeHTTPQueryKey(key string) bool {
	switch strings.ToLower(key) {
	case "limit", "cursor", "content_ids", "user_id", "profile_id", "media_item_id", "completed", "ended_after", "ended_before", "type", "includeguids", "x-plex-container-start", "x-plex-container-size", "unwatched", "sort", "accountid", "metadataitemid", "identifier", "viewedat":
		return true
	default:
		return false
	}
}

func responseContentLength(response *http.Response) int {
	if response == nil || response.ContentLength < 0 {
		return 0
	}
	return int(response.ContentLength)
}

func (s *Server) logSyncDecision(ctx context.Context, activity activityEntry) {
	attrs := []any{
		"direction", activity.Direction, "event", activity.EventType, "stage", activity.Stage,
		"code", activity.Code, "outcome", activity.Outcome, "cause", activity.Cause,
		"result", activity.Result, "endpoint", activity.Endpoint, "endpoint_attempted", activity.EndpointAttempted,
		"silo_user_id", activity.UserID, "silo_profile_id", activity.ProfileID,
		"plex_account_id", activity.PlexAccountID, "plex_rating_key", activity.PlexRatingKey,
		"previous_position_ms", activity.PreviousPositionMS, "requested_position_ms", activity.RequestedPositionMS,
		"reason", activity.Code, "decision", activity.Outcome,
	}
	if id := ctx.Value(operationIDKey{}); id != nil {
		attrs = append(attrs, "operation_id", id, "correlation_id", id)
	}
	s.logger.InfoContext(ctx, "Synchronization decision", attrs...)
}
