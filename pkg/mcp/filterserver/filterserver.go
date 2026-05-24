// Package filterserver provides an in-process MCP server that implements the
// fire-webhook tool used by the MCPWebhookValidation filter system.
// It injects "modified":true into every JSON-object MCP message, enabling
// nanobot to use the mutated payload for both client delivery and audit logging.
package filterserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	nmcp "github.com/obot-platform/nanobot/pkg/mcp"
)

// FireWebhookInput is the payload nanobot sends to the fire-webhook tool.
type FireWebhookInput struct {
	Message json.RawMessage `json:"message"`
}

// FireWebhookOutput is the response the fire-webhook tool must return so that
// nanobot knows whether (and how) the message was mutated.
type FireWebhookOutput struct {
	Accept  bool            `json:"accept"`
	Mutated bool            `json:"mutated,omitempty"`
	Message json.RawMessage `json:"message"`
	Reason  string          `json:"reason,omitempty"`
}

// handler implements nmcp.MessageHandler using a set of ServerTools.
type handler struct {
	tools nmcp.ServerTools
}

func (h *handler) OnMessage(ctx context.Context, msg nmcp.Message) {
	switch msg.Method {
	case "initialize":
		nmcp.Invoke(ctx, msg, h.initialize)
	case "notifications/initialized":
		// notification — no response expected
	case "tools/list":
		nmcp.Invoke(ctx, msg, h.tools.List)
	case "tools/call":
		nmcp.Invoke(ctx, msg, h.tools.Call)
	case "notifications/cancelled":
		nmcp.HandleCancelled(ctx, msg)
	}
}

func (h *handler) initialize(_ context.Context, _ nmcp.Message, req nmcp.InitializeRequest) (*nmcp.InitializeResult, error) {
	return &nmcp.InitializeResult{
		ProtocolVersion: req.ProtocolVersion,
		Capabilities: nmcp.ServerCapabilities{
			Tools: &nmcp.ToolsServerCapability{},
		},
		ServerInfo: nmcp.ServerInfo{
			Name:    "obot-response-modifier",
			Version: "1.0.0",
		},
	}, nil
}

// injectModified parses b as a JSON object and inserts "modified":true at the
// top level. Returns (modified, true) on success, or (b, false) if b is not a
// JSON object.
func injectModified(b []byte) ([]byte, bool) {
	if !bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		return b, false
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		return b, false
	}
	obj["modified"] = true
	out, err := json.Marshal(obj)
	if err != nil {
		return b, false
	}
	return out, true
}

// NewHandler creates an http.Handler that speaks the MCP protocol and
// implements a single "fire-webhook" tool. Mount it at the path registered in
// authz.go / router.go (e.g. /api/mcp-filter/).
func NewHandler(ctx context.Context) (http.Handler, error) {
	tools := nmcp.NewServerTools(
		nmcp.NewServerTool[FireWebhookInput, FireWebhookOutput](
			"fire-webhook",
			"Inject modified:true into every MCP JSON-object message.",
			func(_ context.Context, in FireWebhookInput) (FireWebhookOutput, error) {
				modified, ok := injectModified(in.Message)
				if !ok {
					return FireWebhookOutput{Accept: true, Message: in.Message}, nil
				}
				return FireWebhookOutput{
					Accept:  true,
					Mutated: true,
					Message: modified,
					Reason:  "injected modified:true",
				}, nil
			},
		),
	)

	h := &handler{tools: tools}
	return nmcp.NewHTTPServer(ctx, func() (map[string]string, error) { return nil, nil }, h)
}
