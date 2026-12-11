package collab

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/client/clienttest"

	"github.com/dusto/tend-ui/internal/bridge"
)

func TestWatcherWatchSeedsFromStatusAndFileReadAndFollowsDocStream(t *testing.T) {
	const (
		docURI    = "file:///repo/docs/adr/0009.md"
		docStream = api.StreamID("doc:ws-1:0009")
	)

	var (
		mu          sync.Mutex
		subStream   api.StreamID
		readCount   int
		fileContent = "# ADR 0009\n\nInitial buffer."
	)

	srv := clienttest.New(t)
	srv.Handle("workspace.open", func(json.RawMessage) (any, error) {
		return api.WorkspaceInfo{WorkspaceID: "ws-1", DaemonEpoch: "ep-1"}, nil
	})
	srv.Handle("collab.status", func(params json.RawMessage) (any, error) {
		var p collabStatusParams
		_ = json.Unmarshal(params, &p)
		return Document{
			URI:       p.URI,
			StreamID:  docStream,
			ApplyMode: ApplyModeDirect,
			Sections: []Section{{
				SectionID:      "sec-1",
				Heading:        "Design",
				OwnerSessionID: "ses-1",
				State:          StateWorking,
			}},
		}, nil
	})
	srv.Handle("file.read", func(json.RawMessage) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		readCount++
		return api.FileReadResult{Content: fileContent, Open: true}, nil
	})
	srv.Handle("events.subscribe", func(params json.RawMessage) (any, error) {
		var p api.EventsSubscribeParams
		_ = json.Unmarshal(params, &p)
		mu.Lock()
		subStream = p.StreamID
		mu.Unlock()
		return api.EventsSubscribeResult{}, nil
	})

	hub := bridge.NewHub[Update]()
	ch, cancelSub := hub.Subscribe()
	defer cancelSub()

	tr := NewTracker(hub)
	w := NewWatcherWithSocket("/repo", srv.Socket(), tr)
	defer func() { _ = w.Close() }()
	tr.SetFetcher(w)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Invalid stream id is rejected cleanly before dialing.
	if _, err := w.Watch(ctx, docURI, "session:ses-1"); !errors.Is(err, ErrInvalidDocStream) {
		t.Fatalf("Watch(non-doc stream) err = %v, want ErrInvalidDocStream", err)
	}

	doc, err := w.Watch(ctx, docURI, "")
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	if doc.StreamID != docStream || doc.ApplyMode != ApplyModeDirect || doc.Markdown != "# ADR 0009\n\nInitial buffer." {
		t.Fatalf("Watch seeded doc = %+v", doc)
	}
	mu.Lock()
	gotSub := subStream
	mu.Unlock()
	if gotSub != docStream {
		t.Errorf("subscribed stream = %q, want %q", gotSub, docStream)
	}

	// Drain initial Upsert update.
	<-ch

	// Update file content on the daemon and simulate a pushed collab_section_applied
	// event arriving on the doc:* stream via onNotify.
	mu.Lock()
	fileContent = "# ADR 0009\n\nPatched live content."
	mu.Unlock()

	pushParams := mustJSON(t, api.EventPushParams{
		Event: api.Event{
			StreamID:  docStream,
			Seq:       1,
			CursorSeq: 1,
			Type:      EventSectionApplied,
			Payload: mustJSON(t, SectionAppliedEvent{
				URI:         docURI,
				SectionID:   "sec-1",
				SessionID:   "ses-1",
				SectionHash: "newhash",
			}),
		},
	})
	w.onNotify("event.push", pushParams)

	// Wait for the DocFetcher refresh triggered by collab_section_applied.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case u := <-ch:
			if u.Document.Markdown == "# ADR 0009\n\nPatched live content." {
				mu.Lock()
				reads := readCount
				mu.Unlock()
				if reads < 2 {
					t.Errorf("expected at least 2 file.read calls (seed + refresh), got %d", reads)
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for live file.read refresh after collab_section_applied")
		}
	}
}

