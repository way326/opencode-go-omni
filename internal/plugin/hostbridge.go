// Package plugin implements the CLIProxyAPI method dispatcher for the
// opencode-go provider (Milestone 3): registration, reconfiguration,
// model publication, catalog refresh scheduling, and host-callback bridging.
package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// RawCaller performs one host callback round-trip: method name plus JSON
// request bytes in, JSON envelope bytes out.
type RawCaller func(method string, payload []byte) ([]byte, error)

// HostBridge routes outbound traffic through the host callbacks
// "host.http.do", "host.http.do_stream", "host.log", and the stream
// helpers. Callers must never place API keys, auth headers, prompts, or
// tool args in Log messages or fields.
type HostBridge struct {
	call RawCaller
	// inFlight counts host-callback invocations whose goroutines may still
	// run — including callbacks orphaned past their deadline and the
	// abandon/drain cleanup spawned for them. handleShutdown waits on it
	// because Unix loaders free host_api and dlclose the plugin as soon as
	// the shutdown export returns; any goroutine still calling into the
	// host after that would crash the process.
	inFlight flightGroup

	streamMu      sync.Mutex
	streamClosing bool
	streams       map[*streamLifecycle]struct{}
}

// flightGroup publishes a closed channel for each generation that drains.
// Unlike a timed WaitGroup waiter, observing an old generation cannot race a
// fresh registration's first Add, and a timed wait needs no parked goroutine.
// Shutdown still closes admission before treating a drained generation as its
// final barrier.
type flightGroup struct {
	mu    sync.Mutex
	count int
	idle  chan struct{}
}

func (g *flightGroup) Add(delta int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if delta == 0 {
		return
	}
	if g.count+delta < 0 {
		panic("negative host in-flight count")
	}
	if g.count == 0 {
		g.idle = make(chan struct{})
	}
	g.count += delta
	if g.count == 0 {
		close(g.idle)
	}
}

func (g *flightGroup) Done() { g.Add(-1) }

func (g *flightGroup) idleChannel() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.idle == nil {
		g.idle = make(chan struct{})
		close(g.idle)
	}
	return g.idle
}

func (g *flightGroup) active() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.count
}

func (g *flightGroup) Wait() { <-g.idleChannel() }

// NewHostBridge wraps the injected raw host caller so the bridge satisfies
// catalog.HostClient. main.go wires it to the C host API after init;
// tests inject fakes.
func NewHostBridge(call RawCaller) *HostBridge {
	return &HostBridge{call: call}
}

// hostHTTPReq is the wire shape accepted by host.http.do / do_stream.
type hostHTTPReq struct {
	HostCallbackID string      `json:"host_callback_id,omitempty"`
	Method         string      `json:"method"`
	URL            string      `json:"url"`
	Headers        http.Header `json:"headers"`
	Body           []byte      `json:"body"`
}

type hostAuthListResponse struct {
	Files []pluginapi.HostAuthFileEntry `json:"files"`
}

// hostLogReq is the wire shape accepted by host.log.
type hostLogReq struct {
	Level   string         `json:"level"`
	Message string         `json:"message"`
	Fields  map[string]any `json:"fields"`
}

// AuthSave persists one plugin-owned auth record through the host. The host
// ABI replaces the whole JSON file and provides no compare-and-swap; callers
// must not treat this as protection against concurrent CPA/user writes. The
// credential is deliberately accepted only as JSON here and never belongs in
// logs or error text.
func (b *HostBridge) AuthSave(ctx context.Context, req pluginapi.HostAuthSaveRequest) error {
	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("host auth save failed: invalid request")
	}
	// A save may have reached the host before its context expires. Waiting here
	// keeps a timed-out or cancelled batch from starting another generation's
	// write while this one is still able to persist.
	raw, err := b.callBlocking(ctx, pluginabi.MethodHostAuthSave, payload)
	if err != nil {
		if strings.Contains(err.Error(), "timed out") {
			return fmt.Errorf("host auth save failed: timed out")
		}
		return fmt.Errorf("host auth save failed")
	}
	if _, err := decodeAuthHostEnvelope(raw, nil, "host auth save failed"); err != nil {
		return err
	}
	return nil
}

