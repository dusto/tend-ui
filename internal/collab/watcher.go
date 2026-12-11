package collab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/client"
)

const (
	watcherMinPluginToDaemon  = "0.8.0"
	watcherReconnectDelay     = 2 * time.Second
	watcherRevalidateInterval = 10 * time.Second
	jsonRPCMethodNotFound     = -32601
	maxLocalReadBytes         = 4 << 20 // 4 MiB safety cap for local fallback reads
)

var (
	// ErrInvalidDocStream is returned when Watch is given a non-doc:* stream ID.
	ErrInvalidDocStream = errors.New("collab: invalid doc stream id")
	// ErrCollabUnsupported is returned when the connected tendd predates collab.* RPCs.
	ErrCollabUnsupported = errors.New("collab: daemon does not support collaborative editing (collab.status unsupported)")
)

type collabStatusParams struct {
	URI string `json:"uri"`
}

// Watcher connects tend-ui's collab Tracker to the tend daemon: it implements
// DocFetcher (calling collab.status and file.read with a local file:// disk
// fallback) and subscribes to live doc:* event streams on demand, forwarding
// pushed events into Tracker. Safe for concurrent use.
type Watcher struct {
	dir     string
	socket  string // "" = default daemon socket
	tracker *Tracker

	mu                 sync.Mutex
	conn               *client.Conn
	epoch              string
	streams            map[api.StreamID]uint64 // watched doc:* stream -> last CursorSeq
	subscribed         map[api.StreamID]bool   // active subscriptions on current conn
	initializing       map[api.StreamID]bool   // streams mid-initial-subscribe
	ignoreThrough      map[api.StreamID]uint64 // suppress pre-snapshot replay <= tail
	watchedDocs        map[string]api.StreamID // watched URI -> doc:* stream
	retryDelay         time.Duration
	revalidateInterval time.Duration

	resub chan api.StreamID
	wake  chan struct{}
}

// NewWatcher returns a Watcher for the workspace containing dir.
func NewWatcher(dir string, tracker *Tracker) *Watcher {
	return NewWatcherWithSocket(dir, "", tracker)
}

// NewWatcherWithSocket is NewWatcher against an explicit daemon socket path
// (for tests).
func NewWatcherWithSocket(dir, socket string, tracker *Tracker) *Watcher {
	return &Watcher{
		dir:                dir,
		socket:             socket,
		tracker:            tracker,
		streams:            make(map[api.StreamID]uint64),
		subscribed:         make(map[api.StreamID]bool),
		initializing:       make(map[api.StreamID]bool),
		ignoreThrough:      make(map[api.StreamID]uint64),
		watchedDocs:        make(map[string]api.StreamID),
		retryDelay:         watcherReconnectDelay,
		revalidateInterval: watcherRevalidateInterval,
		resub:              make(chan api.StreamID, 16),
		wake:               make(chan struct{}, 1),
	}
}

// SetRetryDelay configures the backoff between failed subscribe/resubscribe
// attempts (primarily for tests).
func (w *Watcher) SetRetryDelay(d time.Duration) {
	if d <= 0 {
		return
	}
	w.mu.Lock()
	w.retryDelay = d
	w.mu.Unlock()
	w.signalWake()
}

// SetRevalidateInterval configures how often Run re-checks watched documents
// via collab.status to detect documents closed via :TendCollab off.
func (w *Watcher) SetRevalidateInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	w.mu.Lock()
	w.revalidateInterval = d
	w.mu.Unlock()
	w.signalWake()
}

// Status fetches a collaborative document's snapshot via collab.status.
func (w *Watcher) Status(ctx context.Context, uri string) (Document, error) {
	if uri == "" {
		return Document{}, errors.New("collab: uri is required")
	}
	conn, err := w.ensure(ctx)
	if err != nil {
		return Document{}, err
	}
	var doc Document
	if err := conn.Call(ctx, "collab.status", collabStatusParams{URI: uri}, &doc); err != nil {
		if isMethodNotFound(err) {
			return Document{}, fmt.Errorf("%w: %w", ErrCollabUnsupported, err)
		}
		return Document{}, err
	}
	if doc.URI == "" {
		doc.URI = uri
	}
	return doc, nil
}

