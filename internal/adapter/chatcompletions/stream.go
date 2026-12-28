package chatcompletions

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/way326/opencode-go-omni/internal/adapter/shared"
	"github.com/way326/opencode-go-omni/internal/errclass"
)

// StreamConverter incrementally converts an upstream Chat Completions
// SSE stream into the client protocol's stream (FR-006, AC §B): "openai"
// frames pass through verbatim, "claude" synthesizes Anthropic Messages
// events, "openai-response" synthesizes Responses events. Partial SSE
// lines are buffered across Feed calls; tool-call argument fragments are
// accumulated per tool_calls index until the stream terminates.
//
// A converter is safe for SEQUENTIAL Feed calls only — it is not
// goroutine-safe; use one converter per upstream stream. Feed reports done
// as soon as the client terminal is complete; Finish owns the EOF seams
// (truncation validation and a still-held terminal). Synthesis follows
// choices[0] (upstream serves n=1 routes).
type StreamConverter struct {
	sourceFormat string
	upstreamDone bool
	lineBuf      []byte // partial SSE line carried across Feed calls
	done         bool   // client terminal delivered: [DONE]/usage trailer, so Feed stops the caller

	started        bool // message_start / first chunk seen
	id             string
	routeModel     string // resolved upstream model, when the executor has a route
	streamModel    string // first nonempty upstream model
	modelConflict  bool   // explicit stream and resolved model disagree on DeepSeek identity
	model          string
	claudeEm       shared.ClaudeEventEmitter // canonical Messages frames bound to first-chunk identity
	textOpen       bool                      // claude text content_block open
	textIndex      int                       // claude index of the currently-open text block
	nextIndex      int                       // next output/block index
	msgIndex       int                       // announced assistant message item index (-1 until text)
	reasoningIndex int                       // announced reasoning item index (-1 until reasoning)
	reasoningID    string
	reasoningSeen  bool
	tools          map[int64]*streamTool
	claudeBlocks   []*claudeStreamBlock // ordered from the first tool onward
	toolOrder      []int64              // upstream tool_call indices in first-arrival order
	toolsSeen      bool                 // any tool_calls entry observed (terminal-reason precedence)
	usage          *ccUsage
	finished       bool            // finish_reason processed
	finishCalled   bool            // Finish already ran (one-shot guard)
	finishErr      *errclass.Error // cached Finish failure so repeat calls stay idempotent
	heldFinish     string          // finish_reason awaiting terminal emission (flushed on the next data line or [DONE], so the standard include_usage trailer lands in the terminal event; Finish covers close-without-[DONE])
	terminalSent   bool            // claudeTerminal already emitted message_delta (Finish must still close with message_stop)
	flushed        bool            // Flush/Finish already rendered the one-shot terminal seam
	respText       strings.Builder // openai-response accumulated output_text
	reasoningText  strings.Builder
	respTools      *shared.ResponseTools
}

type claudeStreamBlock struct {
	tool  *streamTool
	index int
	text  strings.Builder
}

// streamTool accumulates one upstream tool_calls index; args collects
// argument fragments so the terminal response.completed output carries the
// complete call (FR-006).
type streamTool struct {
	blockIndex    int
	id            string
	name          string
	args          strings.Builder
	claudeOpen    bool
	customEmitted int // custom_tool_call_input bytes already emitted as deltas
}

// NewStreamConverter returns a converter translating Chat Completions
// SSE into sourceFormat's stream shape.
func NewStreamConverter(sourceFormat string, tools ...*shared.ResponseTools) *StreamConverter {
	sc := &StreamConverter{
		sourceFormat:   sourceFormat,
		msgIndex:       -1,
		reasoningIndex: -1,
		tools:          map[int64]*streamTool{},
	}
	if len(tools) > 0 && tools[0] != nil {
		sc.respTools = tools[0]
	}
	return sc
}

// NewStreamConverterForModel supplies the model resolved for the upstream request.
func NewStreamConverterForModel(sourceFormat, upstreamModel string, tools *shared.ResponseTools) *StreamConverter {
	sc := NewStreamConverter(sourceFormat, tools)
	sc.routeModel = upstreamModel
	return sc
}