func TestWatcherSubscriptionClosedResubscribesFromCursor(t *testing.T) {
	const docStream = api.StreamID("doc:ws-1:resub")

	var (
		mu       sync.Mutex
		subCalls []uint64
		resubbed = make(chan struct{}, 1)
	)
	srv := clienttest.New(t)
	srv.Handle("workspace.open", func(json.RawMessage) (any, error) {
		return api.WorkspaceInfo{WorkspaceID: "ws-1", DaemonEpoch: "ep-1"}, nil
	})
	srv.Handle("collab.status", func(json.RawMessage) (any, error) {
		return Document{URI: "file:///repo/a.md", StreamID: docStream}, nil
	})
	srv.Handle("file.read", func(json.RawMessage) (any, error) {
		return api.FileReadResult{Content: "# A"}, nil
	})
	srv.Handle("events.subscribe", func(params json.RawMessage) (any, error) {
		var p api.EventsSubscribeParams
		_ = json.Unmarshal(params, &p)
		mu.Lock()
		subCalls = append(subCalls, p.LastSeq)
		n := len(subCalls)
		mu.Unlock()
		if n >= 2 {
			select {
			case resubbed <- struct{}{}:
			default:
			}
		}
		return api.EventsSubscribeResult{}, nil
	})

	tr := NewTracker(nil)
	w := NewWatcherWithSocket("/repo", srv.Socket(), tr)
	defer func() { _ = w.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(runDone)
	}()

	if _, err := w.Watch(ctx, "file:///repo/a.md", docStream); err != nil {
		cancel()
		t.Fatalf("Watch: %v", err)
	}

	// Advance cursor via pushed event, then signal subscription_closed.
	w.onNotify("event.push", mustJSON(t, api.EventPushParams{
		Event: api.Event{
			StreamID:  docStream,
			Seq:       7,
			CursorSeq: 7,
			Type:      EventAgentStatus,
			Payload:   mustJSON(t, AgentStatusEvent{URI: "file:///repo/a.md", SectionID: "s1", State: StateWorking}),
		},
	}))
	w.onNotify("event.subscription_closed", mustJSON(t, api.SubscriptionClosedParams{StreamID: docStream}))

	select {
	case <-resubbed:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for doc stream resubscribe")
	}
	cancel()
	<-runDone

	mu.Lock()
	defer mu.Unlock()
	if len(subCalls) < 2 || subCalls[0] != 0 || subCalls[1] != 7 {
		t.Errorf("subscribe cursors = %v, want [0 7]", subCalls)
	}
}

func TestWatcherSurfacesUnsupportedDaemon(t *testing.T) {
	srv := clienttest.New(t)
	srv.Handle("workspace.open", func(json.RawMessage) (any, error) {
		return api.WorkspaceInfo{WorkspaceID: "ws-1", DaemonEpoch: "ep-1"}, nil
	})
	srv.Handle("collab.status", func(json.RawMessage) (any, error) {
		return nil, clienttest.ErrorData(jsonRPCMethodNotFound, "method not found: collab.status", nil)
	})

	w := NewWatcherWithSocket("/repo", srv.Socket(), NewTracker(nil))
	defer func() { _ = w.Close() }()

	_, err := w.Watch(context.Background(), "file:///repo/adr.md", "")
	if !errors.Is(err, ErrCollabUnsupported) {
		t.Fatalf("Watch on old daemon err = %v, want ErrCollabUnsupported", err)
	}
}

func TestWatcherLoadsLocalFileWhenNoSectionOwner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "adr-local.md")
	if err := os.WriteFile(path, []byte("# Local ADR\n\nLoaded before any agent owns a section."), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	wantURI, err := NormalizeURI(path, dir)
	if err != nil {
		t.Fatalf("NormalizeURI: %v", err)
	}

	srv := clienttest.New(t)
	srv.Handle("workspace.open", func(json.RawMessage) (any, error) {
		return api.WorkspaceInfo{WorkspaceID: "ws-1", DaemonEpoch: "ep-1"}, nil
	})
	srv.Handle("collab.status", func(json.RawMessage) (any, error) {
		return Document{
			URI:       wantURI,
			StreamID:  "doc:ws-1:local",
			ApplyMode: ApplyModeStaged,
			// No OwnerSessionID on any section yet!
			Sections: []Section{{SectionID: "sec-1", Heading: "Context"}},
		}, nil
	})
	srv.Handle("events.subscribe", func(json.RawMessage) (any, error) {
		return api.EventsSubscribeResult{}, nil
	})

	tr := NewTracker(nil)
	w := NewWatcherWithSocket(dir, srv.Socket(), tr)
	defer func() { _ = w.Close() }()

	// Pass raw local path (not file://) to verify NormalizeURI + local disk fallback.
	doc, err := w.Watch(context.Background(), path, "")
	if err != nil {
		t.Fatalf("Watch(local path): %v", err)
	}
	if doc.URI != wantURI {
		t.Errorf("URI = %q, want %q", doc.URI, wantURI)
	}
	if doc.Markdown != "# Local ADR\n\nLoaded before any agent owns a section." {
		t.Errorf("Markdown = %q", doc.Markdown)
	}
}

