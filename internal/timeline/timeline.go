package timeline

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/client"

	"github.com/dusto/tend-ui/internal/bridge"
	"github.com/dusto/tend-ui/internal/session"
	"github.com/dusto/tend-ui/web/templates"
)

const (
	minPluginToDaemon = "0.8.0"
	reconnectDelay    = 2 * time.Second
)

var (
	errConnClosed = errors.New("timeline: daemon connection closed")
	errSwitch     = errors.New("timeline: session switched")
)

// clearFrame is an out-of-band SSE payload that empties the browser's timeline
// container on a session switch (htmx swaps it by id), so a new session's blocks
// do not append below the previous one's.
const clearFrame = `<div id="timeline" class="timeline" hx-swap-oob="innerHTML"></div>`

// Timeline follows one session's event stream on the daemon and pushes rendered
// timeline blocks to a Hub for the UI's /timeline SSE endpoint. It auto-picks a
// session (a running one, else the first) for the launch directory's workspace;
// a session picker arrives with the session-list surface. Cursor resume,
// subscription_closed re-subscribe, and reconnect mirror the workspace bridge.
type Timeline struct {
	dir string
	hub *bridge.Hub[string]

	mu      sync.Mutex // guards coalescer across the read + Run goroutines
	coal    *coalescer
	stream  api.StreamID // the session stream currently followed
	epoch   string
	lastSeq atomic.Uint64

	// selected is the session the user chose to follow, or "" for auto-pick.
	selected atomic.Pointer[api.SessionID]
	// current is the session id actually being followed (for the rail highlight).
	current atomic.Pointer[api.SessionID]
	// switchCh signals the follow loop to re-pick after a Select.
	switchCh chan struct{}

	// usage is the followed session's latest token/context accounting, updated
	// from its stream's usage events (guarded by mu) and read by the header.
	usage session.Usage

	// tools is the followed session's tool calls in order, for the jump-index.
	// Guarded by mu; reset on a session switch.
	tools   []session.ToolRef
	toolIdx map[string]int // tool_call_id -> index in tools

	// onEvent is an optional observer invoked (outside mu) for every event on
	// the followed session stream (used to forward live session artifact_written
	// updates into the collaborative document tracker). isReplay is true for
	// historical events replayed when attaching to a stream from seq 0.
	onEvent     func(ev api.Event, isReplay bool)
	subscribing bool
	replayUntil uint64
}

// New returns a Timeline that pushes rendered blocks to hub. Rich artifacts
// render as a note (no sandbox); use NewWithPreview to render them live.
func New(dir string, hub *bridge.Hub[string]) *Timeline {
	return NewWithPreview(dir, hub, nil)
}

// NewWithPreview is New with a sandbox previewer, so rich artifacts (HTML, SVG)
// render live in a sandboxed iframe. prev may be nil.
func NewWithPreview(dir string, hub *bridge.Hub[string], prev Previewer) *Timeline {
	t := &Timeline{dir: dir, hub: hub, switchCh: make(chan struct{}, 1)}
	t.coal = newCoalescer(func(html string) { hub.Broadcast(html) }, prev)
	return t
}

// Select tells the timeline to follow session id (replacing the auto-pick). The
// follow loop switches without waiting for a reconnect.
func (t *Timeline) Select(id api.SessionID) {
	sid := id
	t.selected.Store(&sid)
	select {
	case t.switchCh <- struct{}{}:
	default:
	}
}

// Current returns the session the timeline is currently following, or "" when it
// has no session yet.
func (t *Timeline) Current() api.SessionID {
	if p := t.current.Load(); p != nil {
		return *p
	}
	return ""
}

// Usage returns the followed session's latest token/context accounting.
func (t *Timeline) Usage() session.Usage {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.usage
}

// ToolCalls returns the followed session's tool calls, in order, for the
// jump-index. The slice is a copy safe to render without the lock.
func (t *Timeline) ToolCalls() []session.ToolRef {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]session.ToolRef, len(t.tools))
	copy(out, t.tools)
	return out
}

