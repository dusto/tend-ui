package collab

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dusto/tend/api"

	"github.com/dusto/tend-ui/internal/bridge"
)

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return b
}

func TestTrackerHandleEventsTableDriven(t *testing.T) {
	const (
		docURI    = "file:///repo/docs/adr/0009-collab.md"
		docStream = api.StreamID("doc:ws-1:abc123")
	)
	ts := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		seed        []Document
		events      []api.Event
		wantHandled []bool
		wantErr     bool
		check       func(t *testing.T, tr *Tracker)
	}{
		{
			name: "agent status transitions and soft lease attribution",
			seed: []Document{{
				URI:       docURI,
				StreamID:  docStream,
				ApplyMode: ApplyModeDirect,
				Sections: []Section{{
					SectionID: "sec-auth",
					Heading:   "Authentication",
					Level:     2,
				}},
			}},
			events: []api.Event{
				{
					StreamID: docStream,
					Type:     EventAgentStatus,
					TS:       ts,
					Payload: mustJSON(t, AgentStatusEvent{
						URI:       docURI,
						SectionID: "sec-auth",
						SessionID: "ses-sec",
						State:     StateWorking,
						Message:   "drafting threat model",
					}),
				},
				{
					StreamID: docStream,
					Type:     EventAgentStatus,
					TS:       ts.Add(time.Second),
					Payload: mustJSON(t, AgentStatusEvent{
						URI:       docURI,
						SectionID: "sec-auth",
						SessionID: "ses-sec",
						State:     StateNeedsInput,
						Message:   "need token TTL decision",
					}),
				},
			},
			wantHandled: []bool{true, true},
			check: func(t *testing.T, tr *Tracker) {
				doc, ok := tr.Get(docURI)
				if !ok {
					t.Fatalf("document %q missing", docURI)
				}
				if doc.ApplyMode != ApplyModeDirect || doc.StreamID != docStream {
					t.Errorf("doc metadata = (%q, %q), want (%q, %q)", doc.ApplyMode, doc.StreamID, ApplyModeDirect, docStream)
				}
				if len(doc.Sections) != 1 {
					t.Fatalf("sections len = %d, want 1", len(doc.Sections))
				}
				sec := doc.Sections[0]
				if sec.Heading != "Authentication" || sec.OwnerSessionID != "ses-sec" || sec.State != StateNeedsInput || sec.StatusMessage != "need token TTL decision" {
					t.Errorf("section = %+v", sec)
				}
			},
		},
		{
			name: "proposal created then resolved accepted and section applied",
			events: []api.Event{
				{
					StreamID: docStream,
					Type:     EventProposalCreated,
					TS:       ts,
					Payload: mustJSON(t, ProposalCreatedEvent{
						URI: docURI,
						Proposal: Proposal{
							ProposalID: "prop-1",
							URI:        docURI,
							SectionID:  "sec-arch",
							SessionID:  "ses-arch",
							Summary:    "add loopback server details",
							Diff:       "@@ -1 +1 @@\n-TBD\n+Loopback HTTP server",
							NewText:    "Loopback HTTP server",
							Status:     ProposalStatusPending,
						},
					}),
				},
				{
					StreamID: docStream,
					Type:     EventProposalResolved,
					TS:       ts.Add(2 * time.Second),
					Payload: mustJSON(t, ProposalResolvedEvent{
						URI:        docURI,
						ProposalID: "prop-1",
						SectionID:  "sec-arch",
						SessionID:  "ses-arch",
						Status:     ProposalStatusAccepted,
						Applied:    true,
					}),
				},
				{
					StreamID: docStream,
					Type:     EventSectionApplied,
					TS:       ts.Add(3 * time.Second),
					Payload: mustJSON(t, SectionAppliedEvent{
						URI:         docURI,
						SectionID:   "sec-arch",
						SessionID:   "ses-arch",
						SectionHash: "deadbeef",
						ProposalID:  "prop-1",
					}),
				},
			},
			wantHandled: []bool{true, true, true},
			check: func(t *testing.T, tr *Tracker) {
				doc, ok := tr.Get(docURI)
				if !ok {
					t.Fatalf("document missing")
				}
				if got := len(doc.PendingProposals()); got != 0 {
					t.Errorf("pending proposals = %d, want 0", got)
				}
				if got := len(doc.ResolvedProposals()); got != 1 || doc.ResolvedProposals()[0].Status != ProposalStatusAccepted {
					t.Errorf("resolved proposals = %+v", doc.ResolvedProposals())
				}
				if len(doc.Sections) != 1 || doc.Sections[0].SectionHash != "deadbeef" || doc.Sections[0].State != StateDone {
					t.Errorf("sections = %+v", doc.Sections)
				}
			},
		},
		{
			name: "proposal rejected records feedback and keeps diff",
			events: []api.Event{
				{
					StreamID: docStream,
					Type:     EventProposalCreated,
					Payload: mustJSON(t, ProposalCreatedEvent{
						URI: docURI,
						Proposal: Proposal{
							ProposalID: "prop-2",
							SectionID:  "sec-rollout",
							SessionID:  "ses-1",
							Summary:    "rollout plan",
							Diff:       "+step 1",
						},
					}),
				},
				{
					StreamID: docStream,
					Type:     EventProposalResolved,
					Payload: mustJSON(t, ProposalResolvedEvent{
						URI:        docURI,
						ProposalID: "prop-2",
						SectionID:  "sec-rollout",
						Status:     ProposalStatusRejected,
						Feedback:   "include canary metrics",
					}),
				},
			},
			wantHandled: []bool{true, true},
			check: func(t *testing.T, tr *Tracker) {
				doc, _ := tr.Get(docURI)
				if len(doc.Proposals) != 1 {
					t.Fatalf("proposals len = %d, want 1", len(doc.Proposals))
				}
				p := doc.Proposals[0]
				if p.Status != ProposalStatusRejected || p.Feedback != "include canary metrics" || p.Diff != "+step 1" {
					t.Errorf("proposal = %+v", p)
				}
			},
		},
		{
			name: "section applied without prior resolved marks linked proposal accepted",
			events: []api.Event{
				{
					StreamID: docStream,
					Type:     EventProposalCreated,
					Payload: mustJSON(t, ProposalCreatedEvent{
						URI: docURI,
						Proposal: Proposal{
							ProposalID: "prop-3",
							SectionID:  "sec-1",
							Summary:    "update",
						},
					}),
				},
				{
					StreamID: docStream,
					Type:     EventSectionApplied,
					Payload: mustJSON(t, SectionAppliedEvent{
						URI:         docURI,
						SectionID:   "sec-1",
						SectionHash: "cafebabe",
						ProposalID:  "prop-3",
					}),
				},
			},
			wantHandled: []bool{true, true},
			check: func(t *testing.T, tr *Tracker) {
				doc, _ := tr.Get(docURI)
				if len(doc.PendingProposals()) != 0 {
					t.Errorf("expected proposal to be marked accepted, pending = %+v", doc.PendingProposals())
				}
				if doc.Proposals[0].Status != ProposalStatusAccepted {
					t.Errorf("status = %q, want accepted", doc.Proposals[0].Status)
				}
			},
		},
		{
			name: "comments added idempotently with default severity",
			events: []api.Event{
				{
					StreamID: docStream,
					Type:     EventCommentAdded,
					Payload: mustJSON(t, CommentAddedEvent{
						URI: docURI,
						Comment: Comment{
							CommentID: "c-1",
							SectionID: "sec-auth",
							SessionID: "ses-rev",
							Body:      "verify token entropy",
						},
					}),
				},
				{
					StreamID: docStream,
					Type:     EventCommentAdded,
					Payload: mustJSON(t, CommentAddedEvent{
						URI: docURI,
						Comment: Comment{
							CommentID: "c-1",
							SectionID: "sec-auth",
							SessionID: "ses-rev",
							Body:      "verify 128-bit token entropy",
							Severity:  "warning",
						},
					}),
				},
				{
					StreamID: docStream,
					Type:     EventCommentAdded,
					Payload: mustJSON(t, CommentAddedEvent{
						URI: docURI,
						Comment: Comment{
							CommentID: "c-2",
							SectionID: "sec-arch",
							Body:      "looks clean",
						},
					}),
				},
			},
			wantHandled: []bool{true, true, true},
			check: func(t *testing.T, tr *Tracker) {
				doc, _ := tr.Get(docURI)
				if len(doc.Comments) != 2 {
					t.Fatalf("comments len = %d, want 2 (idempotent upsert)", len(doc.Comments))
				}
				if doc.Comments[0].Severity != "warning" || doc.Comments[0].Body != "verify 128-bit token entropy" {
					t.Errorf("comment[0] = %+v", doc.Comments[0])
				}
				if doc.Comments[1].Severity != "info" {
					t.Errorf("comment[1].Severity = %q, want default info", doc.Comments[1].Severity)
				}
			},
		},
		{
			name: "artifact_written updates markdown, preserves doc stream id, and distinguishes empty vs truncated",
			seed: []Document{{
				URI:      docURI,
				StreamID: docStream,
			}},
			events: []api.Event{
				{
					StreamID: "session:ses-1",
					Type:     EventArtifactWritten,
					Payload: mustJSON(t, api.ArtifactWritten{
						SessionID: "ses-1",
						URI:       docURI,
						Content:   "# ADR 0009\n\nLive preview content.",
					}),
				},
				{
					StreamID: "session:ses-1",
					Type:     EventArtifactWritten,
					Payload: mustJSON(t, api.ArtifactWritten{
						SessionID: "ses-1",
						URI:       "file:///repo/main.go",
						Content:   "package main",
					}),
				},
				{
					StreamID: "session:ses-1",
					Type:     EventArtifactWritten,
					Payload: mustJSON(t, api.ArtifactWritten{
						SessionID: "ses-1",
						URI:       docURI,
						Content:   "",
						Truncated: false,
					}),
				},
				{
					StreamID: "session:ses-1",
					Type:     EventArtifactWritten,
					Payload: mustJSON(t, api.ArtifactWritten{
						SessionID: "ses-1",
						URI:       docURI,
						Content:   "# Restored",
					}),
				},
				{
					StreamID: "session:ses-1",
					Type:     EventArtifactWritten,
					Payload: mustJSON(t, api.ArtifactWritten{
						SessionID: "ses-1",
						URI:       docURI,
						Truncated: true,
					}),
				},
			},
			wantHandled: []bool{true, false, true, true, true},
			check: func(t *testing.T, tr *Tracker) {
				if got := len(tr.List()); got != 1 {
					t.Fatalf("tracked docs = %d, want 1 (non-markdown ignored)", got)
				}
				doc, _ := tr.Get(docURI)
				if doc.StreamID != docStream {
					t.Errorf("StreamID = %q, want %q preserved over session stream", doc.StreamID, docStream)
				}
				if !doc.Truncated {
					t.Error("expected Truncated=true after truncated artifact_written")
				}
				if doc.Markdown != "" {
					t.Errorf("expected stale Markdown cleared on truncation, got %q", doc.Markdown)
				}
			},
		},
		{
			name: "artifact_written empty non-truncated clears markdown without setting truncated",
			seed: []Document{{
				URI:      docURI,
				Markdown: "# Old content",
			}},
			events: []api.Event{{
				StreamID: "session:ses-1",
				Type:     EventArtifactWritten,
				Payload: mustJSON(t, api.ArtifactWritten{
					SessionID: "ses-1",
					URI:       docURI,
					Content:   "",
					Truncated: false,
				}),
			}},
			wantHandled: []bool{true},
			check: func(t *testing.T, tr *Tracker) {
				doc, ok := tr.Get(docURI)
				if !ok {
					t.Fatal("document missing")
				}
				if doc.Markdown != "" || doc.Truncated {
					t.Errorf("expected empty non-truncated doc, got markdown=%q truncated=%v", doc.Markdown, doc.Truncated)
				}
			},
		},
		{
			name: "section applied does not clobber active lease held by another session",
			seed: []Document{{
				URI:      docURI,
				StreamID: docStream,
				Sections: []Section{
					{SectionID: "sec-work", OwnerSessionID: "ses-holder", State: StateWorking},
					{SectionID: "sec-input", OwnerSessionID: "ses-holder-2", State: StateNeedsInput},
				},
			}},
			events: []api.Event{
				{
					StreamID: docStream,
					Type:     EventSectionApplied,
					Payload: mustJSON(t, SectionAppliedEvent{
						URI:         docURI,
						SectionID:   "sec-work",
						SessionID:   "ses-applier",
						SectionHash: "hash-1",
					}),
				},
				{
					StreamID: docStream,
					Type:     EventSectionApplied,
					Payload: mustJSON(t, SectionAppliedEvent{
						URI:         docURI,
						SectionID:   "sec-input",
						SessionID:   "ses-applier-2",
						SectionHash: "hash-2",
					}),
				},
			},
			wantHandled: []bool{true, true},
			check: func(t *testing.T, tr *Tracker) {
				doc, _ := tr.Get(docURI)
				if len(doc.Sections) != 2 {
					t.Fatalf("sections len = %d", len(doc.Sections))
				}
				s0, s1 := doc.Sections[0], doc.Sections[1]
				if s0.OwnerSessionID != "ses-holder" || s0.State != StateWorking || s0.LastAuthorSessionID != "ses-applier" || s0.SectionHash != "hash-1" {
					t.Errorf("working lease clobbered: %+v", s0)
				}
				if s1.OwnerSessionID != "ses-holder-2" || s1.State != StateNeedsInput || s1.LastAuthorSessionID != "ses-applier-2" || s1.SectionHash != "hash-2" {
					t.Errorf("needs_input lease clobbered: %+v", s1)
				}
			},
		},
		{
			name: "ignores summary events, unrelated types, and incomplete payloads",
			events: []api.Event{
				{Kind: api.KindSummary, Type: EventAgentStatus, Payload: json.RawMessage(`{"uri":"file:///a.md","section_id":"s1","state":"done"}`)},
				{Type: "agent_message_chunk", Payload: json.RawMessage(`{"text":"hello"}`)},
				{Type: EventAgentStatus, Payload: json.RawMessage(`{"uri":"","section_id":"s1"}`)},
				{Type: EventProposalCreated, Payload: json.RawMessage(`{"uri":"file:///a.md","proposal":{"proposal_id":""}}`)},
				{Type: EventProposalResolved, Payload: json.RawMessage(`{"uri":"file:///a.md","proposal_id":""}`)},
				{Type: EventSectionApplied, Payload: json.RawMessage(`{"uri":"file:///a.md","section_id":""}`)},
				{Type: EventCommentAdded, Payload: json.RawMessage(`{"uri":"file:///a.md","comment":{"comment_id":""}}`)},
			},
			wantHandled: []bool{false, false, false, false, false, false, false},
			check: func(t *testing.T, tr *Tracker) {
				if docs := tr.List(); len(docs) != 0 {
					t.Errorf("expected no tracked docs, got %+v", docs)
				}
			},
		},
		{
			name:    "returns error on malformed json payload",
			events:  []api.Event{{Type: EventAgentStatus, Payload: json.RawMessage(`{bad-json`)}},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewTracker(nil)
			for _, d := range tc.seed {
				tr.Upsert(d)
			}
			for i, ev := range tc.events {
				handled, err := tr.HandleEvent(ev)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("event %d: expected error, got nil", i)
					}
					continue
				}
				if err != nil {
					t.Fatalf("event %d (%s): unexpected error: %v", i, ev.Type, err)
				}
				if i < len(tc.wantHandled) && handled != tc.wantHandled[i] {
					t.Errorf("event %d (%s): handled = %v, want %v", i, ev.Type, handled, tc.wantHandled[i])
				}
			}
			if tc.check != nil {
				tc.check(t, tr)
			}
		})
	}
}

