package llmwire

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// SSE parsing for OpenAI-compatible chat completions.
//
// The wire details below are load-bearing and each cost a debugging session
// somewhere. They are recorded here rather than rediscovered.
//
// FRAMING
//
//   - "data:" has NO trailing space in the prefix match. SSE permits both
//     "data:{...}" and "data: {...}", and matching only the spaced form makes
//     every event from an endpoint that omits it fall through as a non-data
//     line — silently, with no error anywhere.
//   - A data line that is not a JSON object is skipped, not fatal. One
//     unparseable keepalive must not discard an answer that otherwise completed.
//   - A JSON frame whose choices do not decode is LOST, not skipped: it held
//     part of the answer. The scan goes on (usage arrives last) and the stream
//     ends in ErrMalformedResponse beside the partial result, with no finish
//     event after the loss. Messages does the same for message_delta and the
//     block and delta types it knows; Responses need not, its completed event
//     carries the whole answer (an item lost in there: decodeResponse).
//   - Completion is ASSERTED, never inferred. Only "[DONE]" or a finish_reason
//     ends a stream cleanly. A connection dropped mid-answer ends the scan
//     exactly as a finished one does — cleanly, with no read error — so
//     accepting whatever arrived would hand back a truncated answer as success.
//
// REASONING
//
//   - Reasoning arrives on its own delta field, reasoning_content, with content
//     null throughout. A long thinking phase therefore produces a steady flow
//     of events carrying no output at all, which is why liveness is measured in
//     events rather than in characters.
//   - Some endpoints spell the same field "reasoning". Both are read; content
//     wins if an endpoint somehow sends both.
//
// USAGE
//
//   - Its position differs by endpoint, and both shapes must work. MiMo-style:
//     a trailing chunk AFTER the finish_reason chunk, with an EMPTY choices
//     array — stopping at finish_reason loses all accounting, and indexing
//     choices[0] on it panics. Z.ai-style: finish_reason, a non-empty delta and
//     usage all in the SAME chunk.
//   - The finish_reason chunk commonly carries "usage": null. A usage field
//     being PRESENT is therefore not the same as usage being REPORTED, so the
//     last usage with Usage.Reported() is kept, not the last seen.
//
// FAILURE INSIDE A SUCCESS
//
//   - An error can arrive as a frame inside a 200 stream: one frame, no
//     choices, an "error" object. This is what an OpenAI-style upstream sends
//     when it fails AFTER the status line is committed, and what a LiteLLM
//     proxy sends when an SSE keepalive ping has already forced the 200.
//     Dropping that frame reads as a clean, empty stream.

const (
	dataPrefix = "data:"
	doneMarker = "[DONE]"
	// maxStreamLine caps one SSE line. A delta is ordinarily a few words, but
	// the bound is generous because the cost of guessing low is a failed
	// completion on a legitimately large chunk — a tool call whose arguments
	// are a whole file arrives as one line. bufio's 64 KiB default is a guess
	// nobody made deliberately.
	maxStreamLine = 1 << 20
	maxErrorBody  = 4 << 10
	// maxErrorRead bounds what httpError reads before decoding. Larger than
	// the field cap: LiteLLM writes code after a message that embeds the
	// upstream text, so a body cut at the field cap loses the code to the
	// decode. Every kept field is capped at maxErrorBody afterwards.
	maxErrorRead = 64 << 10
)

// streamDelta is one chunk's incremental payload.
type streamDelta struct {
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content"`
	// Reasoning is the alternate spelling some OpenAI-compatible servers use
	// for the same channel.
	Reasoning string          `json:"reasoning"`
	ToolCalls []toolCallDelta `json:"tool_calls"`
}

// reasoningSpelling picks the reasoning text from the two field names
// servers use for the same channel: reasoning_content wins if an endpoint
// somehow sends both. Shared by the stream and the non-streaming decoder so
// the two cannot disagree.
func reasoningSpelling(reasoningContent, reasoning string) string {
	if reasoningContent != "" {
		return reasoningContent
	}
	return reasoning
}