// SetEventSink registers (or clears, when nil) an observer that receives every
// event delivered on the currently followed session stream, along with whether
// the event was part of a historical replay from seq 0.
func (t *Timeline) SetEventSink(fn func(ev api.Event, isReplay bool)) {
	t.mu.Lock()
	t.onEvent = fn
	t.mu.Unlock()
}

// Run connects and follows until ctx is cancelled, reconnecting with a fixed
// backoff (which also re-picks the session if the current one is gone).
func (t *Timeline) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := t.follow(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("tend-ui: timeline session ended, reconnecting", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(reconnectDelay):
		}
	}
}

func (t *Timeline) follow(ctx context.Context) error {
	resub := make(chan struct{}, 1)
	conn, err := client.Dial(ctx, client.Options{
		ClientID:          "tend-ui-timeline",
		MinPluginToDaemon: minPluginToDaemon,
		OnNotify: func(method string, params json.RawMessage) {
			t.onNotify(method, params, resub)
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	var ws api.WorkspaceInfo
	if err := conn.Call(ctx, "workspace.open", api.WorkspaceOpenParams{Dir: t.dir}, &ws); err != nil {
		return err
	}

	// Follow the selected (or auto-picked) session; re-pick and re-subscribe in
	// place when the user switches, without dropping the connection.
	for ctx.Err() == nil {
		sess, ok, err := t.pick(ctx, conn)
		if err != nil {
			return err
		}
		if !ok {
			// No session to follow yet: wait for a switch (a select or a new
			// session appearing) rather than busy-looping.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-conn.Done():
				return errConnClosed
			case <-t.switchCh:
				continue
			case <-time.After(reconnectDelay):
				continue
			}
		}
		// On a switch, stop the daemon delivering the old session's stream before
		// following the new one (a filter in onNotify handles any in-flight frames).
		prev := t.stream
		t.setStream(sess, string(ws.DaemonEpoch))
		if prev != "" && prev != t.stream {
			if err := conn.Call(ctx, "events.unsubscribe", api.EventsUnsubscribeParams{StreamID: prev}, nil); err != nil {
				return err
			}
		}
		if err := t.subscribe(ctx, conn); err != nil {
			return err
		}
		slog.Info("tend-ui: following session timeline",
			"session", sess.SessionID, "stream", sess.StreamID, "from_seq", t.lastSeq.Load())

		if err := t.serve(ctx, conn, resub); err != nil {
			if errors.Is(err, errSwitch) {
				continue
			}
			return err
		}
	}
	return ctx.Err()
}

// serve blocks relaying the current stream until the connection or ctx ends, a
// re-subscribe is needed (same stream), or the user switches sessions (errSwitch,
// so the caller re-picks).
func (t *Timeline) serve(ctx context.Context, conn *client.Conn, resub chan struct{}) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-conn.Done():
			return errConnClosed
		case <-t.switchCh:
			return errSwitch
		case <-resub:
			if err := t.subscribe(ctx, conn); err != nil {
				return err
			}
		}
	}
}

// setStream points the timeline at sess's stream. When the stream (or the daemon
// epoch) changed it resets the cursor and the coalescer buffer and tells the
// browser to clear the old session's blocks, so a switch does not interleave two
// sessions.
func (t *Timeline) setStream(sess api.SessionInfo, epoch string) {
	sid := sess.SessionID
	t.current.Store(&sid)
	if sess.StreamID == t.stream && epoch == t.epoch {
		return
	}
	t.mu.Lock()
	t.stream = sess.StreamID
	t.epoch = epoch
	t.lastSeq.Store(0)
	t.subscribing = false
	t.replayUntil = 0
	t.coal.reset()
	t.usage = session.Usage{} // a new session starts with no accounting
	t.tools = nil
	t.toolIdx = map[string]int{}
	t.mu.Unlock()
	t.hub.Broadcast(clearFrame)
}