// Feed consumes one upstream chunk (any split of the byte stream),
// returning the client-protocol events completed by this chunk, whether
// the stream is done (sentinel or full client terminal), and a classified error for
// malformed chunks (FR-006). Errors carry at most an 80-character
// redacted snippet — never the full upstream body.
func (sc *StreamConverter) Feed(chunk []byte) (events [][]byte, done bool, eErr *errclass.Error) {
	sc.lineBuf = append(sc.lineBuf, chunk...)
	for {
		i := bytes.IndexByte(sc.lineBuf, '\n')
		if i < 0 {
			break // keep trailing partial line buffered
		}
		line := strings.TrimSuffix(string(sc.lineBuf[:i]), "\r")
		sc.lineBuf = sc.lineBuf[i+1:]
		ev, eErr := sc.handleLine(line)
		if eErr != nil {
			return events, false, eErr
		}
		events = append(events, ev...)
		if sc.done {
			break
		}
	}
	return events, sc.done, nil
}

func (sc *StreamConverter) handleLine(line string) ([][]byte, *errclass.Error) {
	switch sc.sourceFormat {
	case "openai":
		return sc.passthroughLine(line), nil
	case "claude":
		return sc.claudeLine(line)
	case "openai-response":
		return sc.responsesLine(line)
	default:
		return nil, shared.UnsupportedFormat(sc.sourceFormat, EndpointPath)
	}
}

// Flush is the close-without-[DONE] compatibility seam: it renders whichever
// terminal is still held, without validating whether the upstream really
// reached one (Finish owns that check for the executor). Claude synthesis
// appends message_stop after the held message_delta; Responses synthesis
// emits response.completed. One-shot: later calls return nothing, as does
// any call with no pending terminal or on an already-completed stream.
func (sc *StreamConverter) Flush() [][]byte {
	if sc.flushed {
		return nil
	}
	sc.flushed = true
	return sc.heldTerminal()
}

// Finish ends an upstream stream that closed without [DONE] (FR-006): it
// translates a final line that arrived without its trailing newline, renders
// the terminal still held at EOF, and validates that the stream actually
// reached one. Without that check a truncated upstream — a half-written
// chunk, or a close before any finish_reason — would be reported as a
// successful stream even though the client never received a truthful
// terminal (claude: no message_delta; Responses: no response.completed).
// One-shot and idempotent: repeat calls return the same verdict.
func (sc *StreamConverter) Finish() ([][]byte, *errclass.Error) {
	if sc.finishCalled {
		return nil, sc.finishErr
	}
	sc.finishCalled = true
	sc.flushed = true // Finish supersedes the Flush seam: no terminal renders twice

	var events [][]byte
	if !sc.done {
		// A legal stream may close right after its last data line without a
		// trailing newline, so the leftover fragment is translated as that
		// final line; a fragment that never formed a complete data payload
		// is a truncated upstream stream.
		if tail := sc.takeTail(); tail != "" {
			ev, eErr := sc.finishTail(tail)
			if eErr != nil {
				sc.finishErr = eErr
				return nil, eErr
			}
			events = append(events, ev...)
		}
	}
	if eErr := sc.missingTerminal(); eErr != nil {
		sc.finishErr = eErr
		return nil, eErr
	}
	events = append(events, sc.heldTerminal()...)
	sc.done = true
	return events, nil
}

// ValidateTerminalTail checks bytes Feed already received after a terminal.
// The Codex EOF commit path calls this before publishing success; other
// clients retain their existing completion policy. A single optional [DONE]
// and frame whitespace are legal, but more data must not be silently dropped.
// No further upstream read is needed or performed here.
func (sc *StreamConverter) ValidateTerminalTail() *errclass.Error {
	if !sc.done {
		return nil
	}
	seenDone := sc.upstreamDone
	tail := string(sc.lineBuf)
	for {
		line, rest, complete := strings.Cut(tail, "\n")
		if strings.TrimSpace(line) != "" {
			data, ok := sseData(line)
			switch {
			case !seenDone && ok && shared.IsSSEDone(data):
				seenDone = true
			case !seenDone && sc.finished && !complete && optionalDonePrefix(line):
				// The success trailer already arrived. Validate only received bytes.
			default:
				return errclass.Translation("unexpected data after Chat Completions terminal")
			}
		}
		if !complete {
			break
		}
		tail = rest
	}
	return nil
}

// optionalDonePrefix accepts the ambiguity of a partial data field or its
// opening whitespace, but never whitespace within a partial marker.
func optionalDonePrefix(line string) bool {
	if strings.HasPrefix("data:", line) {
		return true
	}
	rest, ok := strings.CutPrefix(line, "data:")
	return ok && strings.HasPrefix("[DONE]", strings.TrimLeft(rest, " \t"))
}