// ReadDoc reads the live Markdown buffer via file.read when a session owns a
// section, falling back to reading a local regular file:// URI from disk so a
// freshly opened collaborative document renders even before any agent claims it.
func (w *Watcher) ReadDoc(ctx context.Context, uri string, sessionID api.SessionID) (string, error) {
	if uri == "" {
		return "", errors.New("collab: uri is required")
	}
	var rpcErr error
	if sessionID != "" {
		if conn, err := w.ensure(ctx); err == nil {
			var res api.FileReadResult
			rpcErr = conn.Call(ctx, "file.read", api.FileReadParams{SessionID: sessionID, URI: uri}, &res)
			if rpcErr == nil {
				return res.Content, nil
			}
		} else {
			rpcErr = err
		}
	}
	if content, err := readLocalFileURI(uri); err == nil {
		return content, nil
	} else if sessionID == "" {
		// Also try daemon file.read with empty sessionID (disk fallback on daemon
		// side) before surfacing the local read error.
		if conn, dialErr := w.ensure(ctx); dialErr == nil {
			var res api.FileReadResult
			if callErr := conn.Call(ctx, "file.read", api.FileReadParams{URI: uri}, &res); callErr == nil {
				return res.Content, nil
			}
		}
		return "", err
	}
	return "", rpcErr
}

// Watch seeds a collaborative document from collab.status and ReadDoc, records
// it in Tracker, and subscribes to its doc:* event stream for live updates.
// rawURI may be a file:// URI or a local path; streamID may be empty when
// collab.status supplies it. Repeated Watch calls for an already-subscribed
// stream preserve the existing subscription and cursor.
func (w *Watcher) Watch(ctx context.Context, rawURI string, streamID api.StreamID) (Document, error) {
	uri, err := NormalizeURI(rawURI, w.dir)
	if err != nil {
		return Document{}, err
	}
	if streamID != "" && !isDocStream(streamID) {
		return Document{}, fmt.Errorf("%w: %q", ErrInvalidDocStream, streamID)
	}
	conn, err := w.ensure(ctx)
	if err != nil {
		return Document{}, err
	}

	statusDoc, statusErr := w.Status(ctx, uri)
	if errors.Is(statusErr, ErrCollabUnsupported) {
		return Document{}, statusErr
	}

	effectiveStream := statusDoc.StreamID
	if !isDocStream(effectiveStream) && isDocStream(streamID) {
		effectiveStream = streamID
	}

	// Subscribe to the doc:* stream if not already actively subscribed on this
	// connection. On a fresh subscription, suppress historical replay <= Tail
	// and refresh collab.status afterwards so discarded proposals/comments from
	// a prior open/close cycle cannot be resurrected.
	if isDocStream(effectiveStream) {
		w.mu.Lock()
		alreadySub := w.subscribed[effectiveStream]
		if !alreadySub {
			if _, exists := w.streams[effectiveStream]; !exists {
				w.streams[effectiveStream] = 0
			}
			w.initializing[effectiveStream] = true
		}
		w.mu.Unlock()

		if !alreadySub {
			tail, subErr := w.subscribeStream(ctx, conn, effectiveStream)
			w.mu.Lock()
			delete(w.initializing, effectiveStream)
			if subErr == nil {
				w.subscribed[effectiveStream] = true
				if tail > w.ignoreThrough[effectiveStream] {
					w.ignoreThrough[effectiveStream] = tail
				}
				if tail > w.streams[effectiveStream] {
					w.streams[effectiveStream] = tail
				}
			}
			w.mu.Unlock()
			if subErr != nil {
				return Document{}, subErr
			}
			// Re-fetch authoritative status when the stream already had prior
			// history so nothing between the first status call and subscribe is
			// missed while replay <= tail is suppressed.
			if tail > 0 && statusErr == nil {
				if refreshed, refErr := w.Status(ctx, uri); refErr == nil {
					statusDoc = refreshed
				}
			}
		}
	}

	var readSess api.SessionID
	if statusErr == nil {
		for _, sec := range statusDoc.Sections {
			if sec.OwnerSessionID != "" {
				readSess = sec.OwnerSessionID
				break
			}
		}
	}
	content, readErr := w.ReadDoc(ctx, uri, readSess)
	if statusErr != nil && readErr != nil && streamID == "" {
		return Document{}, fmt.Errorf("collab: watch %s: status: %w; read: %w", uri, statusErr, readErr)
	}

	var doc Document
	if statusErr == nil {
		doc = statusDoc
	} else {
		doc = Document{URI: uri}
	}
	if doc.URI == "" {
		doc.URI = uri
	}
	if isDocStream(effectiveStream) {
		doc.StreamID = effectiveStream
	}
	if readErr == nil {
		doc.Markdown = content
		doc.HasMarkdown = true
		doc.Truncated = false
	}
	doc.UpdatedAt = time.Now().UTC()

	w.mu.Lock()
	w.watchedDocs[uri] = doc.StreamID
	w.mu.Unlock()

	if w.tracker != nil {
		w.tracker.Upsert(doc)
	}
	w.signalWake()

	if w.tracker != nil {
		if snap, ok := w.tracker.Get(uri); ok {
			return snap, nil
		}
	}
	return doc, nil
}