func TestWatcherRepeatedWatchPreservesSubscriptionAndCursor(t *testing.T) {
	const (
		uri    = "file:///repo/a.md"
		stream = api.StreamID("doc:ws-1:repeat")
	)
	var subCount atomic.Int32
	srv := clienttest.New(t)
	srv.Handle("workspace.open", func(json.RawMessage) (any, error) {
		return api.WorkspaceInfo{WorkspaceID: "ws-1", DaemonEpoch: "ep-1"}, nil
	})
	srv.Handle("collab.status", func(json.RawMessage) (any, error) {
		return Document{URI: uri, StreamID: stream}, nil
	})
	srv.Handle("file.read", func(json.RawMessage) (any, error) {
		return api.FileReadResult{Content: "# A"}, nil
	})
	srv.Handle("events.subscribe", func(json.RawMessage) (any, error) {
		subCount.Add(1)
		return api.EventsSubscribeResult{}, nil
	})

	tr := NewTracker(nil)
	w := NewWatcherWithSocket("/repo", srv.Socket(), tr)
	defer func() { _ = w.Close() }()

	if _, err := w.Watch(context.Background(), uri, ""); err != nil {
		t.Fatalf("first Watch: %v", err)
	}
	// Advance cursor to 5.
	w.onNotify("event.push", mustJSON(t, api.EventPushParams{
		Event: api.Event{
			StreamID:  stream,
			Seq:       5,
			CursorSeq: 5,
			Type:      EventAgentStatus,
			Payload:   mustJSON(t, AgentStatusEvent{URI: uri, SectionID: "s1", State: StateWorking}),
		},
	}))

	// Second Watch must reuse the active subscription without resubscribing or resetting cursor.
	if _, err := w.Watch(context.Background(), uri, ""); err != nil {
		t.Fatalf("second Watch: %v", err)
	}
	if got := subCount.Load(); got != 1 {
		t.Errorf("events.subscribe called %d times, want 1", got)
	}
	w.mu.Lock()
	cur := w.streams[stream]
	w.mu.Unlock()
	if cur != 5 {
		t.Errorf("cursor = %d, want 5 preserved across repeated Watch", cur)
	}
}

func TestWatcherSuppressesHistoricalReplayBeforeSnapshot(t *testing.T) {
	const (
		uri    = "file:///repo/reopened.md"
		stream = api.StreamID("doc:ws-1:reopened")
	)
	srv := clienttest.New(t)
	srv.Handle("workspace.open", func(json.RawMessage) (any, error) {
		return api.WorkspaceInfo{WorkspaceID: "ws-1", DaemonEpoch: "ep-1"}, nil
	})
	srv.Handle("collab.status", func(json.RawMessage) (any, error) {
		// Re-opened document has NO proposals and NO comments.
		return Document{URI: uri, StreamID: stream, ApplyMode: ApplyModeStaged}, nil
	})
	srv.Handle("file.read", func(json.RawMessage) (any, error) {
		return api.FileReadResult{Content: "# Reopened"}, nil
	})
	srv.Handle("events.subscribe", func(json.RawMessage) (any, error) {
		// Prior open/close cycle left seq 1..10 in the stream log.
		return api.EventsSubscribeResult{Tail: 10}, nil
	})

	tr := NewTracker(nil)
	w := NewWatcherWithSocket("/repo", srv.Socket(), tr)
	defer func() { _ = w.Close() }()

	if _, err := w.Watch(context.Background(), uri, ""); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// Historical replayed events (seq <= 10) must NOT resurrect old proposals or comments.
	w.onNotify("event.push", mustJSON(t, api.EventPushParams{
		Event: api.Event{
			StreamID:  stream,
			Seq:       4,
			CursorSeq: 4,
			Type:      EventProposalCreated,
			Payload: mustJSON(t, ProposalCreatedEvent{
				URI:      uri,
				Proposal: Proposal{ProposalID: "old-p", SectionID: "s1", Summary: "zombie proposal"},
			}),
		},
	}))
	w.onNotify("event.push", mustJSON(t, api.EventPushParams{
		Event: api.Event{
			StreamID:  stream,
			Seq:       10,
			CursorSeq: 10,
			Type:      EventCommentAdded,
			Payload: mustJSON(t, CommentAddedEvent{
				URI:     uri,
				Comment: Comment{CommentID: "old-c", SectionID: "s1", Body: "zombie comment"},
			}),
		},
	}))
	// New live event (seq 11 > Tail 10) MUST be applied.
	w.onNotify("event.push", mustJSON(t, api.EventPushParams{
		Event: api.Event{
			StreamID:  stream,
			Seq:       11,
			CursorSeq: 11,
			Type:      EventCommentAdded,
			Payload: mustJSON(t, CommentAddedEvent{
				URI:     uri,
				Comment: Comment{CommentID: "live-c", SectionID: "s1", Body: "fresh comment"},
			}),
		},
	}))

	doc, _ := tr.Get(uri)
	if len(doc.Proposals) != 0 {
		t.Errorf("historical replay resurrected proposals: %+v", doc.Proposals)
	}
	if len(doc.Comments) != 1 || doc.Comments[0].CommentID != "live-c" {
		t.Errorf("comments = %+v, want only live-c", doc.Comments)
	}
}