// takeTail removes the final line that arrived without its trailing newline.
// Blank leftovers (a bare "\r", whitespace) are dropped: they are the tail of
// a frame separator, not a payload.
func (sc *StreamConverter) takeTail() string {
	tail := strings.TrimSuffix(string(sc.lineBuf), "\r")
	sc.lineBuf = nil
	if strings.TrimSpace(tail) == "" {
		return ""
	}
	return tail
}

// finishTail translates the unterminated final line. A complete data payload
// is consumed exactly as Feed would have consumed it — passthrough bytes are
// forwarded untouched, synthesized formats go through their line handler —
// while any fragment that is not a complete data payload (an unterminated
// field line, half-written JSON) is a truncated stream, never a silent EOF.
func (sc *StreamConverter) finishTail(line string) ([][]byte, *errclass.Error) {
	data, ok := sseData(line)
	if !ok {
		return nil, errclass.UpstreamFallback(
			"chat completions stream ended with an unterminated SSE line (truncated upstream stream)")
	}
	if data == "" {
		return nil, nil
	}
	if shared.IsSSEDone(data) {
		return sc.handleLine(line)
	}
	if sc.sourceFormat == "openai" {
		if !json.Valid([]byte(data)) {
			return nil, errclass.Translation(
				"malformed Chat Completions stream chunk: " + shared.RedactedSnippet(data))
		}
		return [][]byte{[]byte(data)}, nil
	}
	return sc.handleLine(line)
}

// sseDoneEvents renders the client terminal for an upstream [DONE]: claude
// closes its blocks and delivers message_delta plus message_stop, Responses
// renders response.completed, passthrough emits nothing (the endpoint writes
// the trailing [DONE] itself). A [DONE] that arrives after the client
// terminal was already delivered adds nothing.
func (sc *StreamConverter) sseDoneEvents() [][]byte {
	if sc.done {
		return nil
	}
	sc.done = true
	sc.upstreamDone = true
	switch sc.sourceFormat {
	case "claude":
		events := sc.stopText()
		events = append(events, sc.claudeTerminal()...)
		return append(events, sc.claudeEm.MessageStop())
	case "openai-response":
		return sc.responsesTerminal()
	default:
		return nil
	}
}

// heldTerminal renders the terminal still held at the end of a stream
// exactly once: claude delivers the deferred message_delta (with
// message_stop so Anthropic clients stop waiting), Responses delivers
// response.completed. Nothing renders for passthrough frames or once the
// client terminal was already delivered (a [DONE], the include_usage
// trailer, or an earlier Flush/Finish).
func (sc *StreamConverter) heldTerminal() [][]byte {
	if sc.done {
		return nil
	}
	switch sc.sourceFormat {
	case "claude":
		events := sc.claudeTerminal()
		if len(events) == 0 {
			if !sc.terminalSent {
				return nil
			}
			// The post-finish include_usage trailer already delivered the
			// terminal via claudeLine; close-without-[DONE] must still emit
			// message_stop or Anthropic clients hang until timeout.
			return [][]byte{sc.claudeEm.MessageStop()}
		}
		return append(events, sc.claudeEm.MessageStop())
	case "openai-response":
		return sc.responsesTerminal()
	default:
		return nil
	}
}

// missingTerminal classifies a stream that ended before any finish_reason
// arrived: neither synthesized target can render a truthful terminal without
// it, so a clean-looking EOF is a truncated upstream stream, not a success.
// Passthrough frames synthesize nothing (the endpoint owns the trailing
// [DONE]), so only the tail check applies to them.
func (sc *StreamConverter) missingTerminal() *errclass.Error {
	if sc.sourceFormat == "openai" || sc.finished {
		return nil
	}
	return &errclass.Error{
		Class:      errclass.ClassUpstream,
		Message:    "chat completions stream ended before any finish_reason (truncated upstream stream)",
		StatusCode: 502,
		Retryable:  !sc.started,
	}
}

