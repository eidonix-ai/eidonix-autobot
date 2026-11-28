package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestExtraContentThoughtSignatureRoundTrip verifies that provider extensions such as Gemini's
// extra_content.google.thought_signature on tool calls and assistant messages survive parsing,
// conversation persistence, and subsequent request serialization verbatim, while staying omitted
// when a provider does not send them.
func TestExtraContentThoughtSignatureRoundTrip(t *testing.T) {
	var seenBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenBodies = append(seenBodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		if len(seenBodies) == 1 {
			io.WriteString(w, `{
				"choices": [{
					"message": {
						"role": "assistant",
						"content": "",
						"extra_content": {"google": {"thought_signature": "msg-sig-1"}},
						"tool_calls": [{
							"id": "call_1",
							"type": "function",
							"function": {"name": "ping", "arguments": "{}"},
							"extra_content": {"google": {"thought_signature": "tc-sig-1"}}
						}]
					}
				}],
				"usage": {"prompt_tokens": 10, "completion_tokens": 5}
			}`)
			return
		}
		io.WriteString(w, `{
			"choices": [{
				"message": {
					"role": "assistant",
					"content": "",
					"tool_calls": [{
						"id": "call_2",
						"type": "function",
						"function": {"name": "finish", "arguments": "{\"status\":\"met\",\"report\":\"done\"}"}
					}]
				}
			}],
			"usage": {"prompt_tokens": 20, "completion_tokens": 5}
		}`)
	}))
	defer srv.Close()

	m := &OpenAI{Endpoint: srv.URL, Model: "gemini-4-neon", HTTP: srv.Client()}
	tools := []Tool{{
		Spec: ToolSpec{Name: "ping", Description: "ping", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)},
		Run:  func(context.Context, json.RawMessage) (string, error) { return "pong", nil },
	}}
	conv := NewConversation("gemini-4-neon", 1, "sys", tools)
	tr := Run(context.Background(), Config{Model: m, Task: "do ping", Goal: "pinged", Tools: tools, MaxTurns: 4}, conv)
	if tr.Outcome != Met || tr.Report != "done" {
		t.Fatalf("outcome=%s report=%q err=%q", tr.Outcome, tr.Report, tr.Error)
	}
	if len(seenBodies) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(seenBodies))
	}
	// Turn 1 request (user message only) must not emit empty extra_content fields.
	if strings.Contains(seenBodies[0], "extra_content") {
		t.Fatalf("turn 1 unexpectedly contained extra_content: %s", seenBodies[0])
	}
	// Turn 2 request must echo both assistant-level and tool_call-level thought_signature verbatim.
	if !strings.Contains(seenBodies[1], `"thought_signature":"tc-sig-1"`) || !strings.Contains(seenBodies[1], `"thought_signature":"msg-sig-1"`) {
		t.Fatalf("turn 2 dropped extra_content thought_signature: %s", seenBodies[1])
	}
}