// pick chooses the session to follow: the user's selection if it still exists,
// otherwise a running session, otherwise the first listed. It lists DAEMON-WIDE
// (empty workspace id) to match the rail, so a session the rail shows from any
// workspace can actually be followed — session streams are keyed by session id,
// not workspace, so subscribing to the chosen session's stream works regardless
// of which workspace it belongs to.
func (t *Timeline) pick(ctx context.Context, conn *client.Conn) (api.SessionInfo, bool, error) {
	var res api.SessionListResult
	if err := conn.Call(ctx, "session.list", api.SessionListParams{}, &res); err != nil {
		return api.SessionInfo{}, false, err
	}
	if len(res.Sessions) == 0 {
		return api.SessionInfo{}, false, nil
	}
	if sel := t.selected.Load(); sel != nil {
		for _, s := range res.Sessions {
			if s.SessionID == *sel {
				return s, true, nil
			}
		}
	}
	for _, s := range res.Sessions {
		if s.Status == api.StatusRunning {
			return s, true, nil
		}
	}
	return res.Sessions[0], true, nil
}

// subscribe subscribes to the current stream from the cursor. A compacted cursor
// resumes at the daemon's summary boundary (older turns render as a summary
// block); any other resume failure falls back to a full replay once.
func (t *Timeline) subscribe(ctx context.Context, conn *client.Conn) error {
	from := t.lastSeq.Load()
	if from == 0 {
		t.mu.Lock()
		t.subscribing = true
		t.mu.Unlock()
	}
	var res api.EventsSubscribeResult
	err := conn.Call(ctx, "events.subscribe",
		api.EventsSubscribeParams{StreamID: t.stream, LastSeq: from}, &res)
	if from == 0 {
		t.mu.Lock()
		t.subscribing = false
		if err == nil {
			t.replayUntil = res.Tail
		}
		t.mu.Unlock()
	}
	if err == nil || from == 0 {
		return err
	}
	resume := uint64(0)
	if e, ok := client.AsError(err); ok && e.Code == api.ErrCursorCompacted {
		var data api.CursorCompactedData
		if json.Unmarshal(e.Data, &data) == nil {
			resume = data.BoundarySeq
		}
		slog.Warn("tend-ui: timeline cursor compacted, resuming at boundary", "from_seq", from, "boundary", resume)
	} else {
		slog.Warn("tend-ui: timeline resume failed, replaying from start", "from_seq", from, "err", err)
	}
	t.lastSeq.Store(resume)
	if resume == 0 {
		t.mu.Lock()
		t.subscribing = true
		t.mu.Unlock()
	}
	res = api.EventsSubscribeResult{}
	err = conn.Call(ctx, "events.subscribe",
		api.EventsSubscribeParams{StreamID: t.stream, LastSeq: resume}, &res)
	if resume == 0 {
		t.mu.Lock()
		t.subscribing = false
		if err == nil {
			t.replayUntil = res.Tail
		}
		t.mu.Unlock()
	}
	return err
}

// onNotify runs on the connection read goroutine. It advances the cursor and
// folds each event into the coalescer; subscription recovery is handed to the
// follow loop (a Call here would deadlock the read loop).
func (t *Timeline) onNotify(method string, params json.RawMessage, resub chan<- struct{}) {
	switch method {
	case "event.push":
		var p api.EventPushParams
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		// Only events for the stream we are currently following count. After a
		// session switch the old subscription is torn down, but frames the daemon
		// already sent for it can still be in flight; dropping them here keeps them
		// out of the new session's timeline and out of its cursor.
		t.mu.Lock()
		if p.Event.StreamID != t.stream {
			t.mu.Unlock()
			return
		}
		t.lastSeq.Store(p.Event.CursorSeq)
		t.applyUsage(p.Event)
		t.applyTools(p.Event)
		t.coal.handle(p.Event)
		sink := t.onEvent
		isReplay := t.subscribing || (p.Event.Seq > 0 && p.Event.Seq <= t.replayUntil)
		t.mu.Unlock()
		if sink != nil {
			sink(p.Event, isReplay)
		}
	case "event.subscription_closed":
		// Only a close for the stream we are currently following should trigger a
		// re-subscribe. A late close for a stream we switched away from must be
		// ignored, or it would needlessly re-subscribe (and reconnect) the new one.
		var p api.SubscriptionClosedParams
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		t.mu.Lock()
		stale := p.StreamID != t.stream
		t.mu.Unlock()
		if stale {
			return
		}
		select {
		case resub <- struct{}{}:
		default:
		}
	}
}