// sseData extracts a data-line payload; ok is false for non-data lines
// (comments, event:, retry:, empty lines), which converters ignore.
//
// KNOWN LIMITATION (audited, accepted): this line-oriented parser treats
// each data: line as one complete payload, so a legal multi-data-line SSE
// frame whose lines form a single JSON document decodes as separate
// fragments and fails unmarshal with a spurious translation error. Real
// Chat Completions upstreams emit single-data-line frames, and the shared
// SSEFramer migration was declined because its frame-granular batching
// conflicts with passthroughLine's line-immediate [DONE] semantics.
func sseData(line string) (payload string, ok bool) {
	rest, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

// passthroughLine extracts the bare data payload for openai-target emissions;
// [DONE] terminates the stream without emitting a chunk (CPA's WriteDone
// automatically writes the trailing data: [DONE]).
func (sc *StreamConverter) passthroughLine(line string) [][]byte {
	data, ok := sseData(line)
	if !ok {
		return nil
	}
	if shared.IsSSEDone(data) {
		return sc.sseDoneEvents()
	}
	if data == "" {
		return nil
	}
	return [][]byte{[]byte(data)}
}

// ---- upstream Chat Completions chunk shape ----

type ccToolCallDelta struct {
	Index    int64  `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type ccDelta struct {
	Content          string            `json:"content"`
	ReasoningContent string            `json:"reasoning_content"`
	ToolCalls        []ccToolCallDelta `json:"tool_calls"`
}

type ccChunkChoice struct {
	Delta        ccDelta `json:"delta"`
	FinishReason string  `json:"finish_reason"`
}

type ccChunk struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Choices []ccChunkChoice `json:"choices"`
	Usage   *ccUsage        `json:"usage"`
	Error   *ccChunkError   `json:"error"`
}

// ccChunkError is an in-stream upstream error object; choice-less chunks
// carrying one are failures, not empty deltas.
type ccChunkError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

// decodeChunk parses one data payload; malformed JSON yields a
// translation failure carrying only a short redacted snippet (FR-006,
// §5 security: no upstream body echo). A non-empty upstream error object
// fails the conversion with a classified error so the fail path closes
// both streams instead of the chunk being silently dropped as a
// zero-choices delta.
//
// Usage is captured here — before any empty-choices early return in the
// format converters: OpenAI's stream_options.include_usage terminal
// chunk is exactly choice-less-with-usage, and dropping it would lose
// the final counts.
func (sc *StreamConverter) decodeChunk(data string) (*ccChunk, *errclass.Error) {
	var chunk ccChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return nil, errclass.Translation("malformed Chat Completions stream chunk: " + shared.RedactedSnippet(data))
	}
	if chunk.Error != nil {
		return nil, chunkError(chunk.Error)
	}
	if chunk.Usage != nil {
		sc.usage = chunk.Usage
	}
	return &chunk, nil
}

// chunkError classifies an in-stream Chat Completions error object onto
// FR-009 classes, mirroring the sibling adapters' stream-error paths:
// a numeric code (or rate-limit marker) maps through FromStatus so §7
// retryability semantics apply; anything else is a retryable upstream
// server failure.
func chunkError(e *ccChunkError) *errclass.Error {
	status := 0
	switch c := e.Code.(type) {
	case float64:
		status = int(c)
	case string:
		if n, err := strconv.Atoi(c); err == nil {
			status = n
		} else if strings.Contains(c, "rate_limit") {
			status = 429
		}
	}
	if status == 0 && strings.Contains(e.Type, "rate_limit") {
		status = 429
	}
	if status > 0 {
		return errclass.FromStatus(status, e.Message)
	}
	return errclass.UpstreamFallback(e.Message)
}

// defersTerminal reports whether a post-finish chunk must leave the deferred
// terminal pending. A choice-less frame that carries no usage is only an
// accounting frame: the standard include_usage trailer may still be in
// flight, and releasing the terminal there would drop its counts (F6). Every
// other frame either carries state (content, tools, a repeat finish) or the
// counts themselves, so the terminal is rendered on it.
func defersTerminal(chunk *ccChunk) bool {
	return len(chunk.Choices) == 0 && chunk.Usage == nil
}

// completesTerminal reports whether the chunk that released the deferred
// terminal carried the stream's final counts — the standard choice-less
// include_usage trailer. Only then is the client terminal complete, so only
// then may synthesis report done and let the caller stop reading instead of
// waiting for a [DONE] the upstream may never send.
func completesTerminal(chunk *ccChunk) bool {
	return len(chunk.Choices) == 0 && chunk.Usage != nil
}

// ---- Chat Completions -> claude (Anthropic Messages) stream (FR-006) ----

// claudeLine synthesizes Messages events from one chunk: the first
// chunk opens message_start, delta.content opens the text content block
// lazily on first non-empty delta (tool-only streams therefore carry
// tool_use from index 0 like non-stream chatToClaude) and becomes
// text_delta (reopening a new text block if tool_use starts
// closed it), tool_calls argument fragments open tool_use
// blocks and stream input_json_delta, finish_reason closes blocks and
// holds message_delta with the mapped stop reason until the next data
// line or [DONE] (OpenAI's standard include_usage trailer follows the
// finish_reason chunk and must land in the terminal event); the
// include_usage trailer itself completes the stream — message_delta plus
// message_stop in one batch with done reported — and [DONE] emits
// message_stop.
func (sc *StreamConverter) claudeLine(line string) ([][]byte, *errclass.Error) {
	data, ok := sseData(line)
	if !ok || data == "" {
		return nil, nil
	}
	if shared.IsSSEDone(data) {
		if !sc.finished && sc.toolsSeen {
			return nil, sc.missingTerminal()
		}
		return sc.sseDoneEvents(), nil
	}
	chunk, eErr := sc.decodeChunk(data)
	if eErr != nil {
		return nil, eErr
	}
	var events [][]byte
	if sc.heldFinish != "" && !defersTerminal(chunk) {
		// A post-finish chunk (typically the include_usage trailer)
		// flushes the deferred terminal so it carries the final counts.
		events = append(events, sc.claudeTerminal()...)
		if completesTerminal(chunk) {
			// The trailer's counts are in the terminal, so the Messages
			// stream is complete: close it here and report done instead of
			// waiting for a [DONE] the upstream may never send.
			sc.done = true
			events = append(events, sc.claudeEm.MessageStop())
		}
	}
	if !sc.started && len(chunk.Choices) > 0 {
		sc.started = true
		input := int64(0)
		if chunk.Usage != nil {
			input = chunk.Usage.PromptTokens
		}
		sc.claudeEm = shared.NewClaudeEventEmitter(chunk.ID, chunk.Model)
		events = append(events, sc.claudeEm.MessageStart(input))
	}
	if len(chunk.Choices) == 0 {
		return events, nil
	}
	choice := chunk.Choices[0]
	if sc.finished && (choice.Delta.Content != "" || len(choice.Delta.ToolCalls) > 0) {
		return nil, errclass.Translation("content received after Chat Completions finish_reason")
	}
	if content := choice.Delta.Content; content != "" {
		if len(sc.claudeBlocks) == 0 {
			if !sc.textOpen {
				sc.textIndex = sc.nextIndex
				sc.nextIndex++
				sc.textOpen = true
				events = append(events, sc.claudeTextStart(sc.textIndex))
			}
			events = append(events, sc.claudeTextDelta(sc.textIndex, content))
		} else {
			last := sc.claudeBlocks[len(sc.claudeBlocks)-1]
			if last.tool != nil {
				last = &claudeStreamBlock{index: sc.nextIndex}
				sc.nextIndex++
				sc.claudeBlocks = append(sc.claudeBlocks, last)
			}
			last.text.WriteString(content)
		}
	}
	for _, tc := range choice.Delta.ToolCalls {
		tool := sc.tools[tc.Index]
		if tool == nil {
			events = append(events, sc.stopText()...)
			tool = &streamTool{blockIndex: sc.nextIndex}
			sc.nextIndex++
			sc.tools[tc.Index] = tool
			sc.toolsSeen = true
			sc.claudeBlocks = append(sc.claudeBlocks, &claudeStreamBlock{tool: tool, index: tool.blockIndex})
		}
		name := tc.Function.Name
		if (tc.ID != "" && tool.id != "" && tool.id != tc.ID) || (name != "" && tool.name != "" && tool.name != name) {
			return nil, errclass.Translation("conflicting identity for Chat Completions tool index")
		}
		if tc.ID != "" {
			tool.id = tc.ID
		}
		if name != "" {
			tool.name = name
		}
		args := tc.Function.Arguments
		tool.args.WriteString(args)
		if tool == sc.claudeBlocks[0].tool {
			// The first tool stays open until finish, even while other blocks
			// accumulate. Missing metadata delays its start, including arguments.
			if tool.claudeOpen {
				if args != "" {
					events = append(events, sc.claudeToolDelta(tool, args))
				}
			} else if tool.id != "" && tool.name != "" {
				tool.claudeOpen = true
				events = append(events, sc.claudeToolStart(tool))
				if tool.args.Len() != 0 {
					events = append(events, sc.claudeToolDelta(tool, tool.args.String()))
				}
			}
		}
	}
	if choice.FinishReason != "" && !sc.finished {
		blocks, err := sc.finishClaudeBlocks()
		if err != nil {
			return nil, err
		}
		events = append(events, blocks...)
		sc.finished = true
		sc.heldFinish = choice.FinishReason
	}
	return events, nil
}

// claudeTerminal renders the held message_delta exactly once, carrying
// the captured usage when any arrived before emission.
func (sc *StreamConverter) claudeTerminal() [][]byte {
	finish := sc.heldFinish
	sc.heldFinish = ""
	if finish == "" {
		return nil
	}
	sc.terminalSent = true
	// Observed tool calls outrank the status-derived reason, mirroring
	// non-stream chatToClaude (FR-006).
	reason := shared.TerminalReason(sc.toolsSeen, "tool_use", shared.FinishToClaudeStop(finish))
	// Always attach: sibling terminals never omit usage; fields zero when
	// upstream reported none (F-R6).
	input, output := int64(0), int64(0)
	var cacheRead *int64
	if sc.usage != nil {
		input = sc.usage.PromptTokens
		output = sc.usage.CompletionTokens
		if sc.usage.PromptDetails != nil {
			cacheRead = sc.usage.PromptDetails.CachedTokens
		}
	}
	return [][]byte{sc.claudeEm.MessageDelta(&reason,
		shared.ClaudeUsage(shared.ClampSubtract(input, cacheRead), output, cacheRead, nil))}
}

// stopText closes the open text content block, if any.
func (sc *StreamConverter) stopText() [][]byte {
	if !sc.textOpen {
		return nil
	}
	sc.textOpen = false
	return [][]byte{sc.claudeEm.ContentBlockStop(sc.textIndex)}
}

func (sc *StreamConverter) claudeTextStart(index int) []byte {
	return sc.claudeEm.ContentBlockStart(index, "text", map[string]any{"text": ""})
}

func (sc *StreamConverter) claudeTextDelta(index int, text string) []byte {
	return sc.claudeEm.ContentBlockDelta(index, map[string]any{"type": "text_delta", "text": text})
}

func (sc *StreamConverter) claudeToolStart(tool *streamTool) []byte {
	return sc.claudeEm.ContentBlockStart(tool.blockIndex, "tool_use",
		map[string]any{"id": tool.id, "name": tool.name, "input": map[string]any{}})
}

func (sc *StreamConverter) claudeToolDelta(tool *streamTool, args string) []byte {
	return sc.claudeEm.ContentBlockDelta(tool.blockIndex, map[string]any{"type": "input_json_delta", "partial_json": args})
}

func (sc *StreamConverter) finishClaudeBlocks() ([][]byte, *errclass.Error) {
	ids := make(map[string]bool, len(sc.tools))
	for _, block := range sc.claudeBlocks {
		if tool := block.tool; tool != nil {
			if tool.id == "" || tool.name == "" || ids[tool.id] {
				return nil, errclass.Translation("missing or duplicate Chat Completions tool identity")
			}
			ids[tool.id] = true
			if args := tool.args.String(); args != "" && !json.Valid([]byte(args)) {
				return nil, errclass.Translation("malformed Chat Completions tool arguments")
			}
		}
	}
	events := sc.stopText()
	for _, block := range sc.claudeBlocks {
		if tool := block.tool; tool == nil {
			events = append(events, sc.claudeTextStart(block.index), sc.claudeTextDelta(block.index, block.text.String()))
		} else if !tool.claudeOpen {
			events = append(events, sc.claudeToolStart(tool))
			if tool.args.Len() != 0 {
				events = append(events, sc.claudeToolDelta(tool, tool.args.String()))
			}
		}
		events = append(events, sc.claudeEm.ContentBlockStop(block.index))
	}
	sc.claudeBlocks = nil
	return events, nil
}

// ---- Chat Completions -> openai-response (Responses) stream (FR-006) ----

// responsesLine synthesizes Responses events: delta.content becomes
// response.output_text.delta, tool_calls argument fragments become
// response.function_call_arguments.delta keyed by item_id, and
// finish_reason holds response.completed — emitted at the next data
// line or [DONE] with prompt/completion tokens mapped to input/output
// usage (the standard include_usage trailer follows the finish_reason
// chunk); the trailer's own batch completes the stream and reports done,
// and [DONE] terminates the stream.
func (sc *StreamConverter) responsesLine(line string) ([][]byte, *errclass.Error) {
	data, ok := sseData(line)
	if !ok || data == "" {
		return nil, nil
	}
	if shared.IsSSEDone(data) {
		return sc.sseDoneEvents(), nil
	}
	chunk, eErr := sc.decodeChunk(data)
	if eErr != nil {
		return nil, eErr
	}
	if model := strings.TrimSpace(chunk.Model); model != "" {
		expected := sc.streamModel
		if expected == "" {
			sc.streamModel = model
			expected = sc.routeModel
		}
		if expected != "" && isDeepSeekModel(model) != isDeepSeekModel(expected) {
			if sc.reasoningSeen {
				return nil, errclass.Translation("Chat Completions stream model conflicts with reasoning model")
			}
			sc.modelConflict = true
		}
	}
	var events [][]byte
	if sc.heldFinish != "" && !defersTerminal(chunk) {
		// A post-finish chunk (typically the include_usage trailer)
		// flushes the deferred terminal so it carries the final counts.
		events = append(events, sc.responsesTerminal()...)
		if completesTerminal(chunk) {
			// The trailer's counts made response.completed complete, so the
			// Responses stream is over: report done instead of waiting for
			// a [DONE] the upstream may never send.
			sc.done = true
		}
	}
	if !sc.started && len(chunk.Choices) > 0 {
		sc.started = true
		sc.id = chunk.ID
		sc.model = sc.streamModel
		if sc.model == "" {
			sc.model = sc.routeModel
		}
		// Lifecycle parity with the Responses protocol: announce the
		// response before any deltas reference it (F18).
		events = append(events, sc.responsesEm().Created())
	}
	if len(chunk.Choices) == 0 {
		return events, nil
	}
	choice := chunk.Choices[0]
	reasoningModel := sc.streamModel
	if reasoningModel == "" {
		reasoningModel = sc.routeModel
	}
	if !sc.modelConflict && isDeepSeekModel(reasoningModel) && choice.Delta.ReasoningContent != "" {
		if sc.reasoningIndex < 0 {
			sc.reasoningIndex = sc.nextIndex
			sc.nextIndex++
			sc.reasoningID = reasoningItemID(sc.id)
			sc.reasoningSeen = true
			events = append(events, sc.responsesEm().ItemAdded(sc.reasoningIndex, map[string]any{
				"type": "reasoning", "id": sc.reasoningID, "summary": []any{},
			}))
			events = append(events, sc.responsesEm().ReasoningSummaryPartAdded(sc.reasoningID, sc.reasoningIndex))
		}
		sc.reasoningText.WriteString(choice.Delta.ReasoningContent)
		events = append(events, sc.responsesEm().ReasoningSummaryTextDelta(
			sc.reasoningID, sc.reasoningIndex, choice.Delta.ReasoningContent))
	}
	if choice.Delta.Content != "" {
		if sc.msgIndex < 0 {
			sc.msgIndex = sc.nextIndex
			sc.nextIndex++
			events = append(events, sc.responsesEm().ItemAdded(sc.msgIndex, map[string]any{
				"type": "message", "role": "assistant", "id": sc.id, "content": []any{},
			}))
		}
		sc.respText.WriteString(choice.Delta.Content)
		events = append(events, sc.responsesEm().TextDelta(sc.id, sc.msgIndex, choice.Delta.Content))
	}
	for _, tc := range choice.Delta.ToolCalls {
		t := sc.tools[tc.Index]
		if t == nil {
			t = &streamTool{blockIndex: sc.nextIndex, id: tc.ID, name: tc.Function.Name}
			sc.nextIndex++
			sc.tools[tc.Index] = t
			sc.toolsSeen = true
			sc.toolOrder = append(sc.toolOrder, tc.Index)
			// Announce the item before any arguments delta references it
			// (F18 lifecycle parity); call_id-only matches the canonical
			// native function_call shape (no "id" key).
			events = append(events, sc.responsesEm().ItemAdded(t.blockIndex, map[string]any{
				"type": "function_call", "call_id": t.id,
				"name": t.name, "arguments": "",
			}))
		}
		if tc.Function.Arguments != "" {
			t.args.WriteString(tc.Function.Arguments)
			if sc.respTools.IsCustom(t.name) {
				// Custom tool arguments stream as wrapped JSON
				// ({"input":"..."}) that only unwraps once complete:
				// only the newly-unwrapped input tail is emitted, so
				// raw wrapper tokens never leak into client deltas.
				if tail := shared.CustomInputTail(t.args.String(), &t.customEmitted); tail != "" {
					events = append(events, sc.responsesEm().InputDelta(t.id, t.blockIndex, tail))
				}
			} else {
				events = append(events, sc.responsesEm().ArgsDelta(t.id, t.blockIndex, tc.Function.Arguments))
			}
		}
	}
	if choice.FinishReason != "" && !sc.finished {
		sc.finished = true
		sc.heldFinish = choice.FinishReason
	}
	return events, nil
}

// responsesEm binds the shared Responses emitter kernel to the captured
// upstream chunk identity so this route's frames cannot diverge from the
// sibling Messages-route synthesizer (FR-006).
func (sc *StreamConverter) responsesEm() shared.ResponsesEventEmitter {
	return shared.ResponsesEventEmitter{ID: sc.id, Model: sc.model, Tools: sc.respTools}
}

// responsesTerminal renders the held Responses terminal exactly once,
// carrying the captured usage when any arrived before emission. A length
// finish emits response.incomplete with max_output_tokens details.
func (sc *StreamConverter) responsesTerminal() [][]byte {
	finish := sc.heldFinish
	sc.heldFinish = ""
	if finish == "" {
		return nil
	}
	// Status derives positionally from finish alone: length→incomplete,
	// else completed. Tool calls are represented by output items, not
	// status vocabulary (F-R2, Messages-route parity).
	status := shared.ResponseStatusFromCCFinish(finish)
	// Shared assembler: add each announced output item in its assigned index
	// order so response.completed.output matches the streaming announcements.
	oa := shared.NewOutputAssembler(sc.id, sc.respTools)
	toolsByIndex := make(map[int]*streamTool, len(sc.toolOrder))
	for _, idx := range sc.toolOrder {
		t := sc.tools[idx]
		toolsByIndex[t.blockIndex] = t
	}
	for outputIndex := 0; outputIndex < sc.nextIndex; outputIndex++ {
		switch {
		case sc.reasoningIndex == outputIndex:
			oa.AppendReasoning(sc.reasoningID, sc.reasoningText.String())
		case sc.msgIndex == outputIndex:
			oa.ReserveTextSlot()
		case toolsByIndex[outputIndex] != nil:
			t := toolsByIndex[outputIndex]
			oa.AppendFunctionCall(t.id, t.name, shared.DefaultArgs(t.args.String()))
		}
	}
	oa.AddText(sc.respText.String())
	// Always attach (F-R6): zero-valued fields when upstream sent none.
	input, outputTokens := int64(0), int64(0)
	if sc.usage != nil {
		input = sc.usage.PromptTokens
		outputTokens = sc.usage.CompletionTokens
	}
	var details shared.UsageDetails
	if sc.usage != nil {
		if sc.usage.PromptDetails != nil {
			details.CachedTokens = sc.usage.PromptDetails.CachedTokens
		}
		if sc.usage.CompletionDetails != nil {
			details.ReasoningTokens = sc.usage.CompletionDetails.ReasoningTokens
		}
	}
	usage := shared.NewResponsesUsageFrom(input, outputTokens, details)
	items := oa.Render()
	em := sc.responsesEm()
	var events [][]byte
	for idx, item := range items {
		v, ok := item.(shared.RespItem)
		if !ok {
			continue
		}
		switch v.Type {
		case "message":
			text := sc.respText.String()
			events = append(events, em.TextDone(v.ID, idx, text))
			events = append(events, em.ContentPartDone(v.ID, idx, text))
			events = append(events, em.ItemDone(idx, v))
		case "reasoning":
			text := ""
			if len(v.Summary) > 0 {
				text = v.Summary[0].Text
			}
			events = append(events,
				em.ReasoningSummaryTextDone(v.ID, idx, text),
				em.ReasoningSummaryPartDone(v.ID, idx, text),
				em.ItemDone(idx, v),
			)
		case "function_call":
			events = append(events, em.ArgsDone(v.CallID, idx, v.Name, v.Arguments))
			events = append(events, em.ItemDone(idx, v))
		case "custom_tool_call":
			events = append(events, em.InputDone(v.CallID, idx, v.Input))
			events = append(events, em.ItemDone(idx, v))
		}
	}
	return append(events, em.Completed(status, usage, items))
}
