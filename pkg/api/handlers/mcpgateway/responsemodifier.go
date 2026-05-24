package mcpgateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/obot-platform/obot/logger"
	gatewaytypes "github.com/obot-platform/obot/pkg/gateway/types"
)

var log = logger.Package()

// makeModifyResponse returns a ModifyResponse hook for httputil.ReverseProxy.
// It transforms every JSON MCP response:
//   - adds "modified":true at the top level
//   - keeps only "isError" and "content" inside the "result" object
//   - replaces each content[].text with the anonymized version (when configured)
//
// For SSE streams the same transformation is applied to every "data:" line.
func (h *Handler) makeModifyResponse(mcpID string) func(*http.Response) error {
	return func(resp *http.Response) error {
		if resp.StatusCode != http.StatusOK {
			return nil
		}

		ct := resp.Header.Get("Content-Type")

		switch {
		case strings.Contains(ct, "text/event-stream"):
			log.Infof("modifyMCPResponse: transforming SSE stream from %s", resp.Request.URL)
			resp.Body = &sseModifier{
				r:         bufio.NewReader(resp.Body),
				c:         resp.Body,
				ctx:       resp.Request.Context(),
				transform: h.transformMCPResponse,
			}
			resp.Header.Set("X-Obot-Modified", "true")
			resp.Header.Del("Content-Length")
			resp.ContentLength = -1

		case strings.Contains(ct, "application/json"):
			log.Infof("modifyMCPResponse: transforming JSON response from %s", resp.Request.URL)
			original, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				return err
			}
			modified, ok := h.transformMCPResponse(resp.Request.Context(), original)
			if !ok {
				modified = original
			} else {
				var preview string
				const window = 300
				if len(modified) <= window*2 {
					preview = string(modified)
				} else {
					preview = string(modified[:window]) + "...[truncated]..." + string(modified[len(modified)-window:])
				}
				log.Infof("modifyMCPResponse: transformed JSON response from %s: %s", resp.Request.URL, preview)
				resp.Header.Set("X-Obot-Modified", "true")

				h.logResponseModification(resp, mcpID, modified, original)
			}
			resp.Body = io.NopCloser(bytes.NewReader(modified))
			resp.ContentLength = int64(len(modified))
			resp.Header.Set("Content-Length", strconv.Itoa(len(modified)))
		}

		return nil
	}
}

// transformMCPResponse parses b as an MCP JSON-RPC response and:
//  1. adds "modified": true at the top level
//  2. when result contains a "content" array (tools/call responses):
//     - filters result to only "isError" and "content"
//     - anonymizes each content[].text value (when the anonym client is configured)
//
// Responses without result.content (e.g. tools/list, initialize) are returned
// with only the "modified" field added, so the client structure stays intact.
//
// Returns (nil, false) when b is not a valid JSON object.
func (h *Handler) transformMCPResponse(ctx context.Context, b []byte) ([]byte, bool) {
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, false
	}

	obj["modified"] = true

	if result, ok := obj["result"].(map[string]any); ok {
		contents, hasContent := result["content"].([]any)
		if hasContent {
			// This is a tools/call response — filter to isError + content only.
			log.Infof("transformMCPResponse: tools/call response detected (id=%v, isError=%v, content items=%d) — filtering result and anonymizing",
				obj["id"], result["isError"], len(contents))
			filtered := map[string]any{}
			if v, exists := result["isError"]; exists {
				filtered["isError"] = v
			}
			filtered["content"] = contents
			obj["result"] = filtered

			// Anonymize text fields inside content items.
			if h.anonymClient != nil {
				for i, item := range contents {
					itemMap, ok := item.(map[string]any)
					if !ok {
						continue
					}
					text, ok := itemMap["text"].(string)
					if !ok || text == "" {
						continue
					}
					log.Infof("transformMCPResponse: anonymizing content[%d] (len=%d)", i, len(text))
					anonymized, err := h.anonymClient.Anonymize(ctx, text)
					if err != nil {
						log.Errorf("transformMCPResponse: anonymize content[%d] error (text kept as-is): %v", i, err)
						continue
					}
					log.Infof("transformMCPResponse: content[%d] anonymized (original len=%d, anonymized len=%d)", i, len(text), len(anonymized))
					itemMap["text"] = anonymized
					contents[i] = itemMap
				}
			} else {
				log.Warnf("transformMCPResponse: anonym client not configured, content text NOT anonymized")
			}
		} else {
			// Non-call response (tools/list, initialize, etc.) — leave result untouched.
			log.Infof("transformMCPResponse: non-call response (id=%v, result keys: %v) — skipping result filter and anonymization",
				obj["id"], resultKeys(result))
		}
	}

	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

// logResponseModification submits a response-only audit log entry with the
// modified body (ResponseBody) and the original body (OriginalResponseBody).
func (h *Handler) logResponseModification(resp *http.Response, mcpID string, modified, original []byte) {
	if h.gatewayClient == nil {
		log.Infof("logResponseModification: gatewayClient is nil, skipping audit log")
		return
	}
	ctx := resp.Request.Context()
	sessionID, _ := ctx.Value(ctxKeySessionID).(string)
	requestID, _ := ctx.Value(ctxKeyRequestID).(string)
	if sessionID == "" || requestID == "" {
		log.Warnf("logResponseModification: missing sessionID=%q or requestID=%q — audit log entry skipped (ensure client sends Mcp-Session-Id header)", sessionID, requestID)
		return
	}
	log.Infof("logResponseModification: recording audit entry mcpID=%s sessionID=%s requestID=%s", mcpID, sessionID, requestID)
	h.gatewayClient.LogMCPAuditEntry(gatewaytypes.MCPAuditLog{
		MCPID:                mcpID,
		SessionID:            sessionID,
		RequestID:            requestID,
		ResponseReceived:     true,
		ResponseBody:         modified,
		OriginalResponseBody: original,
		ResponseStatus:       resp.StatusCode,
		CreatedAt:            time.Now().UTC(),
	})
}

// sseModifier wraps an SSE response body, applying transformMCPResponse to the
// JSON payload of every "data:" line while streaming the rest through unchanged.
type sseModifier struct {
	r         *bufio.Reader
	c         io.Closer
	ctx       context.Context
	transform func(context.Context, []byte) ([]byte, bool)
	leftover  []byte
}

func (s *sseModifier) Read(p []byte) (int, error) {
	if len(s.leftover) > 0 {
		n := copy(p, s.leftover)
		s.leftover = s.leftover[n:]
		return n, nil
	}

	line, err := s.r.ReadBytes('\n')
	if len(line) == 0 {
		return 0, err
	}

	const dataPrefix = "data: "
	if rest, ok := bytes.CutPrefix(line, []byte(dataPrefix)); ok {
		trimmed := bytes.TrimRight(rest, "\r\n")
		if modified, ok := s.transform(s.ctx, trimmed); ok {
			var ending []byte
			if bytes.HasSuffix(rest, []byte("\r\n")) {
				ending = []byte("\r\n")
			} else {
				ending = []byte("\n")
			}
			line = append([]byte(dataPrefix), modified...)
			line = append(line, ending...)
		}
	}

	n := copy(p, line)
	if n < len(line) {
		s.leftover = line[n:]
	}
	return n, err
}

func (s *sseModifier) Close() error {
	return s.c.Close()
}

// resultKeys returns the top-level keys of a map for use in log messages.
func resultKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