// Run maintains watched doc:* subscriptions across subscription drops, failed
// resubscribe retries, daemon reconnects, and periodic document revalidation
// until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context) {
	for ctx.Err() == nil {
		retryInterval, revalInterval := w.intervals()
		conn := w.currentConn()
		if conn == nil {
			if w.hasWatchedStreams() || w.hasWatchedDocs() {
				if _, err := w.ensure(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("tend-ui: collab watcher reconnect failed", "err", err)
				}
			}
			timer := time.NewTimer(retryInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-w.wake:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}

		// Retry any watched streams that failed to subscribe on a previous attempt.
		retryPending := w.retryUnsubscribed(ctx, conn)

		revalTimer := time.NewTimer(revalInterval)
		var retryCh <-chan time.Time
		var retryTimer *time.Timer
		if retryPending {
			retryTimer = time.NewTimer(retryInterval)
			retryCh = retryTimer.C
		}

		select {
		case <-ctx.Done():
			revalTimer.Stop()
			if retryTimer != nil {
				retryTimer.Stop()
			}
			return
		case <-conn.Done():
			revalTimer.Stop()
			if retryTimer != nil {
				retryTimer.Stop()
			}
			w.dropConn(conn)
			if w.hasWatchedStreams() || w.hasWatchedDocs() {
				backoff := time.NewTimer(retryInterval)
				select {
				case <-ctx.Done():
					backoff.Stop()
					return
				case <-backoff.C:
				}
			}
		case stream := <-w.resub:
			revalTimer.Stop()
			if retryTimer != nil {
				retryTimer.Stop()
			}
			if w.isWatched(stream) {
				if _, err := w.subscribeStream(ctx, conn, stream); err != nil && ctx.Err() == nil {
					slog.Warn("tend-ui: collab doc resubscribe failed, will retry", "stream", stream, "err", err)
				} else if err == nil {
					w.mu.Lock()
					if w.conn == conn {
						w.subscribed[stream] = true
					}
					w.mu.Unlock()
				}
			}
		case <-retryCh:
			revalTimer.Stop()
		case <-revalTimer.C:
			if retryTimer != nil {
				retryTimer.Stop()
			}
			w.revalidateDocs(ctx, conn)
		case <-w.wake:
			revalTimer.Stop()
			if retryTimer != nil {
				retryTimer.Stop()
			}
		}
	}
}

// Close closes the underlying daemon connection, if open.
func (w *Watcher) Close() error {
	w.mu.Lock()
	conn := w.conn
	w.conn = nil
	w.subscribed = make(map[api.StreamID]bool)
	w.mu.Unlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}