func TestTrackerUpsertCloseAndSnapshotIsolation(t *testing.T) {
	hub := bridge.NewHub[Update]()
	ch, cancel := hub.Subscribe()
	defer cancel()

	tr := NewTracker(hub)
	tr.SetMarkdown("file:///repo/b.md", "# Doc B")
	<-ch // drain SetMarkdown broadcast

	tr.Upsert(Document{
		URI:       "file:///repo/b.md",
		StreamID:  "doc:ws-1:b",
		ApplyMode: ApplyModeDirect,
		Sections:  []Section{{SectionID: "s1", Heading: "Intro", State: StateWorking}},
	})
	upd := <-ch
	if upd.Document.Markdown != "# Doc B" {
		t.Errorf("Upsert with empty Markdown clobbered existing content: %q", upd.Document.Markdown)
	}

	tr.Upsert(Document{URI: "file:///repo/a.md", Markdown: "# Doc A"})
	<-ch

	// List returns documents sorted by URI.
	docs := tr.List()
	if len(docs) != 2 || docs[0].URI != "file:///repo/a.md" || docs[1].URI != "file:///repo/b.md" {
		t.Fatalf("List ordering wrong: %+v", docs)
	}
	if docs[0].DisplayName() != "a.md" {
		t.Errorf("DisplayName = %q, want a.md", docs[0].DisplayName())
	}

	// Mutating a returned snapshot must not affect stored state.
	docs[1].Sections[0].State = StateError
	fresh, ok := tr.Get("file:///repo/b.md")
	if !ok || fresh.Sections[0].State != StateWorking {
		t.Errorf("snapshot mutation leaked into tracker: %+v", fresh.Sections)
	}

	// Close removes the doc and broadcasts Removed=true.
	if !tr.Close("file:///repo/a.md") {
		t.Error("Close returned false for tracked doc")
	}
	if tr.Close("file:///repo/a.md") {
		t.Error("second Close returned true")
	}
	closedUpd := <-ch
	if !closedUpd.Removed || closedUpd.URI != "file:///repo/a.md" {
		t.Errorf("close broadcast = %+v", closedUpd)
	}
}