// AuthGet returns the physical JSON backing one AuthIndex. The response may
// contain credential material, so every transport or host failure is reduced
// to a fixed error that cannot echo the host's response body.
func (b *HostBridge) AuthGet(ctx context.Context, authIndex string) (pluginapi.HostAuthGetResponse, error) {
	authIndex = strings.TrimSpace(authIndex)
	if authIndex == "" {
		return pluginapi.HostAuthGetResponse{}, fmt.Errorf("host auth get failed: auth_index is required")
	}
	payload, err := json.Marshal(pluginapi.HostAuthGetRequest{AuthIndex: authIndex})
	if err != nil {
		return pluginapi.HostAuthGetResponse{}, fmt.Errorf("host auth get failed: invalid request")
	}
	raw, err := b.callWithTimeout(ctx, pluginabi.MethodHostAuthGet, payload)
	env, err := decodeAuthHostEnvelope(raw, err, "host auth get failed")
	if err != nil {
		return pluginapi.HostAuthGetResponse{}, err
	}
	if len(env.Result) == 0 {
		return pluginapi.HostAuthGetResponse{}, fmt.Errorf("host auth get failed: missing response body")
	}
	var resp pluginapi.HostAuthGetResponse
	if json.Unmarshal(env.Result, &resp) != nil {
		return pluginapi.HostAuthGetResponse{}, fmt.Errorf("host auth get failed: undecodable response body")
	}
	if resp.AuthIndex != authIndex {
		return pluginapi.HostAuthGetResponse{}, fmt.Errorf("host auth get failed: auth_index mismatch")
	}
	if len(resp.JSON) == 0 || bytes.Equal(bytes.TrimSpace(resp.JSON), []byte("null")) {
		return pluginapi.HostAuthGetResponse{}, fmt.Errorf("host auth get failed: missing auth json")
	}
	return resp, nil
}

// decodeAuthHostEnvelope validates an auth callback without trusting host
// supplied error text, which may contain credential data.
func decodeAuthHostEnvelope(raw []byte, callErr error, action string) (pluginabi.Envelope, error) {
	if callErr != nil {
		if strings.Contains(callErr.Error(), "timed out") {
			return pluginabi.Envelope{}, fmt.Errorf("%s: timed out", action)
		}
		return pluginabi.Envelope{}, fmt.Errorf("%s", action)
	}
	env, err := decodeEnvelope(raw)
	if err != nil {
		return pluginabi.Envelope{}, fmt.Errorf("%s: %w", action, err)
	}
	if !env.OK {
		return pluginabi.Envelope{}, fmt.Errorf("%s", action)
	}
	return env, nil
}

// AuthList returns the auth records currently known by CPA without modifying
// their files. Callers use stable names/IDs to avoid overwriting CPA-managed
// metadata during plugin registration.
func (b *HostBridge) AuthList(ctx context.Context) ([]pluginapi.HostAuthFileEntry, error) {
	payload, _ := json.Marshal(struct{}{})
	raw, callErr := b.callWithTimeout(ctx, pluginabi.MethodHostAuthList, payload)
	env, err := decodeAuthHostEnvelope(raw, callErr, "host auth list failed")
	if err != nil {
		return nil, err
	}
	var resp hostAuthListResponse
	if len(env.Result) > 0 && json.Unmarshal(env.Result, &resp) != nil {
		return nil, fmt.Errorf("host auth list failed: undecodable response body")
	}
	return resp.Files, nil
}

// hostStreamIDReq addresses an existing stream by its ID.
type hostStreamIDReq struct {
	StreamID string `json:"stream_id"`
}

// hostStreamStartResp decodes the host.http.do_stream result.
type hostStreamStartResp struct {
	StatusCode int         `json:"status_code"`
	Headers    http.Header `json:"headers,omitempty"`
	StreamID   string      `json:"stream_id,omitempty"`
}

// hostStreamReadResp decodes one host.http.stream_read result.
type hostStreamReadResp struct {
	Payload []byte `json:"payload,omitempty"`
	Error   string `json:"error,omitempty"`
	Done    bool   `json:"done,omitempty"`
}

// decodeEnvelope parses a host callback response envelope.
func decodeEnvelope(raw []byte) (pluginabi.Envelope, error) {
	var env pluginabi.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return pluginabi.Envelope{}, fmt.Errorf("undecodable host response")
	}
	return env, nil
}

