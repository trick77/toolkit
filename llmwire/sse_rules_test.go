package llmwire

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The transport rules readStream pins for Chat, held to the Responses and
// Messages readers too: the tool-call widening of the idle bound, comments and
// blank lines not re-arming the guard, the byte count, the line cap, and CRLF.

// sseReader runs one protocol's reader over a raw body under a guard that
// never fires, so the parse alone is asserted.
type sseReader func(t *testing.T, body string) (StreamResult, error)

func readResponsesBody(t *testing.T, body string) (StreamResult, error) {
	t.Helper()
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := newStallGuard(cancel, time.Hour, stallHeaders)
	defer guard.stop()
	return readResponsesStream(strings.NewReader(body), guard, streamBounds{idle: time.Hour}, nil, Redact, time.Now, time.Now())
}

func readMessagesBody(t *testing.T, body string) (StreamResult, error) {
	t.Helper()
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := newStallGuard(cancel, time.Hour, stallHeaders)
	defer guard.stop()
	return readMessagesStream(strings.NewReader(body), guard, streamBounds{idle: time.Hour}, nil, Redact, time.Now, time.Now())
}

// sseBody joins lines the way sseServer sends them.
func sseBody(lines []string) string {
	return strings.Join(lines, "\n\n") + "\n\n"
}

// collectStream drains one ChatStream and returns its result and error.
func collectStream(t *testing.T, c *Client, req ChatRequest) (StreamResult, error) {
	t.Helper()
	s, _, err := c.ChatStream(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	defer func() { _ = s.Close() }()
	return s.Collect(nil)
}

// A gap longer than the idle bound but shorter than ToolCallIdleTimeout is a
// stall before the tool call starts and not after it.
func TestToolCallIdleTimeout_ResponsesAndMessages(t *testing.T) {
	for name, tc := range map[string]struct {
		lines     []string
		req       func(...Message) ChatRequest
		toolStart int // index of the frame that starts the tool call
	}{
		"responses": {solStream, solRequest, 1},
		"messages":  {opusStream, opusRequest, 9},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// After the tool call starts, without the bound: a stall.
				pauseInCall := reply{pauseAfter: tc.toolStart, pause: 1500 * time.Millisecond}
				c := bubbleStream(t, 500*time.Millisecond, tc.lines, pauseInCall)
				if _, err := collectStream(t, c, tc.req(User("weather?"))); !errors.Is(err, ErrStreamIdle) {
					t.Fatalf("without the bound: err = %v, want ErrStreamIdle", err)
				}

				// The same silence with the wider one: not a stall.
				c = bubbleStream(t, 500*time.Millisecond, tc.lines, pauseInCall)
				req := tc.req(User("weather?"))
				req.ToolCallIdleTimeout = 10 * time.Second
				res, err := collectStream(t, c, req)
				if err != nil {
					t.Fatalf("with the bound: %v", err)
				}
				if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "get_weather" {
					t.Fatalf("tool calls = %#v", res.ToolCalls)
				}

				// Before any tool call the narrow bound still guards.
				c = bubbleStream(t, 500*time.Millisecond, tc.lines, reply{pauseAfter: 0, pause: time.Minute})
				_, err = collectStream(t, c, req)
				if !errors.Is(err, ErrStreamIdle) {
					t.Fatalf("before the tool call: err = %v, want ErrStreamIdle", err)
				}
				// The wide bound would fire in this silence too: the message tells which did.
				if want := stallIdle + " for 500ms"; !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to name %q", err, want)
				}
			})
		})
	}
}

// One data frame, then only comments and blank lines, each well inside the
// idle bound: the guard still fires, since neither re-arms it.
func TestKeepaliveDoesNotRearm_ResponsesAndMessages(t *testing.T) {
	for name, tc := range map[string]struct {
		first string
		req   func(...Message) ChatRequest
	}{
		"responses": {solStream[0], solRequest},
		"messages":  {opusStream[0], opusRequest},
	} {
		t.Run(name, func(t *testing.T) {
			lines := []string{tc.first}
			for range 10 {
				lines = append(lines, ": ping", "")
			}
			// Fake clock: a client held up past the last line would see the stream
			// end, not the guard.
			synctest.Test(t, func(t *testing.T) {
				c := bubbleStream(t, 200*time.Millisecond, lines, reply{gap: 30 * time.Millisecond})
				_, err := collectStream(t, c, tc.req(User("weather?")))
				if !errors.Is(err, ErrStreamIdle) {
					t.Fatalf("err = %v, want the idle guard", err)
				}
				if !strings.Contains(err.Error(), stallIdle) {
					t.Errorf("error = %v, want it to name %q", err, stallIdle)
				}
			})
		})
	}
}