// toolCallDelta is a fragment of a native tool call. Arguments stream as a
// string built up across chunks, keyed by Index — Id and Name arrive once, on
// the first fragment, and are empty on the rest.
type toolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name string `json:"name"`
		// Raw for the same reason as the non-streaming shape: a compat
		// server may send an object fragment where the reference streams
		// string pieces. argumentsText reads both.
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

// argumentsDelta is the fragment's argument text, whichever shape it took.
func (d toolCallDelta) argumentsDelta() string { return argumentsText(d.Function.Arguments) }

// ToolCall is a completed tool call assembled from its fragments.
type ToolCall struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// callAcc is a tool call being assembled from its fragments. The argument
// text is kept apart until the end: a whole file as an argument arrives in
// thousands of fragments, and string concatenation per fragment was quadratic
// (1 MiB in 5-byte pieces: 3.3 s and 110 GB allocated).
type callAcc struct {
	call ToolCall
	args strings.Builder
}

// done is the assembled call.
func (a *callAcc) done() ToolCall {
	c := a.call
	c.Arguments = a.args.String()
	return c
}

// streamChunk is one `data:` event.
type streamChunk struct {
	Choices []struct {
		Delta        streamDelta `json:"delta"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	// Usage is kept raw so the identical bytes can feed both the decoder and a
	// debug line showing what the endpoint really sent — which is what settles
	// whether a zero is an answer or an unrecognised field name.
	Usage json.RawMessage `json:"usage"`
	// Error catches the failure-inside-a-200 case described in the head
	// comment.
	Error json.RawMessage `json:"error"`
}

// StreamResult is what a completed stream yielded.
type StreamResult struct {
	Content   string
	Reasoning string
	ToolCalls []ToolCall
	// FinishReason is the endpoint's own string and is treated as an OPEN set.
	// Vendors add their own beyond the OpenAI vocabulary — MiMo sends
	// "repetition_truncation", Z.ai sends "sensitive",
	// "model_context_window_exceeded" and "network_error" — so this is never
	// switched on exhaustively.
	FinishReason string
	Usage        Usage
	// Events counts `data:` frames received, Chars counts runes of content.
	Events int64
	Chars  int64
	// Done records that the endpoint sent [DONE].
	Done bool
	// MaxCommentGap is the longest interval between two `data:` frames,
	// measured from the moment the body opened, whatever the endpoint sent in
	// between: comment lines, blank keepalives, or nothing. It is what the
	// idle guard raced against (the guard does NOT re-arm on non-data lines),
	// so comparing it to IdleTimeout says how close a healthy stream came to a
	// false abort. The silence after the last frame is not in it.
	MaxCommentGap time.Duration
	// Timing is set on the error path too: a stream cut mid-answer still has
	// a measured Total, and that figure beside the named bound in the error is
	// what settles whether the bound or the endpoint was wrong.
	Timing Timing
	// MaxDataGap is the longest silence a caller waited through: between two
	// `data:` frames, or from the request to the first one. The wait for the
	// headers is in it, which the idle guard is not armed for: compare
	// MaxCommentGap to IdleTimeout, not this.
	MaxDataGap time.Duration
	// Gateway is what the proxy said in its headers. A stream carries no cost
	// there, but the call id and the deployment still arrive.
	Gateway Gateway
	// Bytes counts the SSE lines read, data lines and comments alike, without
	// their line terminators.
	Bytes int64
	// ReasoningSent is the reasoning knob the request put on the wire, as on
	// ChatResponse. Empty from RawStream, which sits below the plan.
	ReasoningSent string
	// ResponseItems is the turn for replay; see Message.ResponseItems.
	ResponseItems []json.RawMessage
}

// Assistant is this turn as the history entry for the next request, as on
// ChatResponse.
func (r StreamResult) Assistant() Message {
	return assistantTurn(r.Content, r.ToolCalls, r.ResponseItems)
}

// streamBounds are the idle bounds a stream runs under: idle for the whole
// stream, toolIdle replacing it once a tool call is underway (zero: no change).
type streamBounds struct {
	idle, toolIdle time.Duration
}

// streamEvent is one increment the reader hands onward. Every channel the parser
// understands is represented, not only content: an iterator that could not see
// reasoning deltas or tool-call fragments would be strictly weaker than the
// accumulated result it sits in front of, and callers would go back to waiting for
// the whole answer.
type streamEvent struct {
	kind         eventKind
	text         string
	toolCall     toolCallDelta
	finishReason string
}

type eventKind uint8

const (
	evContent eventKind = iota
	evReasoning
	evToolCall
	evFinish
)

// readStream consumes an SSE body.
//
// The idle guard is re-armed on `data:` frames ONLY — never on blank separators
// or on SSE comment lines (": ping"). Those prove the connection is alive but
// say nothing about the model making progress, and an upstream that emits them
// on a timer would otherwise mask a model that has stalled completely. Reasoning
// deltas are real data frames, so a legitimately long thinking phase still
// re-arms the guard and is unaffected by this rule.
//
// With recovery set, content and reasoning deltas pass through an inline gate
// before reaching the sink (see inline.go): text before a marker streams as
// usual, the markup and everything after it is withheld, the first call's name
// is surfaced as a tool-call event as soon as it parses, and the calls recovered
// at the end are emitted as one fragment each. The returned warnings say what
// recovery found.
//
// bounds.toolIdle, when set, replaces the idle bound from the first tool-call
// fragment or inline marker on, and the guard is re-armed with it at once: the
// silence it exists to tolerate starts right there.
//
// start is when the request was sent and now is the client's clock; both come
// from the caller so every Timing figure shares one clock and one origin. Total
// is written on every return, the error ones included, which is what the named
// result and the deferred write are for.
func readStream(body io.Reader, guard *stallGuard, bounds streamBounds, sink func(streamEvent), redact redactor, recovery bool, now func() time.Time, start time.Time) (res StreamResult, _ []Warning, err error) {
	defer func() { res.Timing.Total = now().Sub(start) }()
	var (
		content   strings.Builder
		reasoning strings.Builder
		tools     = map[int]*callAcc{}
		order     []int
	)
	idle := bounds.idle
	// toolUnderway widens the idle bound once, the moment a tool call is known
	// to be in progress.
	toolUnderway := func() { widenForTools(&idle, bounds, guard) }
	emit := emitter(sink)

	// Gates exist only when the profile asks for recovery; a nil gate passes
	// text straight through.
	var contentGate, reasoningGate *inlineGate
	if recovery {
		contentGate, reasoningGate = &inlineGate{}, &inlineGate{}
	}
	// earlyName is the name that went out ahead of the first inline call, under
	// inlineToolCallID(0). The call's final fragment then carries the arguments
	// only, so a consumer that assigns the name on first sight is not told
	// twice, unless the early name was a different block's: the first tag may
	// not parse, or a call of the other syntax or channel comes first.
	earlyName := ""
	gated := func(g *inlineGate, kind eventKind, text string, buf *strings.Builder) {
		buf.WriteString(text)
		if g == nil {
			emit(streamEvent{kind: kind, text: text})
			return
		}
		if out := g.push(text); out != "" {
			emit(streamEvent{kind: kind, text: out})
		}
		if !g.suppressed {
			return
		}
		// Markup seen: the argument is being serialized, and on the model
		// that emits it that means the silence the wider bound is for.
		toolUnderway()
		// Beside a native call the markup is never recovered (recoverInline),
		// and Index 0 is that call's.
		if earlyName != "" || len(tools) > 0 {
			return
		}
		if name := firstInlineToolName(buf.String()); name != "" {
			earlyName = name
			var tc toolCallDelta
			tc.ID, tc.Type, tc.Function.Name = inlineToolCallID(0), "function", name
			emit(streamEvent{kind: evToolCall, toolCall: tc})
		}
	}
	// With recovery on, the finish event is held back until the recovered calls
	// have gone out: a consumer that stops at EventFinish would otherwise never
	// see them, since finish_reason arrives before the tail is parsed.
	var heldFinish *streamEvent
	// frameErr is an error the endpoint sent as a frame inside the 200. It
	// ends the scan but not the assembly: what arrived before it is still
	// returned beside it, since Collect promises the paid-for partial.
	var frameErr error
	var lost lostParts

	// Non-data lines never reach the loop: deliberately no guard.arm for
	// them. See the doc comment.
	lines := newSSELines(body, &res)
	meter := newFrameMeter(now, start)
	for {
		payload, ok := lines.next()
		if !ok {
			break
		}
		// Measured before re-arming, so the recorded gap is the real silence
		// the guard had to tolerate.
		meter.frame(&res)
		guard.arm(idle)

		if payload == doneMarker {
			res.Done = true
			break
		}

		var chunk streamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			raw := decodeRawFrame(payload)
			switch compactJSON(raw.Choices) {
			case "{}", "[]", `""`: // absent and null read as {}
			default:
				lost.add("", err)
			}
			chunk = streamChunk{Usage: raw.Usage, Error: raw.Error}
		}

		if jsonPresent(chunk.Error) {
			frameErr = parseAPIErrorWith(redact, 0, chunk.Error)
			break
		}

		for _, ch := range chunk.Choices {
			if ch.Delta.Content != "" {
				gated(contentGate, evContent, ch.Delta.Content, &content)
				// Runes, not bytes: these endpoints return non-ASCII routinely,
				// and a count inflated by UTF-8 encoding misreads as more
				// output than the model produced.
				res.Chars += int64(utf8.RuneCountInString(ch.Delta.Content))
			}
			if r := reasoningSpelling(ch.Delta.ReasoningContent, ch.Delta.Reasoning); r != "" {
				gated(reasoningGate, evReasoning, r, &reasoning)
			}
			for _, tc := range ch.Delta.ToolCalls {
				toolUnderway()
				emit(streamEvent{kind: evToolCall, toolCall: tc})
				acc, seen := tools[tc.Index]
				if !seen {
					acc = &callAcc{}
					tools[tc.Index] = acc
					order = append(order, tc.Index)
				}
				// Id, Type and Name arrive on the first fragment only; the
				// rest carry argument text. Assigning unconditionally would
				// blank them on every later fragment.
				if tc.ID != "" {
					acc.call.ID = tc.ID
				}
				if tc.Type != "" {
					acc.call.Type = tc.Type
				}
				if tc.Function.Name != "" {
					acc.call.Name = tc.Function.Name
				}
				acc.args.WriteString(tc.argumentsDelta())
			}
			if ch.FinishReason != "" {
				res.FinishReason = ch.FinishReason
				if recovery {
					heldFinish = &streamEvent{kind: evFinish, finishReason: ch.FinishReason}
				} else if lost.n == 0 {
					// A consumer that stops at EventFinish would never see the
					// loss: withheld, here and in the recovery tail.
					emit(streamEvent{kind: evFinish, finishReason: ch.FinishReason})
				}
			}
		}

		// An object with nothing countable stays only until a reported one
		// comes: its bytes are the evidence, and a gateway's cost may be in
		// them.
		if u := parseUsage(chunk.Usage); u.Reported() || (u.Raw != nil && !res.Usage.Reported()) {
			res.Usage = u
		}
	}

	res.Content = content.String()
	res.Reasoning = reasoning.String()
	for _, i := range order {
		res.ToolCalls = append(res.ToolCalls, tools[i].done())
	}

	// How the stream ended, decided before the recovery tail rather than
	// returned from inside it: with recovery on, the gates may still hold text
	// the consumer has not seen and the markup may still be in Content, and
	// a partial result that skipped that step would hand back raw markup as
	// the answer. So the tail runs on every ending, and the error rides out
	// beside whatever it assembled.
	var endErr error
	switch {
	case frameErr != nil:
		endErr = frameErr
	case lines.err() != nil:
		endErr = lines.err()
	case lost.n > 0:
		endErr = lost.err(res.Events, "stream frames")
	case !res.Done && res.FinishReason == "":
		endErr = endedWithout(&res, "finish_reason or "+doneMarker)
	}
	if !recovery {
		return res, nil, endErr
	}
	defer func() {
		if heldFinish != nil && lost.n == 0 {
			emit(*heldFinish)
		}
	}()

	// A held suffix that never grew into a marker is text the consumer has not
	// seen yet; it goes out before the calls, in stream order.
	if out := contentGate.flush(); out != "" {
		emit(streamEvent{kind: evContent, text: out})
	}
	if out := reasoningGate.flush(); out != "" {
		emit(streamEvent{kind: evReasoning, text: out})
	}
	rec := recoverInline(res.Content, res.Reasoning, len(res.ToolCalls))
	res.Content, res.Reasoning = rec.content, rec.reasoning
	for i, call := range rec.calls {
		var tc toolCallDelta
		tc.Index, tc.ID, tc.Type = i, call.ID, call.Type
		// A recovered call is already text; encoded as the JSON string the
		// wire would have carried so the delta reads like a native one.
		tc.Function.Arguments, _ = json.Marshal(call.Arguments)
		if i != 0 || earlyName != call.Name {
			tc.Function.Name = call.Name
		}
		emit(streamEvent{kind: evToolCall, toolCall: tc})
		res.ToolCalls = append(res.ToolCalls, call)
	}
	return res, rec.warnings(), endErr
}

// scanEndErr classifies a body read that failed, for all three stream readers.
func scanEndErr(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// The read was stopped from this side: the caller, a guard or the
		// call cap. explain names which; the endpoint did nothing wrong.
		return fmt.Errorf("llmwire: reading stream: %w", err)
	}
	// A scanner failure is a stream cut short: a line past the cap, a body
	// that ended mid-line. Wrapped in the sentinel a caller dispatches on for
	// "the endpoint did not finish", the same one the missing-finish case
	// carries.
	return fmt.Errorf("llmwire: %w: reading stream: %w", ErrMalformedResponse, err)
}

// sseLines scans an SSE body for the stream readers: every line counts toward
// Bytes, only `data:` payloads come out. It touches neither the frameMeter nor
// the guard; each reader decides which payload is a frame (Messages drops ping
// before both).
type sseLines struct {
	sc  *bufio.Scanner
	res *StreamResult
}

func newSSELines(body io.Reader, res *StreamResult) *sseLines {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64<<10), maxStreamLine)
	return &sseLines{sc: sc, res: res}
}

// next returns the next `data:` payload, trimmed. ok is false at the end of
// the body or on a read failure; err tells which.
func (s *sseLines) next() (payload string, ok bool) {
	for s.sc.Scan() {
		s.res.Bytes += int64(len(s.sc.Bytes()))
		line := strings.TrimRight(s.sc.Text(), "\r")
		if !strings.HasPrefix(line, dataPrefix) {
			// Blank separators and comments: no frame, no re-arm.
			continue
		}
		return strings.TrimSpace(strings.TrimPrefix(line, dataPrefix)), true
	}
	return "", false
}

// err is the classified read failure, nil after a clean end of body.
func (s *sseLines) err() error {
	if err := s.sc.Err(); err != nil {
		return scanEndErr(err)
	}
	return nil
}

// emitter wraps an optional sink.
func emitter(sink func(streamEvent)) func(streamEvent) {
	return func(ev streamEvent) {
		if sink != nil {
			sink(ev)
		}
	}
}

// widenForTools switches the idle bound to bounds.toolIdle once, the moment a
// tool call is known to be in progress, and re-arms the guard with it at once.
func widenForTools(idle *time.Duration, bounds streamBounds, guard *stallGuard) {
	if bounds.toolIdle > 0 && *idle != bounds.toolIdle {
		*idle = bounds.toolIdle
		guard.arm(*idle)
	}
}

// endedWithout is the error for a body that ended cleanly before the event
// that asserts completion; what names that event.
func endedWithout(res *StreamResult, what string) error {
	return fmt.Errorf("llmwire: %w: stream ended after %d events (%d chars) without %s",
		ErrMalformedResponse, res.Events, res.Chars, what)
}

// rawFrame is what still counts of a frame whose typed decode failed. Decoded
// afresh: the struct json.Unmarshal leaves behind a type mismatch is not
// promised to be complete. No field has a type to clash with.
type rawFrame struct {
	Type    any             `json:"type"`
	Choices json.RawMessage `json:"choices"`
	Message json.RawMessage `json:"message"`
	Delta   json.RawMessage `json:"delta"`
	Usage   json.RawMessage `json:"usage"`
	Error   json.RawMessage `json:"error"`
}

// rawType is the type of a JSON object, "" when it cannot be read.
func rawType(raw json.RawMessage) string {
	t, _ := decodeRawFrame(string(raw)).Type.(string)
	return t
}

// decodeRawFrame is the zero rawFrame for a payload that is no JSON object.
func decodeRawFrame(payload string) (f rawFrame) {
	_ = json.Unmarshal([]byte(payload), &f)
	return f
}

// partFields lists, per type of block or item, the fields this package reads.
// A type in it is part of the answer, as is "", a part that does not say what
// it is; any other is a vendor's own.
type partFields map[string][]string

// holds says whether an unreadable part took some of the answer with it.
func (p partFields) holds(raw json.RawMessage) bool {
	_, ok := p[rawType(raw)]
	return ok
}

// emptyPart is an absent part, null or {}: nothing to lose, nothing to replay.
func emptyPart(raw json.RawMessage) bool { return compactJSON(raw) == "{}" }

// decodePart decodes a block or item. The wire structs span every type, so a
// clash may sit in a field this one does not use: then only the fields it does
// use are decoded, one by one, and the error is theirs.
func decodePart[T any](raw json.RawMessage, table partFields) (T, error) {
	var part T
	err := json.Unmarshal(raw, &part)
	fields := table[rawType(raw)]
	if err == nil || len(fields) == 0 {
		return part, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		return part, err
	}
	var own T
	for _, f := range append([]string{"type"}, fields...) {
		for k, v := range all {
			if !strings.EqualFold(k, f) { // as encoding/json matches
				continue
			}
			if err := json.Unmarshal(fmt.Appendf(nil, `{%q:%s}`, f, v), &own); err != nil {
				return own, err
			}
		}
	}
	return own, nil
}

// lostParts counts the parts of a reply that took some of the answer with them:
// a stream's frames, a whole reply's blocks or items. Reading goes on after
// one, since a stream's usage arrives last; the error comes at the end.
type lostParts struct {
	n     int
	first string
}

// add records a part by its decode error, as field path and JSON kind only:
// the error itself can quote a number out of the answer. at is the field that
// was decoded, "" for a whole frame. A nil err is a part that decoded without
// saying what it is.
func (l *lostParts) add(at string, err error) {
	l.n++
	if l.n > 1 {
		return
	}
	if err == nil {
		l.first = at + " has no type"
		return
	}
	kind := "unreadable"
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		at = strings.Trim(at+"."+te.Field, ".")
		kind, _, _ = strings.Cut(te.Value, " ")
	}
	l.first = cmp.Or(at, "frame") + " is " + kind
}

// err is the error for the lost among total parts; what names them. It never
// carries the body: that is the answer.
func (l *lostParts) err(total int64, what string) error {
	return fmt.Errorf("llmwire: %w: %d of %d %s did not decode, first: %s",
		ErrMalformedResponse, l.n, total, what, l.first)
}

// frameMeter records the silences between `data:` frames, shared by all three
// stream readers so the three protocols report Timing and gaps alike.
//
// Two clocks for the same silences: lastData starts with the body, so
// MaxCommentGap is what the idle guard tolerated; lastFrame starts with the
// request, so MaxDataGap is what the caller waited.
type frameMeter struct {
	now                        func() time.Time
	start, lastData, lastFrame time.Time
}

func newFrameMeter(now func() time.Time, start time.Time) *frameMeter {
	return &frameMeter{now: now, start: start, lastData: now(), lastFrame: start}
}

// frame records one `data:` frame on res.
func (m *frameMeter) frame(res *StreamResult) {
	at := m.now()
	if gap := at.Sub(m.lastData); gap > res.MaxCommentGap {
		res.MaxCommentGap = gap
	}
	if gap := at.Sub(m.lastFrame); gap > res.MaxDataGap {
		res.MaxDataGap = gap
	}
	m.lastData, m.lastFrame = at, at
	if res.Timing.FirstData == 0 {
		res.Timing.FirstData = at.Sub(m.start)
	}
	// Counted per event rather than per line: an event is "data:…" plus a
	// blank separator, so counting lines reports double, and a log saying 824
	// for a 412-chunk stream is one nobody can reconcile.
	res.Events++
}

// jsonPresent reports whether raw carries a value: neither absent nor the
// literal null.
func jsonPresent(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && !bytes.Equal(t, []byte("null"))
}

// Reasons a request was cancelled from our side, used verbatim in the returned
// error so a failure names which bound gave up. The whole point is that "the
// endpoint sent nothing at all" and "the model thought for a long time" stop
// being the same log line.
const (
	stallHeaders = "no response headers"
	stallIdle    = "stream idle"
)

// stallGuard cancels a request when nothing has arrived within the current
// bound, and remembers why. It starts armed for headers and is re-armed for
// idleness on every data frame, so one mechanism covers both phases while each
// keeps its own name.
//
// Doing this rather than leaning on Transport.ResponseHeaderTimeout alone is
// deliberate: that setting is one number for every route, and the header
// phase needs a different bound on a stream than on a non-streaming call
// (see rawCall). It is still set, as a backstop above both; this is the bound
// actually relied on, and the one that names itself when it fires.
type stallGuard struct {
	cancel context.CancelFunc

	mu       sync.Mutex
	timer    *time.Timer
	deadline time.Time     // when the current arming expires
	pending  string        // reason the currently-armed deadline would report
	bound    time.Duration // length of the current arming, reported beside pending
	reason   string        // reason it actually fired with, "" while healthy
	firedFor time.Duration // the bound that elapsed when it fired
	fired    bool
}

// newStallGuard arms the guard for its first deadline. Callers must stop() it.
func newStallGuard(cancel context.CancelFunc, d time.Duration, reason string) *stallGuard {
	g := &stallGuard{cancel: cancel, pending: reason, bound: d, deadline: time.Now().Add(d)}
	g.timer = time.AfterFunc(d, g.fire)
	return g
}

// arm resets the deadline, for idleness from here on. It is a no-op once the
// guard has fired: the request is already being cancelled, and re-arming would
// leave a cancelled call looking healthy.
//
// The deadline is recorded as a timestamp, not merely handed to Reset, because
// Reset alone is not enough — see fire.
func (g *stallGuard) arm(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fired {
		return
	}
	g.pending = stallIdle
	g.bound = d
	g.deadline = time.Now().Add(d)
	g.timer.Reset(d)
}

// fire cancels the request, unless the deadline moved while this firing was
// already on its way.
//
// Reset cannot recall a callback the runtime has ALREADY scheduled. An event
// arriving in the window between expiry and this function taking the mutex
// therefore leaves arm() believing it disarmed the guard — it saw fired == false
// — while this firing proceeds anyway. Two things went wrong without the check
// below: a stream that had just revived was cancelled regardless, and the
// failure was labelled with the reason arm() had just written rather than the
// bound that actually elapsed. The second is the worse one, since naming the
// right bound is this type's entire purpose. Comparing against the recorded
// deadline makes a stale firing detectable and re-arms for the remaining time.
func (g *stallGuard) fire() {
	g.mu.Lock()
	if g.fired {
		g.mu.Unlock()
		return
	}
	if remaining := time.Until(g.deadline); remaining > 0 {
		g.timer.Reset(remaining)
		g.mu.Unlock()
		return
	}
	g.fired = true
	g.reason, g.firedFor = g.pending, g.bound
	g.mu.Unlock()
	g.cancel()
}

// stop disarms the guard. It does not cancel the request; the caller's own
// defer does that.
func (g *stallGuard) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.timer.Stop()
}

// firedReason returns why the guard cancelled and the bound that elapsed, or ""
// if it did not fire. Read after a request error to turn a bare "context
// canceled" into the bound that caused it. The duration comes from the guard,
// not from the client's configured bounds: RawPost arms the header phase with the
// whole-call cap, so the client's header bound would name a number that never
// applied.
func (g *stallGuard) firedReason() (string, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reason, g.firedFor
}

// awaitingHeaders reports whether the guard was still waiting for headers:
// armed for them and neither fired nor re-armed for idleness.
func (g *stallGuard) awaitingHeaders() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.fired && g.pending == stallHeaders
}