// callWithTimeout runs one host callback under the attempt deadline. On ctx
// expiry it returns a timeout-classified error immediately; the orphaned
// callback goroutine's eventual result is discarded — the underlying host
// HTTP client governs actual teardown, and the goroutine exits when it
// returns (buffered channel, so it never leaks). The goroutine also
// recovers panics: a host-boundary crash must degrade to a redacted error,
// never escape into the host process.
func (b *HostBridge) callWithTimeout(ctx context.Context, method string, payload []byte) ([]byte, error) {
	raw, _, err := b.callWithTimeoutResult(ctx, method, payload, 0, nil)
	return raw, err
}

// callBlocking performs a callback that may have an irreversible host-side
// effect. Context cancellation is checked before the call, but once started
// the callback is allowed to return synchronously so callers never mistake an
// unknown side effect for a completed timeout.
func (b *HostBridge) callBlocking(ctx context.Context, method string, payload []byte) (raw []byte, err error) {
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("host call %s timed out", method)
	default:
	}
	b.inFlight.Add(1)
	defer b.inFlight.Done()
	defer func() {
		if recover() != nil {
			raw = nil
			err = fmt.Errorf("host callback panicked")
		}
	}()
	return b.call(method, payload)
}

// streamTimeoutGrace bounds how long a timed-out host.http.do_stream start
// SYNCHRONOUSLY waits for its orphaned callback: the host registers the
// upstream stream BEFORE surfacing its status, so a result landing just
// past the deadline is salvaged inline. Results landing later are not lost:
// they are handed to abandon on a background goroutine that closes any
// stream they name.
var streamTimeoutGrace = 3 * time.Second

// callWithTimeoutResult is callWithTimeout with an optional bounded grace
// window after ctx expiry: a result arriving within the window is returned
// with late=true so callers can salvage side effects (late-started streams);
// timeout semantics remain the caller's policy. When the window lapses the
// timeout error is returned immediately and abandon (if non-nil) later runs
// once with whatever the orphaned callback produces — however long that
// takes — so abandoned host side effects are released without delaying the
// caller. grace 0 with nil abandon behaves exactly as callWithTimeout.
//
// Every invocation holds one inFlight count from entry until it FULLY
// completes: the count is released only once the callback goroutine has
// exited AND its post-work is settled (result observed, abandon/drain
// cleanup finished including any late stream_close, or nothing pending).
// A callback parked inside the host therefore keeps shutdown waiting even
// when no abandon func was supplied.
func (b *HostBridge) callWithTimeoutResult(ctx context.Context, method string, payload []byte, grace time.Duration, abandon func(raw []byte)) ([]byte, bool, error) {
	type callResult struct {
		raw []byte
		err error
	}
	done := make(chan callResult, 1)
	b.inFlight.Add(1)
	var (
		hs      sync.Mutex
		exited  bool // callback goroutine has returned
		drained bool // post-work settled (observed / abandoned / none needed)
		letGo   bool // inFlight.Done already performed
	)
	maybeRelease := func() {
		if exited && drained && !letGo {
			letGo = true
			b.inFlight.Done()
		}
	}
	settle := func() {
		hs.Lock()
		drained = true
		maybeRelease()
		hs.Unlock()
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- callResult{err: fmt.Errorf("host callback panicked")}
			}
			hs.Lock()
			exited = true
			maybeRelease()
			hs.Unlock()
		}()
		raw, err := b.call(method, payload)
		done <- callResult{raw: raw, err: err}
	}()
	select {
	case res := <-done:
		settle()
		return res.raw, false, res.err
	case <-ctx.Done():
		if grace > 0 {
			t := time.NewTimer(grace)
			defer t.Stop()
			select {
			case res := <-done:
				settle()
				return res.raw, true, res.err
			case <-t.C:
			}
		}
		if abandon != nil {
			go func() {
				// Held until the host returns, however late: a parked
				// goroutine is acceptable, a leaked upstream stream is not.
				res := <-done
				abandon(res.raw)
				// Settled only after abandon fully completes, so shutdown
				// never outruns the late-ID stream_close.
				settle()
			}()
			return nil, false, fmt.Errorf("host call %s timed out", method)
		}
		// No abandon func: only the callback goroutine's exit remains.
		settle()
		return nil, false, fmt.Errorf("host call %s timed out", method)
	}
}

// WaitForInFlight blocks until every in-flight host-callback invocation has
// fully completed — including callbacks orphaned past their deadline and
// their abandon/drain cleanup — or timeout elapses, returning false on
// timeout. No waiter goroutine survives a timeout. handleShutdown calls this so
// the export does not return while our goroutines may still call into host
// memory that a Unix loader frees immediately afterwards.
func (b *HostBridge) WaitForInFlight(timeout time.Duration) bool {
	drained := b.inFlight.idleChannel()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-drained:
		return true
	case <-timer.C:
		return false
	}
}