func TestTrackerRunEventBridgeForwardsToUpdateHub(t *testing.T) {
	evHub := bridge.NewHub[api.Event]()
	updHub := bridge.NewHub[Update]()
	ch, cancelSub := updHub.Subscribe()
	defer cancelSub()

	tr := NewTracker(updHub)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		tr.RunEventBridge(ctx, evHub)
		close(done)
	}()

	// Wait briefly for RunEventBridge to register its subscription on evHub.
	uri := "file:///repo/adr.md"
	ev := api.Event{
		StreamID: "doc:ws-1:adr",
		Type:     EventAgentStatus,
		Payload: mustJSON(t, AgentStatusEvent{
			URI:       uri,
			SectionID: "sec-1",
			SessionID: "ses-1",
			State:     StateWorking,
		}),
	}
	deadline := time.After(2 * time.Second)
	for {
		evHub.Broadcast(ev)
		select {
		case u := <-ch:
			if u.URI != uri || u.EventType != EventAgentStatus {
				t.Fatalf("unexpected update: %+v", u)
			}
			cancel()
			<-done
			return
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			cancel()
			t.Fatal("timed out waiting for bridged collab update")
		}
	}
}

func TestTrackerConcurrentAccess(t *testing.T) {
	hub := bridge.NewHub[Update]()
	_, cancel := hub.Subscribe()
	defer cancel()

	tr := NewTracker(hub)
	const workers = 8
	const iters = 50

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uri := fmt.Sprintf("file:///repo/adr-%d.md", id%3)
			for i := range iters {
				_, _ = tr.HandleEvent(api.Event{
					StreamID: api.StreamID(fmt.Sprintf("doc:ws-1:%d", id%3)),
					Type:     EventAgentStatus,
					Payload: mustJSON(t, AgentStatusEvent{
						URI:       uri,
						SectionID: fmt.Sprintf("sec-%d", i%4),
						SessionID: api.SessionID(fmt.Sprintf("ses-%d", id)),
						State:     StateWorking,
						Message:   fmt.Sprintf("step %d", i),
					}),
				})
				_, _ = tr.HandleEvent(api.Event{
					Type: EventProposalCreated,
					Payload: mustJSON(t, ProposalCreatedEvent{
						URI: uri,
						Proposal: Proposal{
							ProposalID: fmt.Sprintf("p-%d-%d", id, i%5),
							SectionID:  fmt.Sprintf("sec-%d", i%4),
							Summary:    "proposal",
							Diff:       "+line",
						},
					}),
				})
				_, _ = tr.HandleEvent(api.Event{
					Type: EventCommentAdded,
					Payload: mustJSON(t, CommentAddedEvent{
						URI: uri,
						Comment: Comment{
							CommentID: fmt.Sprintf("c-%d-%d", id, i%5),
							SectionID: fmt.Sprintf("sec-%d", i%4),
							Body:      "review note",
						},
					}),
				})
				tr.SetMarkdown(uri, fmt.Sprintf("# ADR %d\n\nrev %d", id, i))
				_ = tr.List()
				_, _ = tr.Get(uri)
			}
		}(w)
	}
	wg.Wait()

	if docs := tr.List(); len(docs) == 0 {
		t.Fatal("expected documents after concurrent workload")
	}
}