// Bytes counts every line read without its newline, comments and event: lines
// included. The fixtures end at the completion frame: the readers stop there,
// so solStream's trailing [DONE] is never read.
func TestStreamResult_Bytes_ResponsesAndMessages(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		read  sseReader
	}{
		"responses": {append([]string{": keepalive", "event: response.created"}, solStream[:len(solStream)-1]...), readResponsesBody},
		"messages":  {append([]string{": keepalive"}, opusStream...), readMessagesBody},
	} {
		t.Run(name, func(t *testing.T) {
			body := sseBody(tc.lines)
			res, err := tc.read(t, body)
			if err != nil {
				t.Fatal(err)
			}
			if want := int64(len(strings.ReplaceAll(body, "\n", ""))); res.Bytes != want {
				t.Errorf("Bytes = %d, want %d", res.Bytes, want)
			}
		})
	}
}

// A line past the scanner cap is a stream cut short: ErrMalformedResponse,
// with what arrived before the cut.
func TestOverlongLineIsMalformedResponse_ResponsesAndMessages(t *testing.T) {
	long := strings.Repeat("x", maxStreamLine+1)
	for name, tc := range map[string]struct {
		lines []string
		read  sseReader
	}{
		"responses": {[]string{
			solStream[0],
			`data: {"type":"response.output_text.delta","output_index":0,"delta":"ok"}`,
			`data: {"type":"response.output_text.delta","output_index":0,"delta":"` + long + `"}`,
		}, readResponsesBody},
		"messages": {[]string{
			opusStream[0],
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + long + `"}}`,
		}, readMessagesBody},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := tc.read(t, sseBody(tc.lines))
			if !errors.Is(err, ErrMalformedResponse) {
				t.Fatalf("err = %v, want ErrMalformedResponse", err)
			}
			if res.Content != "ok" {
				t.Errorf("content = %q, want what arrived before the cut", res.Content)
			}
		})
	}
}

// [DONE] is not part of the Messages protocol: without message_stop the
// stream did not complete.
func TestReadMessagesStream_DoneWithoutMessageStop(t *testing.T) {
	lines := append([]string{}, opusStream[:len(opusStream)-1]...)
	lines = append(lines, doneFrame)
	_, err := readMessagesBody(t, sseBody(lines))
	if !errors.Is(err, ErrMalformedResponse) || !strings.Contains(err.Error(), "without message_stop") {
		t.Fatalf("err = %v, want ErrMalformedResponse without message_stop", err)
	}
}

// A complete stream with CRLF line endings parses to what the LF one does.
func TestCRLFLineEndings_AllReaders(t *testing.T) {
	chat := func(t *testing.T, body string) (StreamResult, error) {
		t.Helper()
		return readFixture(t, body)
	}
	for name, tc := range map[string]struct {
		lines []string
		read  sseReader
	}{
		"chat":      {toolThenSilence, chat},
		"responses": {solStream, readResponsesBody},
		"messages":  {opusStream, readMessagesBody},
	} {
		t.Run(name, func(t *testing.T) {
			lf := sseBody(tc.lines)
			want, err := tc.read(t, lf)
			if err != nil {
				t.Fatalf("LF: %v", err)
			}
			got, err := tc.read(t, strings.ReplaceAll(lf, "\n", "\r\n"))
			if err != nil {
				t.Fatalf("CRLF: %v", err)
			}
			for _, r := range []*StreamResult{&want, &got} {
				r.Timing, r.MaxDataGap, r.MaxCommentGap = Timing{}, 0, 0
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("CRLF result = %+v\nLF result   = %+v", got, want)
			}
			if got.Content == "" && len(got.ToolCalls) == 0 {
				t.Errorf("CRLF result carries nothing: %+v", got)
			}
		})
	}
}