// WaitForInFlightForever is the final shutdown barrier. The caller must first
// close admission and wait for synchronous RPCs/refresh work to exit, so no
// new top-level inFlight count can begin after the counter reaches zero.
func (b *HostBridge) WaitForInFlightForever() {
	b.inFlight.Wait()
}

// BeginShutdown closes stream/request admission and asks every registered
// lifecycle to clean up concurrently. Each registered lifecycle already has
// a live watchdog/owner count, so scheduling a finish cannot create a zero
// count window.
func (b *HostBridge) BeginShutdown() {
	b.streamMu.Lock()
	b.streamClosing = true
	streams := make([]*streamLifecycle, 0, len(b.streams))
	for stream := range b.streams {
		streams = append(streams, stream)
		b.inFlight.Add(1)
	}
	b.streamMu.Unlock()
	for _, stream := range streams {
		go func(stream *streamLifecycle) {
			defer b.inFlight.Done()
			stream.finish("plugin shutdown", "shutdown")
		}(stream)
	}
}

// ReopenAfterShutdown is used only after the previous bridge work fully
// drained, when a Windows host reuses an already-loaded DLL for registration.
func (b *HostBridge) ReopenAfterShutdown() {
	b.streamMu.Lock()
	b.streamClosing = false
	b.streams = nil
	b.streamMu.Unlock()
}

func (b *HostBridge) registerStreamLifecycle(stream *streamLifecycle) {
	b.streamMu.Lock()
	if b.streams == nil {
		b.streams = make(map[*streamLifecycle]struct{})
	}
	b.streams[stream] = struct{}{}
	closing := b.streamClosing
	if closing {
		b.inFlight.Add(1)
	}
	b.streamMu.Unlock()
	if closing {
		go func() {
			defer b.inFlight.Done()
			stream.finish("plugin shutdown", "shutdown")
		}()
	}
}

func (b *HostBridge) unregisterStreamLifecycle(stream *streamLifecycle) {
	b.streamMu.Lock()
	delete(b.streams, stream)
	b.streamMu.Unlock()
}

// reserveOperation atomically admits host I/O before shutdown closes the
// bridge and pins inFlight across the gap before callWithTimeoutResult adds
// its callback count. Cleanup operations use their lifecycle owner count and
// do not use this admission path.
func (b *HostBridge) reserveOperation() bool {
	b.streamMu.Lock()
	defer b.streamMu.Unlock()
	if b.streamClosing {
		return false
	}
	b.inFlight.Add(1)
	return true
}

func (b *HostBridge) isClosing() bool {
	b.streamMu.Lock()
	defer b.streamMu.Unlock()
	return b.streamClosing
}

// invoke marshals payload and performs the host callback under ctx through
// callWithTimeout, so EVERY invocation holds one inFlight count for the
// duration of its callback (the invariant documented on
// callWithTimeoutResult) and shutdown draining sees all of them.
// Normalizes every failure into a redacted error prefixed with what. Result
// decoding is left to callers because each method has a distinct result
// shape.
func (b *HostBridge) invoke(ctx context.Context, method string, payload any, what string) (pluginabi.Envelope, error) {
	payloadBytes, _ := json.Marshal(payload)
	raw, err := b.callWithTimeout(ctx, method, payloadBytes)
	if err != nil {
		return pluginabi.Envelope{}, fmt.Errorf("%s failed: %w", what, err)
	}
	env, err := decodeEnvelope(raw)
	if err != nil {
		return pluginabi.Envelope{}, fmt.Errorf("%s failed: %w", what, err)
	}
	if !env.OK {
		msg := ""
		if env.Error != nil {
			msg = env.Error.Message
		}
		return pluginabi.Envelope{}, fmt.Errorf("%s failed: %s", what, msg)
	}
	return env, nil
}

// Do issues an upstream HTTP request through the host callback
// "host.http.do"; transport-level failures surface as errors whose text is
// safe for logs (no keys, no response bodies).
func (b *HostBridge) Do(ctx context.Context, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	return b.DoWithCallback(ctx, req, "")
}

