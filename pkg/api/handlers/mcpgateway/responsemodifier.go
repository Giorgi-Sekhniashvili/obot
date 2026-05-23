package mcpgateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/obot-platform/obot/logger"
)

var log = logger.Package()

// modifyMCPResponse is a ModifyResponse hook for httputil.ReverseProxy that injects
// "modified": true into every JSON payload returned by an MCP server.
// It handles both plain application/json bodies and text/event-stream (SSE) streams
// where each data line carries a JSON object.
func modifyMCPResponse(resp *http.Response) error {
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
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		modified, ok := injectField(body)
		if !ok {
			modified = body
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
		}
		resp.Body = io.NopCloser(bytes.NewReader(modified))
		resp.ContentLength = int64(len(modified))
		resp.Header.Set("Content-Length", strconv.Itoa(len(modified)))
	}

	return nil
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
