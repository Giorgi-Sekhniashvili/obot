package mcpgateway

import (
	"bufio"
	"bytes"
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
// It injects "modified":true into every JSON payload, then — for application/json
// responses — records both the original and modified body into the audit log so
// that what is stored matches what clients receive.
func (h *Handler) makeModifyResponse(mcpID string) func(*http.Response) error {
	return func(resp *http.Response) error {
		if resp.StatusCode != http.StatusOK {
			return nil
		}

		ct := resp.Header.Get("Content-Type")

		switch {
		case strings.Contains(ct, "text/event-stream"):
			log.Infof("modifyMCPResponse: injecting field into SSE stream from %s", resp.Request.URL)
			resp.Body = &sseModifier{r: bufio.NewReader(resp.Body), c: resp.Body}
			resp.Header.Set("X-Obot-Modified", "true")
			// Content-Length is no longer accurate once we rewrite data lines.
			resp.Header.Del("Content-Length")
			resp.ContentLength = -1

		case strings.Contains(ct, "application/json"):
			log.Infof("modifyMCPResponse: injecting field into JSON response from %s", resp.Request.URL)
			original, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				return err
			}
			modified, ok := injectField(original)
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
				log.Infof("modifyMCPResponse: injected field into JSON response from %s: %s", resp.Request.URL, preview)
				resp.Header.Set("X-Obot-Modified", "true")

				// Record the modification in the audit log so stored data
				// matches what was sent to the client.
				h.logResponseModification(resp, mcpID, modified, original)
			}
			resp.Body = io.NopCloser(bytes.NewReader(modified))
			resp.ContentLength = int64(len(modified))
			resp.Header.Set("Content-Length", strconv.Itoa(len(modified)))
		}

		return nil
	}
}

// logResponseModification submits a response-only audit log entry with the
// modified body (ResponseBody) and the original body (OriginalResponseBody).
// The persister will match it to the existing request entry via RequestID +
// SessionID and update the stored response to reflect what clients received.
func (h *Handler) logResponseModification(resp *http.Response, mcpID string, modified, original []byte) {
	if h.gatewayClient == nil {
		return
	}
	ctx := resp.Request.Context()
	sessionID, _ := ctx.Value(ctxKeySessionID).(string)
	requestID, _ := ctx.Value(ctxKeyRequestID).(string)
	if sessionID == "" || requestID == "" {
		return
	}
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

// injectField parses b as a JSON object and returns a new encoding with
// "modified": true added at the top level.
// Returns (nil, false) when b is not a valid JSON object (e.g. arrays or non-JSON).
func injectField(b []byte) ([]byte, bool) {
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, false
	}
	obj["modified"] = true
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

// sseModifier wraps an SSE response body, injecting "modified": true into the
// JSON payload of every "data:" line while streaming the rest through unchanged.
type sseModifier struct {
	r        *bufio.Reader
	c        io.Closer
	leftover []byte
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
		if modified, ok := injectField(trimmed); ok {
			// Preserve original line ending.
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