// DoWithCallback preserves CPA request context, cancellation, and logging.
// Native RPC host HTTP callbacks use the global CPA proxy setting; selected
// auth proxy overrides are not exposed by that host API in v8.0.28.
func (b *HostBridge) DoWithCallback(ctx context.Context, req pluginapi.HTTPRequest, callbackID string) (pluginapi.HTTPResponse, error) {
	if !b.reserveOperation() {
		return pluginapi.HTTPResponse{}, fmt.Errorf("host http do failed: plugin is shutting down")
	}
	defer b.inFlight.Done()
	env, err := b.invoke(ctx, pluginabi.MethodHostHTTPDo, hostHTTPReq{
		HostCallbackID: callbackID,
		Method:         req.Method, URL: req.URL, Headers: req.Headers, Body: req.Body,
	}, "host http do")
	if err != nil {
		return pluginapi.HTTPResponse{}, err
	}
	var resp pluginapi.HTTPResponse
	if len(env.Result) > 0 && json.Unmarshal(env.Result, &resp) != nil {
		return pluginapi.HTTPResponse{}, fmt.Errorf("host http do failed: undecodable response body")
	}
	return resp, nil
}

// DoStream opens an upstream HTTP stream via "host.http.do_stream" and
// returns the upstream status, headers, and UPSTREAM stream ID used with
// StreamRead/StreamClose. When the start callback outlives the attempt
// deadline, the host may still have registered the upstream stream before
// surfacing its status: DoStream waits streamTimeoutGrace for the orphaned
// callback and closes any stream it produced (F1), while still returning
// the timeout error for CPA retry handling; a result arriving after the
// grace window is closed by the background abandon goroutine instead, so
// no registered upstream stream ever leaks regardless of host latency.
func (b *HostBridge) DoStream(ctx context.Context, req pluginapi.HTTPRequest) (statusCode int, headers http.Header, upstreamStreamID string, err error) {
	return b.DoStreamWithCallback(ctx, req, "")
}

func (b *HostBridge) DoStreamWithCallback(ctx context.Context, req pluginapi.HTTPRequest, callbackID string) (statusCode int, headers http.Header, upstreamStreamID string, err error) {
	if !b.reserveOperation() {
		return 0, nil, "", fmt.Errorf("host http do_stream failed: plugin is shutting down")
	}
	defer b.inFlight.Done()
	payloadBytes, _ := json.Marshal(hostHTTPReq{
		HostCallbackID: callbackID,
		Method:         req.Method, URL: req.URL, Headers: req.Headers, Body: req.Body,
	})
	raw, late, err := b.callWithTimeoutResult(ctx, pluginabi.MethodHostHTTPDoStream, payloadBytes, streamTimeoutGrace, b.closeLateStream)
	if late {
		// Deadline already expired: whatever the orphaned start produced,
		// release its stream if any and report the timeout for CPA retry handling.
		b.closeLateStream(raw)
		return 0, nil, "", fmt.Errorf("host http do_stream failed: host call %s timed out", pluginabi.MethodHostHTTPDoStream)
	}
	if err != nil {
		return 0, nil, "", fmt.Errorf("host http do_stream failed: %w", err)
	}
	env, derr := decodeEnvelope(raw)
	if derr != nil {
		return 0, nil, "", fmt.Errorf("host http do_stream failed: %w", derr)
	}
	if !env.OK {
		msg := ""
		if env.Error != nil {
			msg = env.Error.Message
		}
		return 0, nil, "", fmt.Errorf("host http do_stream failed: %s", msg)
	}
	var out hostStreamStartResp
	if len(env.Result) > 0 && json.Unmarshal(env.Result, &out) != nil {
		return 0, nil, "", fmt.Errorf("host http do_stream failed: undecodable response body")
	}
	if b.isClosing() {
		if out.StreamID != "" {
			_ = b.StreamClose(out.StreamID)
		}
		return 0, nil, "", fmt.Errorf("host http do_stream failed: plugin is shutting down")
	}
	return out.StatusCode, out.Headers, out.StreamID, nil
}

// closeLateStream releases a do_stream result that completed after its
// attempt deadline — synchronously within the grace window or arbitrarily
// late via the orphan-cleanup goroutine: decode it best-effort and close
// the upstream stream the host registered for it, if any. Failures here
// are non-fatal — the timeout error already governs the caller's retry
// policy.
func (b *HostBridge) closeLateStream(raw []byte) {
	env, err := decodeEnvelope(raw)
	if err != nil || !env.OK || len(env.Result) == 0 {
		return
	}
	var out hostStreamStartResp
	if json.Unmarshal(env.Result, &out) != nil || out.StreamID == "" {
		return
	}
	_ = b.StreamClose(out.StreamID)
}