// applyUsage folds a usage event into t.usage. Called under t.mu (from onNotify),
// so it may read/write t.usage directly. Non-usage events are ignored.
func (t *Timeline) applyUsage(ev api.Event) {
	switch ev.Type {
	case "agent_context_usage":
		var p api.AgentContextUsage
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.usage.ContextUsed = p.UsedTokens
			t.usage.ContextWindow = p.WindowTokens
			t.usage.HasContext = true
		}
	case "agent_token_usage":
		var p api.AgentTokenUsage
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.usage.LastInput = p.InputTokens
			t.usage.LastOutput = p.OutputTokens
			t.usage.LastTotal = p.TotalTokens
			t.usage.HasToken = true
		}
	case "agent_prompt_usage":
		var p api.AgentPromptUsage
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.usage.PromptApprox = p.TokensApprox
			t.usage.HasPrompt = true
		}
	}
}

// applyTools tracks tool calls for the jump-index and reflects their status.
// Called under t.mu (from onNotify). A tool_call appends a ref; a
// tool_call_update updates its status and pushes an out-of-band status swap so
// the inline card reflects completion without re-rendering the whole timeline.
func (t *Timeline) applyTools(ev api.Event) {
	switch ev.Type {
	case "tool_call":
		var p api.ToolCall
		if json.Unmarshal(ev.Payload, &p) != nil || p.ToolCallID == "" {
			return
		}
		if t.toolIdx == nil {
			t.toolIdx = map[string]int{}
		}
		if _, seen := t.toolIdx[p.ToolCallID]; seen {
			return // replay re-delivery
		}
		t.toolIdx[p.ToolCallID] = len(t.tools)
		t.tools = append(t.tools, session.ToolRef{
			ID: p.ToolCallID, Name: p.Name, Kind: toolKind(p.Name),
			Arg: argSummary(p.RawInput), Full: argFull(p.RawInput), Status: "running",
		})
	case "tool_call_update":
		var p api.ToolCallUpdate
		if json.Unmarshal(ev.Payload, &p) != nil {
			return
		}
		i, ok := t.toolIdx[p.ToolCallID]
		if !ok {
			return
		}
		// Status and the refined title/input arrive on the same event or on
		// separate ones; apply and broadcast each independently. An empty status is
		// a no-status refine and must not blank the chip (guarded).
		if p.Status != "" {
			t.tools[i].Status = p.Status
			t.hub.Broadcast(render(templates.TLToolStatus(p.ToolCallID, p.Status, true)))
		}
		refined := false
		if p.Name != "" && p.Name != t.tools[i].Name {
			t.tools[i].Name = p.Name
			refined = true
		}
		if len(p.RawInput) > 0 {
			// The provider refined the tool's input (the initial tool_call carried an
			// empty one); update the card so it shows the real arguments, not {}.
			t.tools[i].Arg = argSummary(p.RawInput)
			t.tools[i].Full = argFull(p.RawInput)
			refined = true
		}
		if refined {
			t.hub.Broadcast(render(templates.TLToolRefine(p.ToolCallID, t.tools[i].Name, t.tools[i].Arg, t.tools[i].Full)))
		}
	}
}

// Previewer stores agent artifact content and returns a sandboxed URL that
// renders it. *preview.Server satisfies it. ok is false when there is nothing to
// preview.
type Previewer interface {
	URL(mediaType string, content []byte) (string, bool)
}