type fakeDocFetcher struct {
	mu       sync.Mutex
	status   Document
	content  string
	readSess api.SessionID
	reads    int
}

func (f *fakeDocFetcher) Status(_ context.Context, _ string) (Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, nil
}

func (f *fakeDocFetcher) ReadDoc(_ context.Context, _ string, sessionID api.SessionID) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	f.readSess = sessionID
	return f.content, nil
}

func TestTrackerDocFetcherRefreshesOnAttachApplyAndTruncation(t *testing.T) {
	const uri = "file:///repo/docs/adr.md"
	hub := bridge.NewHub[Update]()
	ch, cancel := hub.Subscribe()
	defer cancel()

	tr := NewTracker(hub)
	if _, err := tr.RefreshDoc(context.Background(), uri, ""); err == nil {
		t.Fatal("expected error from RefreshDoc with no fetcher")
	}

	fetcher := &fakeDocFetcher{
		status: Document{
			URI:       uri,
			StreamID:  "doc:ws-1:adr",
			ApplyMode: ApplyModeDirect,
			Sections:  []Section{{SectionID: "sec-1", Heading: "Overview", OwnerSessionID: "ses-owner", State: StateWorking}},
		},
		content: "# ADR v1",
	}
	tr.SetFetcher(fetcher)

	// Initial RefreshDoc pulls status + live buffer content.
	doc, err := tr.RefreshDoc(context.Background(), uri, "")
	if err != nil {
		t.Fatalf("RefreshDoc: %v", err)
	}
	if doc.Markdown != "# ADR v1" || doc.ApplyMode != ApplyModeDirect || doc.StreamID != "doc:ws-1:adr" {
		t.Fatalf("RefreshDoc result = %+v", doc)
	}
	fetcher.mu.Lock()
	if fetcher.readSess != "ses-owner" {
		t.Errorf("ReadDoc session = %q, want ses-owner from status", fetcher.readSess)
	}
	fetcher.content = "# ADR v2 after patch"
	fetcher.mu.Unlock()

	// Drain initial Upsert update.
	<-ch

	// collab_section_applied triggers an async live buffer refresh via DocFetcher.
	if _, err := tr.HandleEvent(api.Event{
		StreamID: "doc:ws-1:adr",
		Type:     EventSectionApplied,
		Payload: mustJSON(t, SectionAppliedEvent{
			URI:         uri,
			SectionID:   "sec-1",
			SessionID:   "ses-owner",
			SectionHash: "newhash",
		}),
	}); err != nil {
		t.Fatalf("HandleEvent: %v", err)
	}

	deadline := time.After(2 * time.Second)
	for {
		select {
		case u := <-ch:
			if u.Document.Markdown == "# ADR v2 after patch" && !u.Document.Truncated {
				goto testTruncated
			}
		case <-deadline:
			t.Fatal("timed out waiting for collab_section_applied markdown refresh")
		}
	}

testTruncated:
	fetcher.mu.Lock()
	fetcher.content = "# ADR v3 recovered from truncation"
	fetcher.mu.Unlock()

	if _, err := tr.HandleEvent(api.Event{
		StreamID: "session:ses-owner",
		Type:     EventArtifactWritten,
		Payload: mustJSON(t, api.ArtifactWritten{
			SessionID: "ses-owner",
			URI:       uri,
			Truncated: true,
		}),
	}); err != nil {
		t.Fatalf("HandleEvent truncated: %v", err)
	}

	deadline = time.After(2 * time.Second)
	for {
		select {
		case u := <-ch:
			if u.Document.Markdown == "# ADR v3 recovered from truncation" && !u.Document.Truncated {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for truncated artifact_written recovery refresh")
		}
	}
}

func TestTrackerUpsertHasMarkdownVsMetadataOnly(t *testing.T) {
	const uri = "file:///repo/docs/empty-test.md"
	tr := NewTracker(nil)
	tr.SetMarkdown(uri, "# Existing Content")

	// Metadata-only Upsert (HasMarkdown=false, Markdown="") preserves existing Markdown.
	tr.Upsert(Document{
		URI:       uri,
		ApplyMode: ApplyModeDirect,
		Sections:  []Section{{SectionID: "sec-1", Heading: "Intro"}},
	})
	doc, _ := tr.Get(uri)
	if doc.Markdown != "# Existing Content" {
		t.Fatalf("metadata-only Upsert clobbered Markdown: %q", doc.Markdown)
	}

	// Mark truncated, then explicit empty read (HasMarkdown=true, Markdown="") clears both.
	_, _ = tr.HandleEvent(api.Event{
		Type:    EventArtifactWritten,
		Payload: mustJSON(t, api.ArtifactWritten{URI: uri, Truncated: true}),
	})
	tr.Upsert(Document{
		URI:         uri,
		Markdown:    "",
		HasMarkdown: true,
	})
	doc, _ = tr.Get(uri)
	if doc.Markdown != "" || doc.Truncated {
		t.Fatalf("explicit empty Upsert = (markdown=%q, truncated=%v), want (\"\", false)", doc.Markdown, doc.Truncated)
	}
}

type blockingFetcher struct {
	started chan struct{}
	release chan struct{}
	content string
}

func (b *blockingFetcher) Status(_ context.Context, uri string) (Document, error) {
	return Document{URI: uri, ApplyMode: ApplyModeDirect}, nil
}

func (b *blockingFetcher) ReadDoc(_ context.Context, _ string, _ api.SessionID) (string, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	return b.content, nil
}

func TestTrackerRevisionGuardsStaleReadDoc(t *testing.T) {
	const uri = "file:///repo/docs/race-guard.md"
	tr := NewTracker(nil)
	tr.SetMarkdown(uri, "# Rev 1")

	bf := &blockingFetcher{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
		content: "# Stale Read Result",
	}
	tr.SetFetcher(bf)

	// Start RefreshDoc which blocks inside ReadDoc.
	done := make(chan Document, 1)
	go func() {
		doc, _ := tr.RefreshDoc(context.Background(), uri, "")
		done <- doc
	}()
	<-bf.started

	// Newer Markdown lands while ReadDoc is in flight.
	tr.SetMarkdown(uri, "# Rev 2 Newer")
	close(bf.release)
	<-done

	got, _ := tr.Get(uri)
	if got.Markdown != "# Rev 2 Newer" {
		t.Fatalf("stale RefreshDoc overwrote newer content: got %q, want %q", got.Markdown, "# Rev 2 Newer")
	}

	// Also verify async refresh triggered by collab_section_applied discards stale read.
	bf2 := &blockingFetcher{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
		content: "# Stale Async Read",
	}
	tr.SetFetcher(bf2)
	_, _ = tr.HandleEvent(api.Event{
		StreamID: "doc:ws-1:rg",
		Type:     EventSectionApplied,
		Payload:  mustJSON(t, SectionAppliedEvent{URI: uri, SectionID: "sec-1", SectionHash: "h1"}),
	})
	<-bf2.started
	tr.SetMarkdown(uri, "# Rev 3 Newest")
	close(bf2.release)
	// Give the background goroutine a moment to complete and assert it did not overwrite.
	time.Sleep(30 * time.Millisecond)
	got, _ = tr.Get(uri)
	if got.Markdown != "# Rev 3 Newest" {
		t.Fatalf("stale async refresh overwrote newer content: got %q, want %q", got.Markdown, "# Rev 3 Newest")
	}
}

func TestTrackerRejectsStaleTimestampsAndPreSnapshotEvents(t *testing.T) {
	const uri = "file:///repo/docs/ts-guard.md"
	t1 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)

	tr := NewTracker(nil)
	tr.Upsert(Document{
		URI:         uri,
		Markdown:    "# Snapshot At T2",
		HasMarkdown: true,
		UpdatedAt:   t2,
	})

	// Older artifact_written must not overwrite newer Markdown.
	handled, err := tr.HandleEvent(api.Event{
		Type: EventArtifactWritten,
		TS:   t1,
		Payload: mustJSON(t, api.ArtifactWritten{
			URI:     uri,
			Content: "# Old Replay From T1",
		}),
	})
	if err != nil || handled {
		t.Fatalf("older artifact_written = (%v, %v), want (false, nil)", handled, err)
	}

	// Older collab_proposal_created and collab_comment_added before snapshotTS must not resurrect old items.
	for _, ev := range []api.Event{
		{
			StreamID: "doc:ws-1:ts",
			Type:     EventProposalCreated,
			TS:       t1,
			Payload: mustJSON(t, ProposalCreatedEvent{
				URI:      uri,
				Proposal: Proposal{ProposalID: "old-prop", SectionID: "s1", Summary: "stale"},
			}),
		},
		{
			StreamID: "doc:ws-1:ts",
			Type:     EventCommentAdded,
			TS:       t1,
			Payload: mustJSON(t, CommentAddedEvent{
				URI:     uri,
				Comment: Comment{CommentID: "old-comment", SectionID: "s1", Body: "stale"},
			}),
		},
	} {
		if handled, err := tr.HandleEvent(ev); err != nil || handled {
			t.Errorf("pre-snapshot %s = (%v, %v), want (false, nil)", ev.Type, handled, err)
		}
	}

	doc, _ := tr.Get(uri)
	if doc.Markdown != "# Snapshot At T2" || len(doc.Proposals) != 0 || len(doc.Comments) != 0 {
		t.Fatalf("stale events mutated snapshot: %+v", doc)
	}
}