func (w *Watcher) ensure(ctx context.Context) (*client.Conn, error) {
	w.mu.Lock()
	if w.conn != nil {
		select {
		case <-w.conn.Done():
			w.conn = nil
			w.subscribed = make(map[api.StreamID]bool)
		default:
			conn := w.conn
			w.mu.Unlock()
			return conn, nil
		}
	}
	w.mu.Unlock()

	conn, err := client.Dial(ctx, client.Options{
		Socket:            w.socket,
		ClientID:          "tend-ui-collab",
		MinPluginToDaemon: watcherMinPluginToDaemon,
		OnNotify:          w.onNotify,
	})
	if err != nil {
		return nil, err
	}

	var ws api.WorkspaceInfo
	if err := conn.Call(ctx, "workspace.open", api.WorkspaceOpenParams{Dir: w.dir}, &ws); err != nil {
		_ = conn.Close()
		return nil, err
	}

	w.mu.Lock()
	if w.conn != nil {
		existing := w.conn
		w.mu.Unlock()
		_ = conn.Close()
		return existing, nil
	}
	w.conn = conn
	w.subscribed = make(map[api.StreamID]bool)
	if string(ws.DaemonEpoch) != w.epoch {
		w.epoch = string(ws.DaemonEpoch)
		for s := range w.streams {
			w.streams[s] = 0
		}
		w.ignoreThrough = make(map[api.StreamID]uint64)
	}
	streams := make([]api.StreamID, 0, len(w.streams))
	for s := range w.streams {
		streams = append(streams, s)
	}
	w.mu.Unlock()

	for _, s := range streams {
		if _, err := w.subscribeStream(ctx, conn, s); err != nil {
			slog.Warn("tend-ui: collab doc subscribe on reconnect failed, will retry", "stream", s, "err", err)
			continue
		}
		w.mu.Lock()
		if w.conn == conn {
			w.subscribed[s] = true
		}
		w.mu.Unlock()
	}
	return conn, nil
}

func (w *Watcher) subscribeStream(ctx context.Context, conn *client.Conn, stream api.StreamID) (uint64, error) {
	w.mu.Lock()
	from := w.streams[stream]
	w.mu.Unlock()

	var res api.EventsSubscribeResult
	err := conn.Call(ctx, "events.subscribe",
		api.EventsSubscribeParams{StreamID: stream, LastSeq: from}, &res)
	if err == nil || from == 0 {
		return res.Tail, err
	}
	resume := uint64(0)
	if e, ok := client.AsError(err); ok && e.Code == api.ErrCursorCompacted {
		var data api.CursorCompactedData
		if json.Unmarshal(e.Data, &data) == nil {
			resume = data.BoundarySeq
		}
	}
	w.mu.Lock()
	w.streams[stream] = resume
	w.mu.Unlock()
	res = api.EventsSubscribeResult{}
	err = conn.Call(ctx, "events.subscribe",
		api.EventsSubscribeParams{StreamID: stream, LastSeq: resume}, &res)
	return res.Tail, err
}

func (w *Watcher) retryUnsubscribed(ctx context.Context, conn *client.Conn) bool {
	w.mu.Lock()
	var missing []api.StreamID
	for s := range w.streams {
		if !w.subscribed[s] && !w.initializing[s] {
			missing = append(missing, s)
		}
	}
	w.mu.Unlock()

	anyFailed := false
	for _, s := range missing {
		if _, err := w.subscribeStream(ctx, conn, s); err != nil {
			anyFailed = true
			if ctx.Err() == nil {
				slog.Warn("tend-ui: collab doc subscribe retry failed", "stream", s, "err", err)
			}
			continue
		}
		w.mu.Lock()
		if w.conn == conn {
			w.subscribed[s] = true
		}
		w.mu.Unlock()
	}
	return anyFailed
}

// revalidateDocs checks each watched URI via collab.status and closes documents
// that the daemon reports are no longer open (e.g. after :TendCollab off).
func (w *Watcher) revalidateDocs(ctx context.Context, conn *client.Conn) {
	w.mu.Lock()
	docs := make(map[string]api.StreamID, len(w.watchedDocs))
	for uri, stream := range w.watchedDocs {
		docs[uri] = stream
	}
	w.mu.Unlock()

	for uri, stream := range docs {
		if ctx.Err() != nil {
			return
		}
		var doc Document
		err := conn.Call(ctx, "collab.status", collabStatusParams{URI: uri}, &doc)
		if err == nil || !isDocNotOpenError(err) {
			continue
		}
		w.stopWatching(ctx, conn, uri, stream)
	}
}