// previewURL returns the sandboxed iframe URL for a rich artifact, or "" when
// there is no previewer, no renderable content, or the type is not one the
// sandbox renders yet. Only the safe, self-contained text types are routed to the
// sandbox here (SVG, HTML); other rich types fall back to the note in TLArtifact.
func (c *coalescer) previewURL(a api.ArtifactWritten) string {
	if c.prev == nil || a.Content == "" || a.Truncated {
		return ""
	}
	mt, ok := previewMediaType(a.URI)
	if !ok {
		return ""
	}
	url, ok := c.prev.URL(mt, []byte(a.Content))
	if !ok {
		return ""
	}
	return url
}

// previewMediaType maps an artifact uri to the media type the sandbox serves it
// as, for the rich types the sandbox renders. Returns ok=false for types not yet
// supported (mermaid needs a bundled renderer; images are binary), which then
// render as a note.
func previewMediaType(uri string) (string, bool) {
	u := strings.TrimPrefix(uri, "file://")
	switch strings.ToLower(u[strings.LastIndexByte(u, '.')+1:]) {
	case "svg":
		return "image/svg+xml", true
	case "html", "htm":
		return "text/html; charset=utf-8", true
	}
	return "", false
}

// toolKind classifies a tool for the timeline filter: buffer mutations are
// "edit" (the Edits/Diffs tab), everything else "tool".
func toolKind(name string) string {
	switch name {
	case "write_buffer", "edit_buffer":
		return "edit"
	default:
		return "tool"
	}
}

// argKeys are the raw-input fields, in priority order, that make a good one-line
// tool summary: the file the editor tools touch, the command a shell runs, the
// pattern/query a search takes, the url a fetch hits, and so on. The first one
// present wins.
var argKeys = []string{
	"uri", "path", "file", "file_path",
	"command", "cmd",
	"pattern", "query", "q", "search",
	"url",
	"prompt", "text", "description", "message", "name",
}

// argSummary pulls a short human-facing argument out of a tool's raw input so the
// timeline shows what a tool did, not just its name. It prefers a known concise
// key (see argKeys) and otherwise falls back to the first scalar field, always
// truncated to one line. Returns "" only when there is nothing renderable.
func argSummary(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	for _, k := range argKeys {
		if v, ok := obj[k]; ok {
			if s := scalarString(v); s != "" {
				if k == "uri" || k == "path" || k == "file" || k == "file_path" {
					s = trimFileURI(s)
				}
				return clip(collapseWS(s), 140)
			}
		}
	}
	// Nothing well-known: surface the first scalar field as key=value so an
	// unfamiliar tool still shows a hint of its input.
	for k, v := range obj {
		if s := scalarString(v); s != "" {
			return clip(k+"="+collapseWS(s), 140)
		}
	}
	return ""
}

// scalarString renders a JSON scalar (string, number, bool) as a plain string;
// it returns "" for objects, arrays, and null so summaries stay one line.
func scalarString(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case bool, float64:
		return strings.TrimSpace(string(raw))
	default:
		return ""
	}
}

// argFull pretty-prints a tool's raw input for the expandable detail view, so the
// full call is available on demand. Returns "" when there is nothing to show.
func argFull(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return strings.TrimSpace(string(raw))
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return strings.TrimSpace(string(raw))
	}
	return string(out)
}

// collapseWS flattens runs of whitespace (newlines included) to single spaces so
// a multi-line command reads as one line in the summary.
func collapseWS(s string) string { return strings.Join(strings.Fields(s), " ") }

// clip truncates s to at most n runes, appending an ellipsis when it cuts.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// trimFileURI shows a file:// uri as a plain path (its basename-ish tail),
// falling back to the raw value for a non-file uri.
func trimFileURI(uri string) string {
	if p, ok := strings.CutPrefix(uri, "file://"); ok {
		return p
	}
	return uri
}

// reset clears any buffered chunk text (a switched stream must not merge into a
// half-built block).
func (c *coalescer) reset() {
	c.buf.Reset()
	c.kind = ""
}
