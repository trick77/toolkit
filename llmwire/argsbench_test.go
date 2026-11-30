package llmwire

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// argsTotal is the size of the tool-call argument the benchmarks stream: a
// whole file as an argument, in the 5-character pieces a faked or token-sized
// stream delivers.
const (
	argsTotal = 1 << 20
	argsPiece = "aaaaa"
)

// chatArgsBody is a Chat Completions stream carrying one tool call whose
// arguments arrive in argsPiece fragments.
func chatArgsBody() string {
	var b strings.Builder
	b.WriteString(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write","arguments":""}}]}}]}` + "\n\n")
	frame := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"` + argsPiece + `"}}]}}]}` + "\n\n"
	for range argsTotal / len(argsPiece) {
		b.WriteString(frame)
	}
	b.WriteString(`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n")
	b.WriteString(doneFrame + "\n\n")
	return b.String()
}

// responsesArgsBody is the Responses equivalent, ending without
// response.completed so the result is the one the deltas assembled.
func responsesArgsBody() string {
	var b strings.Builder
	b.WriteString(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"write"}}` + "\n\n")
	frame := `data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"` + argsPiece + `"}` + "\n\n"
	for range argsTotal / len(argsPiece) {
		b.WriteString(frame)
	}
	return b.String()
}

func runChatArgs(tb testing.TB, body string) StreamResult {
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := newStallGuard(cancel, time.Hour, stallHeaders)
	defer guard.stop()
	res, _, err := readStream(strings.NewReader(body), guard, streamBounds{idle: time.Hour}, nil, Redact, false, time.Now, time.Now())
	if err != nil {
		tb.Fatalf("readStream: %v", err)
	}
	return res
}

func runResponsesArgs(tb testing.TB, body string) StreamResult {
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := newStallGuard(cancel, time.Hour, stallHeaders)
	defer guard.stop()
	res, err := readResponsesStream(strings.NewReader(body), guard, streamBounds{idle: time.Hour}, nil, Redact, time.Now, time.Now())
	if !errors.Is(err, ErrMalformedResponse) {
		tb.Fatalf("readResponsesStream: %v", err)
	}
	return res
}

// The assembled argument is whole whichever reader built it.
func TestLargeStreamedArguments(t *testing.T) {
	want := strings.Repeat(argsPiece, argsTotal/len(argsPiece))
	for name, res := range map[string]StreamResult{
		"chat":      runChatArgs(t, chatArgsBody()),
		"responses": runResponsesArgs(t, responsesArgsBody()),
	} {
		if len(res.ToolCalls) != 1 {
			t.Fatalf("%s: %d calls, want 1", name, len(res.ToolCalls))
		}
		if got := res.ToolCalls[0].Arguments; got != want {
			t.Fatalf("%s: arguments %d bytes, want %d", name, len(got), len(want))
		}
	}
}

func BenchmarkChatStreamArguments(b *testing.B) {
	body := chatArgsBody()
	for b.Loop() {
		runChatArgs(b, body)
	}
}

func BenchmarkResponsesStreamArguments(b *testing.B) {
	body := responsesArgsBody()
	for b.Loop() {
		runResponsesArgs(b, body)
	}
}
