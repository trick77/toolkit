package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// clientCap is what a client such as loom takes for one reply.
const clientCap = 4 << 20

func replyOf(t *testing.T, res Result) (rpcReply, string) {
	t.Helper()
	h := New(Server{Name: "t", Tools: []Tool{{Name: "x", Run: func(context.Context, json.RawMessage) Result { return res }}}})
	_, r, raw := call(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x"}}`, nil)
	return r, raw
}

// The budgets bound what is sent: JSON writes a "<" as six bytes, base64 makes
// a third more of an image or a binary file.
func TestHandler_defaultBudgetsHoldTheClientCap(t *testing.T) {
	text := strings.Repeat("<a>\n", defaultMaxTextBytes)
	for name, res := range map[string]Result{
		"escaped text file": {Text: text, Files: []File{{Name: "a.svg", MimeType: "image/svg+xml", Text: strings.Repeat("<", 1<<20)}}},
		"image":             {Text: text, Images: []Image{{MimeType: "image/png", Data: make([]byte, 3<<20)}}},
		"binary file":       {Text: text, Files: []File{{Name: "a.pdf", MimeType: "application/pdf", Data: make([]byte, 3<<20)}}},
	} {
		r, raw := replyOf(t, res)
		if len(raw) > clientCap {
			t.Errorf("%s: reply of %d bytes", name, len(raw))
		}
		if !strings.Contains(toolText(t, r), "(too large)") {
			t.Errorf("%s: left out without a note", name)
		}
	}
	res := Result{Text: text, Images: []Image{{MimeType: "image/png", Data: make([]byte, defaultMediaBytes)}},
		Structured: map[string]any{"k": strings.Repeat("x", maxStructuredBytes-2)}}
	r, raw := replyOf(t, res)
	if content, _ := r.Result["content"].([]any); len(content) != 2 || len(raw) > clientCap {
		t.Errorf("a full image budget: %d blocks, %d bytes", len(content), len(raw))
	}
}

// MCP wants an object: a client may refuse the whole list over one null.
func TestHandler_toolWithoutSchemaListsAnObject(t *testing.T) {
	h := New(Server{Name: "t", Tools: []Tool{{Name: "none"}, {Name: "nil props", Schema: ObjectSchema(nil)}}})
	_, r, _ := call(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	for _, def := range r.Result["tools"].([]any) {
		tool := def.(map[string]any)
		schema, _ := tool["inputSchema"].(map[string]any)
		if props, ok := schema["properties"].(map[string]any); schema["type"] != "object" || !ok || len(props) != 0 {
			t.Errorf("%s: inputSchema = %v", tool["name"], tool["inputSchema"])
		}
	}
}