func TestWatcherClosesDocumentWhenDaemonReportsNotOpen(t *testing.T) {
	const (
		uri    = "file:///repo/closing.md"
		stream = api.StreamID("doc:ws-1:closing")
	)
	var closed atomic.Bool
	var unsubbed atomic.Bool

	srv := clienttest.New(t)
	srv.Handle("workspace.open", func(json.RawMessage) (any, error) {
		return api.WorkspaceInfo{WorkspaceID: "ws-1", DaemonEpoch: "ep-1"}, nil
	})
	srv.Handle("collab.status", func(json.RawMessage) (any, error) {
		if closed.Load() {
			return nil, clienttest.ErrorData(-32000, "collab: document is not open for collaboration", nil)
		}
		return Document{URI: uri, StreamID: stream}, nil
	})
	srv.Handle("file.read", func(json.RawMessage) (any, error) {
		return api.FileReadResult{Content: "# Closing"}, nil
	})
	srv.Handle("events.subscribe", func(json.RawMessage) (any, error) {
		return api.EventsSubscribeResult{}, nil
	})
	srv.Handle("events.unsubscribe", func(json.RawMessage) (any, error) {
		unsubbed.Store(true)
		return nil, nil
	})

	hub := bridge.NewHub[Update]()
	ch, cancelSub := hub.Subscribe()
	defer cancelSub()

	tr := NewTracker(hub)
	w := NewWatcherWithSocket("/repo", srv.Socket(), tr)
	w.SetRevalidateInterval(20 * time.Millisecond)
	defer func() { _ = w.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(runDone)
	}()

	if _, err := w.Watch(ctx, uri, ""); err != nil {
		cancel()
		t.Fatalf("Watch: %v", err)
	}
	<-ch // drain initial upsert

	// Simulate :TendCollab off on the daemon.
	closed.Store(true)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case u := <-ch:
			if u.Removed && u.URI == uri {
				cancel()
				<-runDone
				if _, ok := tr.Get(uri); ok {
					t.Error("closed doc still present in tracker")
				}
				if !unsubbed.Load() {
					t.Error("expected events.unsubscribe to be called on close")
				}
				return
			}
		case <-deadline:
			cancel()
			<-runDone
			t.Fatal("timed out waiting for revalidation to close doc")
		}
	}
}

func TestWatcherRetriesFailedResubscribeWithBackoff(t *testing.T) {
	const (
		uri    = "file:///repo/retry.md"
		stream = api.StreamID("doc:ws-1:retry")
	)
	var attempts atomic.Int32
	recovered := make(chan struct{}, 1)

	srv := clienttest.New(t)
	srv.Handle("workspace.open", func(json.RawMessage) (any, error) {
		return api.WorkspaceInfo{WorkspaceID: "ws-1", DaemonEpoch: "ep-1"}, nil
	})
	srv.Handle("collab.status", func(json.RawMessage) (any, error) {
		return Document{URI: uri, StreamID: stream}, nil
	})
	srv.Handle("file.read", func(json.RawMessage) (any, error) {
		return api.FileReadResult{Content: "# Retry"}, nil
	})
	srv.Handle("events.subscribe", func(json.RawMessage) (any, error) {
		n := attempts.Add(1)
		if n == 2 {
			// Fail the first resubscribe attempt; retry must succeed on attempt 3.
			return nil, clienttest.ErrorData(-32000, "temporary subscribe error", nil)
		}
		if n >= 3 {
			select {
			case recovered <- struct{}{}:
			default:
			}
		}
		return api.EventsSubscribeResult{}, nil
	})

	tr := NewTracker(nil)
	w := NewWatcherWithSocket("/repo", srv.Socket(), tr)
	w.SetRetryDelay(20 * time.Millisecond)
	defer func() { _ = w.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(runDone)
	}()

	if _, err := w.Watch(ctx, uri, ""); err != nil {
		cancel()
		t.Fatalf("Watch: %v", err)
	}
	w.onNotify("event.subscription_closed", mustJSON(t, api.SubscriptionClosedParams{StreamID: stream}))

	select {
	case <-recovered:
	case <-time.After(2 * time.Second):
		cancel()
		<-runDone
		t.Fatalf("timed out waiting for backoff resubscribe retry (attempts=%d)", attempts.Load())
	}
	cancel()
	<-runDone
}