// StreamRead reads one chunk from an UPSTREAM stream opened by DoStream.
// errMsg carries an upstream-reported failure label; done reports a clean
// end of stream. context.Background() imposes no deadline — blocking is
// governed by upstream close semantics and the executor watchdog — but the
// callback still joins inFlight accounting so shutdown drains a read
// parked inside the host instead of dlclose-ing over its live FFI frame.
func (b *HostBridge) StreamRead(upstreamStreamID string) (payload []byte, errMsg string, done bool, err error) {
	if !b.reserveOperation() {
		return nil, "", false, fmt.Errorf("host http stream_read failed: plugin is shutting down")
	}
	defer b.inFlight.Done()
	env, err := b.invoke(context.Background(), pluginabi.MethodHostHTTPStreamRead,
		hostStreamIDReq{StreamID: upstreamStreamID}, "host http stream_read")
	if err != nil {
		return nil, "", false, err
	}
	var out hostStreamReadResp
	if len(env.Result) > 0 && json.Unmarshal(env.Result, &out) != nil {
		return nil, "", false, fmt.Errorf("host http stream_read failed: undecodable response body")
	}
	return out.Payload, out.Error, out.Done, nil
}

// StreamClose closes an UPSTREAM stream opened by DoStream; the result
// content is ignored. Like StreamRead: no deadline, but joins inFlight
// accounting so shutdown drains a close parked inside the host.
func (b *HostBridge) StreamClose(upstreamStreamID string) error {
	_, err := b.invoke(context.Background(), pluginabi.MethodHostHTTPStreamClose,
		hostStreamIDReq{StreamID: upstreamStreamID}, "host http stream_close")
	return err
}

// StreamEmit writes one chunk to a DOWNSTREAM stream (host-allocated ID
// received in executor.execute_stream requests). Bounded by emitTimeout:
// host downstream backpressure must surface as an error, not a wedged
// producer goroutine.
func (b *HostBridge) StreamEmit(downstreamStreamID string, payload []byte) error {
	if !b.reserveOperation() {
		return fmt.Errorf("host stream emit failed: plugin is shutting down")
	}
	defer b.inFlight.Done()
	req := struct {
		StreamID string `json:"stream_id"`
		Payload  []byte `json:"payload"`
	}{downstreamStreamID, payload}
	ctx, cancel := context.WithTimeout(context.Background(), emitTimeout)
	defer cancel()
	_, err := b.invoke(ctx, pluginabi.MethodHostStreamEmit, req, "host stream emit")
	return err
}

// StreamCloseDownstream terminates a DOWNSTREAM stream, optionally with a
// redacted error label. Bounded by emitTimeout like StreamEmit: on a wedged
// downstream consumer the close itself is what must not block.
func (b *HostBridge) StreamCloseDownstream(downstreamStreamID string, errMsg string) error {
	req := struct {
		StreamID string `json:"stream_id"`
		Error    string `json:"error,omitempty"`
	}{downstreamStreamID, errMsg}
	ctx, cancel := context.WithTimeout(context.Background(), emitTimeout)
	defer cancel()
	_, err := b.invoke(ctx, pluginabi.MethodHostStreamClose, req, "host stream close")
	return err
}

// logTimeout bounds every host.log callback, including the nil-ctx fast
// paths elsewhere in the bridge: a wedged host.log between lifecycle close
// and done would otherwise block the ticker goroutine and stall shutdown.
// Package var so tests can shrink it.
var logTimeout = 5 * time.Second

// emitTimeout bounds the downstream stream callbacks (stream emit / close):
// the pinned SDK executes them under context.Background() with no
// WriteTimeout, so a host whose downstream chunk consumer stops draining
// would otherwise park the execute_stream producer forever. Package var so
// tests can shrink it.
var emitTimeout = logTimeout

// Log forwards one diagnostic record to the host callback "host.log".
// message and fields must already be secret-free. Bounded by logTimeout;
// callers treat the returned error as best-effort.
func (b *HostBridge) Log(level, message string, fields map[string]any) error {
	ctx, cancel := context.WithTimeout(context.Background(), logTimeout)
	defer cancel()
	_, err := b.invoke(ctx, pluginabi.MethodHostLog,
		hostLogReq{Level: level, Message: message, Fields: fields}, "host log")
	return err
}