func (w *Watcher) stopWatching(ctx context.Context, conn *client.Conn, uri string, stream api.StreamID) {
	w.mu.Lock()
	delete(w.watchedDocs, uri)
	streamInUse := false
	for _, s := range w.watchedDocs {
		if s == stream {
			streamInUse = true
			break
		}
	}
	if stream != "" && !streamInUse {
		delete(w.streams, stream)
		delete(w.subscribed, stream)
		delete(w.ignoreThrough, stream)
		delete(w.initializing, stream)
	}
	w.mu.Unlock()

	if stream != "" && !streamInUse && conn != nil {
		_ = conn.Call(ctx, "events.unsubscribe", api.EventsUnsubscribeParams{StreamID: stream}, nil)
	}
	if w.tracker != nil {
		w.tracker.Close(uri)
	}
}

func (w *Watcher) onNotify(method string, params json.RawMessage) {
	switch method {
	case "event.push":
		var p api.EventPushParams
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		w.mu.Lock()
		_, watched := w.streams[p.Event.StreamID]
		if watched && p.Event.CursorSeq > w.streams[p.Event.StreamID] {
			w.streams[p.Event.StreamID] = p.Event.CursorSeq
		}
		suppressed := w.initializing[p.Event.StreamID] || (p.Event.Seq > 0 && p.Event.Seq <= w.ignoreThrough[p.Event.StreamID])
		w.mu.Unlock()
		if !watched || suppressed || w.tracker == nil {
			return
		}
		if _, err := w.tracker.HandleEvent(p.Event); err != nil {
			slog.Warn("tend-ui: bad doc stream event", "stream", p.Event.StreamID, "type", p.Event.Type, "err", err)
		}
	case "event.subscription_closed":
		var p api.SubscriptionClosedParams
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		w.mu.Lock()
		_, watched := w.streams[p.StreamID]
		if watched {
			w.subscribed[p.StreamID] = false
		}
		w.mu.Unlock()
		if !watched {
			return
		}
		select {
		case w.resub <- p.StreamID:
		default:
			w.signalWake()
		}
	}
}

func (w *Watcher) intervals() (retry, reval time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.retryDelay, w.revalidateInterval
}

func (w *Watcher) signalWake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *Watcher) currentConn() *client.Conn {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.conn
}

func (w *Watcher) dropConn(c *client.Conn) {
	w.mu.Lock()
	if w.conn == c {
		w.conn = nil
		w.subscribed = make(map[api.StreamID]bool)
	}
	w.mu.Unlock()
}

func (w *Watcher) hasWatchedStreams() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.streams) > 0
}

func (w *Watcher) hasWatchedDocs() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.watchedDocs) > 0
}

func (w *Watcher) isWatched(stream api.StreamID) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.streams[stream]
	return ok
}

func isMethodNotFound(err error) bool {
	if e, ok := client.AsError(err); ok {
		if e.Code == jsonRPCMethodNotFound {
			return true
		}
		return strings.Contains(strings.ToLower(e.Message), "method not found")
	}
	return false
}

func isDocNotOpenError(err error) bool {
	if e, ok := client.AsError(err); ok {
		msg := strings.ToLower(e.Message)
		return strings.Contains(msg, "not open") || strings.Contains(msg, "not found")
	}
	return false
}

// readLocalFileURI reads a local regular file referenced by a file:// URI.
func readLocalFileURI(rawURI string) (string, error) {
	u, err := url.Parse(rawURI)
	if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || u.Path == "" {
		return "", fmt.Errorf("collab: invalid local file URI %q", rawURI)
	}
	path := filepath.Clean(u.Path)
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("collab: %q is not a regular file", path)
	}
	if info.Size() > maxLocalReadBytes {
		return "", fmt.Errorf("collab: %q exceeds preview size limit (%d bytes)", path, maxLocalReadBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
