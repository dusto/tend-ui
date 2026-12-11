// Package collab tracks open collaborative Markdown documents and their live
// doc:* events (agent section status, staged proposals, applied sections, and
// review comments) alongside Markdown artifact_written updates. It maintains a
// concurrency-safe in-memory state store and fans document updates out over a
// bridge.Hub for live UI previews.
package collab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dusto/tend/api"

	"github.com/dusto/tend-ui/internal/bridge"
)

// ErrNoFetcher is returned by Tracker.RefreshDoc when no DocFetcher is configured.
var ErrNoFetcher = errors.New("collab: no doc fetcher configured")

// fetchTimeout bounds background Markdown refreshes triggered by doc events.
const fetchTimeout = 5 * time.Second

// Apply modes matching tend's api.CollabApply* wire constants.
const (
	ApplyModeStaged = "staged"
	ApplyModeDirect = "direct"
	ApplyModeGated  = "gated"
)

// Section agent states matching tend's api.CollabState* wire constants.
const (
	StateQueued     = "queued"
	StateWorking    = "working"
	StateStaged     = "staged"
	StateNeedsInput = "needs_input"
	StateDone       = "done"
	StateError      = "error"
)

// Proposal statuses matching tend's api.ProposalStatus* wire constants.
const (
	ProposalStatusPending  = "pending"
	ProposalStatusAccepted = "accepted"
	ProposalStatusRejected = "rejected"
)

// Event type names tracked by Tracker (doc:* stream events and Markdown
// artifact updates).
const (
	EventAgentStatus      = "collab_agent_status"
	EventProposalCreated  = "collab_proposal_created"
	EventProposalResolved = "collab_proposal_resolved"
	EventSectionApplied   = "collab_section_applied"
	EventCommentAdded     = "collab_comment_added"
	EventArtifactWritten  = "artifact_written"
)

// Section describes one heading- or directive-delimited region of a
// collaborative document along with its active agent lease and state.
// JSON tags match api.CollabAnchor in github.com/dusto/tend/api.
type Section struct {
	SectionID           string        `json:"id"`
	Heading             string        `json:"heading,omitempty"`
	Level               int           `json:"level,omitempty"`
	StartLine           int           `json:"start_line,omitempty"`
	EndLine             int           `json:"end_line,omitempty"`
	Role                string        `json:"role,omitempty"`
	Provider            string        `json:"provider,omitempty"`
	Mode                string        `json:"mode,omitempty"`
	SectionHash         string        `json:"section_hash,omitempty"`
	OwnerSessionID      api.SessionID `json:"owner_session_id,omitempty"`
	LastAuthorSessionID api.SessionID `json:"last_author_session_id,omitempty"`
	State               string        `json:"state,omitempty"`
	StatusMessage       string        `json:"status_message,omitempty"`
}

// Proposal is an agent's staged rewrite of one document section.
// JSON tags match api.CollabProposal in github.com/dusto/tend/api.
type Proposal struct {
	ProposalID      string        `json:"proposal_id"`
	URI             string        `json:"uri,omitempty"`
	SectionID       string        `json:"section_id"`
	SessionID       api.SessionID `json:"session_id,omitempty"`
	BaseSectionHash string        `json:"base_section_hash,omitempty"`
	NewText         string        `json:"new_text,omitempty"`
	Diff            string        `json:"diff,omitempty"`
	Summary         string        `json:"summary,omitempty"`
	Status          string        `json:"status"`
	Feedback        string        `json:"feedback,omitempty"`
}

// Comment is a review note posted by an agent on a document section.
// JSON tags match api.CollabComment in github.com/dusto/tend/api.
type Comment struct {
	CommentID string        `json:"comment_id"`
	URI       string        `json:"uri,omitempty"`
	SectionID string        `json:"section_id"`
	SessionID api.SessionID `json:"session_id,omitempty"`
	Body      string        `json:"body"`
	Severity  string        `json:"severity,omitempty"`
}

// Document is an immutable snapshot of one tracked collaborative document.
// JSON tags match api.CollabDocState in github.com/dusto/tend/api plus the
// latest Markdown content tracked for live preview.
type Document struct {
	URI         string       `json:"uri"`
	StreamID    api.StreamID `json:"stream_id,omitempty"`
	ApplyMode   string       `json:"apply_mode,omitempty"`
	TriggerMode string       `json:"trigger_mode,omitempty"`
	Sections    []Section    `json:"anchors,omitempty"`
	Proposals   []Proposal   `json:"proposals,omitempty"`
	Comments    []Comment    `json:"comments,omitempty"`
	Markdown    string       `json:"markdown,omitempty"`
	// HasMarkdown tells Tracker.Upsert that Markdown is authoritative (even when
	// empty, e.g. an explicit read of an empty file) rather than a metadata-only
	// update that should preserve existing Markdown.
	HasMarkdown bool      `json:"-"`
	Truncated   bool      `json:"truncated,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

// DisplayName returns the file basename for URI with any file:// prefix
// removed, falling back to URI when it cannot be shortened.
func (d Document) DisplayName() string {
	trimmed := strings.TrimPrefix(d.URI, "file://")
	if trimmed == "" {
		return d.URI
	}
	return filepath.Base(trimmed)
}

// PendingProposals returns the subset of Proposals currently pending review.
func (d Document) PendingProposals() []Proposal {
	var out []Proposal
	for _, p := range d.Proposals {
		if p.Status == ProposalStatusPending {
			out = append(out, p)
		}
	}
	return out
}

// ResolvedProposals returns proposals that have been accepted or rejected.
func (d Document) ResolvedProposals() []Proposal {
	var out []Proposal
	for _, p := range d.Proposals {
		if p.Status != ProposalStatusPending {
			out = append(out, p)
		}
	}
	return out
}

// NormalizeURI turns a user-entered file path or file:// URI into a canonical
// file:// URI. Relative paths are resolved against baseDir (or cwd when empty).
func NormalizeURI(raw, baseDir string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("collab: uri is required")
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "file" || u.Path == "" {
			return "", fmt.Errorf("collab: unsupported uri %q (expected file:// URI or local path)", raw)
		}
		return u.String(), nil
	}
	path := raw
	if !filepath.IsAbs(path) {
		if baseDir != "" {
			path = filepath.Join(baseDir, path)
		} else {
			abs, err := filepath.Abs(path)
			if err != nil {
				return "", fmt.Errorf("collab: resolve path %q: %w", raw, err)
			}
			path = abs
		}
	}
	path = filepath.Clean(path)
	return (&url.URL{Scheme: "file", Path: path}).String(), nil
}

// AgentStatusEvent is the wire payload for collab_agent_status events.
type AgentStatusEvent struct {
	URI       string        `json:"uri"`
	SectionID string        `json:"section_id"`
	SessionID api.SessionID `json:"session_id,omitempty"`
	State     string        `json:"state"`
	Message   string        `json:"message,omitempty"`
}

// ProposalCreatedEvent is the wire payload for collab_proposal_created events.
type ProposalCreatedEvent struct {
	URI      string   `json:"uri"`
	Proposal Proposal `json:"proposal"`
}

// ProposalResolvedEvent is the wire payload for collab_proposal_resolved events.
type ProposalResolvedEvent struct {
	URI        string        `json:"uri"`
	ProposalID string        `json:"proposal_id"`
	SectionID  string        `json:"section_id"`
	SessionID  api.SessionID `json:"session_id,omitempty"`
	Status     string        `json:"status"`
	Applied    bool          `json:"applied,omitempty"`
	Feedback   string        `json:"feedback,omitempty"`
}

// SectionAppliedEvent is the wire payload for collab_section_applied events.
type SectionAppliedEvent struct {
	URI         string        `json:"uri"`
	SectionID   string        `json:"section_id"`
	SessionID   api.SessionID `json:"session_id,omitempty"`
	SectionHash string        `json:"section_hash"`
	ProposalID  string        `json:"proposal_id,omitempty"`
}

// CommentAddedEvent is the wire payload for collab_comment_added events.
type CommentAddedEvent struct {
	URI     string  `json:"uri"`
	Comment Comment `json:"comment"`
}

// Update is broadcast on a bridge.Hub whenever a tracked document changes or is
// closed, driving live SSE preview refreshes.
type Update struct {
	URI       string
	EventType string
	Removed   bool
	Document  Document
}

// DocFetcher retrieves a collaborative document's daemon snapshot (collab.status)
// and live Markdown buffer content (file.read / local fallback). When installed
// on a Tracker via SetFetcher, Tracker refreshes rendered Markdown on attach,
// on collab_section_applied, and on truncated artifact_written events.
type DocFetcher interface {
	Status(ctx context.Context, uri string) (Document, error)
	ReadDoc(ctx context.Context, uri string, sessionID api.SessionID) (string, error)
}

type docEntry struct {
	doc        Document
	contentRev uint64
	contentTS  time.Time
	snapshotTS time.Time
}

// Tracker maintains live state for open collaborative Markdown documents. All
// methods are safe for concurrent use.
type Tracker struct {
	mu      sync.RWMutex
	docs    map[string]*docEntry
	hub     *bridge.Hub[Update]
	fetcher DocFetcher
}

// NewTracker creates an empty Tracker. If hub is non-nil, state mutations
// broadcast an Update to its subscribers.
func NewTracker(hub *bridge.Hub[Update]) *Tracker {
	return &Tracker{
		docs: make(map[string]*docEntry),
		hub:  hub,
	}
}

// SetFetcher installs (or clears, when nil) the optional DocFetcher used to
// load initial snapshots and refresh live Markdown after section patches or
// truncated artifact events.
func (t *Tracker) SetFetcher(f DocFetcher) {
	t.mu.Lock()
	t.fetcher = f
	t.mu.Unlock()
}

// RefreshDoc queries the configured DocFetcher for uri's collab.status snapshot
// and live buffer content (file.read), merges them into the tracker, and
// broadcasts an update. If a newer Markdown update lands while ReadDoc is in
// flight, the stale read result is discarded via contentRev.
func (t *Tracker) RefreshDoc(ctx context.Context, uri string, sessionID api.SessionID) (Document, error) {
	if uri == "" {
		return Document{}, errors.New("collab: uri is required")
	}
	t.mu.RLock()
	f := t.fetcher
	var startRev uint64
	hadExisting := false
	if e, ok := t.docs[uri]; ok {
		startRev = e.contentRev
		hadExisting = true
	}
	t.mu.RUnlock()
	if f == nil {
		return Document{}, ErrNoFetcher
	}

	statusDoc, statusErr := f.Status(ctx, uri)
	readSess := sessionID
	if readSess == "" && statusErr == nil {
		for _, sec := range statusDoc.Sections {
			if sec.OwnerSessionID != "" {
				readSess = sec.OwnerSessionID
				break
			}
		}
	}
	content, readErr := f.ReadDoc(ctx, uri, readSess)
	if statusErr != nil && readErr != nil {
		return Document{}, fmt.Errorf("collab: refresh %s: status: %w; read: %w", uri, statusErr, readErr)
	}

	// Guard against overwriting a newer Markdown update that arrived while
	// ReadDoc was in flight.
	t.mu.RLock()
	revStale := false
	if e, ok := t.docs[uri]; ok && ((hadExisting && e.contentRev != startRev) || (!hadExisting && e.contentRev > 0)) {
		revStale = true
	}
	t.mu.RUnlock()

	if statusErr == nil {
		if statusDoc.URI == "" {
			statusDoc.URI = uri
		}
		if readErr == nil && !revStale {
			statusDoc.Markdown = content
			statusDoc.HasMarkdown = true
			statusDoc.Truncated = false
		}
		t.Upsert(statusDoc)
	} else if !revStale {
		t.SetMarkdown(uri, content)
	}

	doc, _ := t.Get(uri)
	return doc, nil
}

// Upsert registers or refreshes a collaborative document snapshot (for example
// from collab.status or an initial load). When doc.HasMarkdown is true (or
// doc.Markdown is non-empty), Markdown is replaced authoritatively (clearing
// Truncated); when doc.HasMarkdown is false and doc.Markdown is empty, existing
// Markdown content is preserved.
func (t *Tracker) Upsert(doc Document) {
	if doc.URI == "" {
		return
	}
	now := time.Now().UTC()

	t.mu.Lock()
	existing, ok := t.docs[doc.URI]
	next := cloneDocument(&doc)
	next.HasMarkdown = false
	var contentRev uint64
	var contentTS time.Time
	if ok {
		contentRev = existing.contentRev
		contentTS = existing.contentTS
	}

	hasContent := doc.HasMarkdown || doc.Markdown != ""
	if hasContent {
		next.Truncated = false
		contentRev++
		contentTS = now
		if !next.UpdatedAt.IsZero() {
			contentTS = next.UpdatedAt
		}
	} else if ok && !next.Truncated {
		next.Markdown = existing.doc.Markdown
		next.Truncated = existing.doc.Truncated
	}
	if ok {
		if next.StreamID == "" {
			next.StreamID = existing.doc.StreamID
		}
		if next.ApplyMode == "" {
			next.ApplyMode = existing.doc.ApplyMode
		}
		if next.TriggerMode == "" {
			next.TriggerMode = existing.doc.TriggerMode
		}
	}
	if next.ApplyMode == "" {
		next.ApplyMode = ApplyModeStaged
	}
	snapTS := next.UpdatedAt
	if next.UpdatedAt.IsZero() {
		next.UpdatedAt = now
	}
	t.docs[doc.URI] = &docEntry{
		doc:        next,
		contentRev: contentRev,
		contentTS:  contentTS,
		snapshotTS: snapTS,
	}
	snap := cloneDocument(&next)
	t.mu.Unlock()

	t.broadcast(Update{
		URI:       snap.URI,
		EventType: "collab_snapshot",
		Document:  snap,
	})
}

// SetMarkdown updates the latest rendered Markdown content for uri, creating
// a tracked document entry if it does not yet exist.
func (t *Tracker) SetMarkdown(uri, content string) {
	if uri == "" {
		return
	}
	now := time.Now().UTC()
	t.mu.Lock()
	e := t.ensureDocLocked(uri, "")
	e.doc.Markdown = content
	e.doc.Truncated = false
	e.doc.UpdatedAt = now
	e.contentRev++
	e.contentTS = now
	snap := cloneDocument(&e.doc)
	t.mu.Unlock()

	t.broadcast(Update{
		URI:       snap.URI,
		EventType: EventArtifactWritten,
		Document:  snap,
	})
}

// Close stops tracking uri and broadcasts a removal update if it was open.
func (t *Tracker) Close(uri string) bool {
	if uri == "" {
		return false
	}
	t.mu.Lock()
	_, ok := t.docs[uri]
	if ok {
		delete(t.docs, uri)
	}
	t.mu.Unlock()

	if ok {
		t.broadcast(Update{
			URI:       uri,
			EventType: "collab_closed",
			Removed:   true,
		})
	}
	return ok
}

// Get returns a copy of the tracked document for uri.
func (t *Tracker) Get(uri string) (Document, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	e, ok := t.docs[uri]
	if !ok {
		return Document{}, false
	}
	return cloneDocument(&e.doc), true
}

// List returns copies of all tracked documents sorted by URI.
func (t *Tracker) List() []Document {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if len(t.docs) == 0 {
		return nil
	}
	out := make([]Document, 0, len(t.docs))
	for _, e := range t.docs {
		out = append(out, cloneDocument(&e.doc))
	}
	slices.SortFunc(out, func(a, b Document) int {
		return strings.Compare(a.URI, b.URI)
	})
	return out
}

// HandleEvent folds a single daemon event into tracker state. It handles
// collab_* events from doc:* streams as well as Markdown artifact_written
// updates. Unrecognized events are ignored and return (false, nil).
func (t *Tracker) HandleEvent(ev api.Event) (bool, error) {
	if ev.Kind == api.KindSummary {
		return false, nil
	}
	switch ev.Type {
	case EventAgentStatus:
		return t.handleAgentStatus(ev)
	case EventProposalCreated:
		return t.handleProposalCreated(ev)
	case EventProposalResolved:
		return t.handleProposalResolved(ev)
	case EventSectionApplied:
		return t.handleSectionApplied(ev)
	case EventCommentAdded:
		return t.handleCommentAdded(ev)
	case EventArtifactWritten:
		return t.handleArtifactWritten(ev)
	default:
		return false, nil
	}
}

// RunEventBridge subscribes to evHub and forwards every event into HandleEvent
// until ctx is cancelled or the subscription closes.
func (t *Tracker) RunEventBridge(ctx context.Context, evHub *bridge.Hub[api.Event]) {
	if evHub == nil {
		return
	}
	events, cancel := evHub.Subscribe()
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, open := <-events:
			if !open {
				return
			}
			if _, err := t.HandleEvent(ev); err != nil {
				slog.Warn("tend-ui: bad collab event", "type", ev.Type, "err", err)
			}
		}
	}
}

func (t *Tracker) handleAgentStatus(ev api.Event) (bool, error) {
	var p AgentStatusEvent
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return false, fmt.Errorf("collab: decode %s: %w", ev.Type, err)
	}
	if p.URI == "" || p.SectionID == "" {
		return false, nil
	}

	t.mu.Lock()
	e := t.ensureDocLocked(p.URI, ev.StreamID)
	if isOlderThanSnapshot(ev, e.snapshotTS) {
		t.mu.Unlock()
		return false, nil
	}
	sec := ensureSectionLocked(&e.doc, p.SectionID)
	if p.SessionID != "" {
		sec.OwnerSessionID = p.SessionID
	}
	sec.State = p.State
	sec.StatusMessage = p.Message
	e.doc.UpdatedAt = eventTimestamp(ev)
	snap := cloneDocument(&e.doc)
	t.mu.Unlock()

	t.broadcast(Update{URI: snap.URI, EventType: ev.Type, Document: snap})
	return true, nil
}

func (t *Tracker) handleProposalCreated(ev api.Event) (bool, error) {
	var p ProposalCreatedEvent
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return false, fmt.Errorf("collab: decode %s: %w", ev.Type, err)
	}
	uri := p.URI
	if uri == "" {
		uri = p.Proposal.URI
	}
	if uri == "" || p.Proposal.ProposalID == "" {
		return false, nil
	}
	prop := p.Proposal
	prop.URI = uri
	if prop.Status == "" {
		prop.Status = ProposalStatusPending
	}

	t.mu.Lock()
	e := t.ensureDocLocked(uri, ev.StreamID)
	if isOlderThanSnapshot(ev, e.snapshotTS) {
		t.mu.Unlock()
		return false, nil
	}
	upsertProposalLocked(&e.doc, prop)
	if prop.SectionID != "" {
		sec := ensureSectionLocked(&e.doc, prop.SectionID)
		if sec.OwnerSessionID == "" && prop.SessionID != "" {
			sec.OwnerSessionID = prop.SessionID
		}
		if sec.State == "" {
			sec.State = StateStaged
		}
	}
	e.doc.UpdatedAt = eventTimestamp(ev)
	snap := cloneDocument(&e.doc)
	t.mu.Unlock()

	t.broadcast(Update{URI: snap.URI, EventType: ev.Type, Document: snap})
	return true, nil
}

func (t *Tracker) handleProposalResolved(ev api.Event) (bool, error) {
	var p ProposalResolvedEvent
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return false, fmt.Errorf("collab: decode %s: %w", ev.Type, err)
	}
	if p.URI == "" || p.ProposalID == "" {
		return false, nil
	}

	t.mu.Lock()
	e := t.ensureDocLocked(p.URI, ev.StreamID)
	if isOlderThanSnapshot(ev, e.snapshotTS) {
		t.mu.Unlock()
		return false, nil
	}
	idx := findProposalLocked(&e.doc, p.ProposalID)
	if idx >= 0 {
		e.doc.Proposals[idx].Status = p.Status
		if p.Feedback != "" {
			e.doc.Proposals[idx].Feedback = p.Feedback
		}
		if e.doc.Proposals[idx].SectionID == "" && p.SectionID != "" {
			e.doc.Proposals[idx].SectionID = p.SectionID
		}
		if e.doc.Proposals[idx].SessionID == "" && p.SessionID != "" {
			e.doc.Proposals[idx].SessionID = p.SessionID
		}
	} else {
		e.doc.Proposals = append(e.doc.Proposals, Proposal{
			ProposalID: p.ProposalID,
			URI:        p.URI,
			SectionID:  p.SectionID,
			SessionID:  p.SessionID,
			Status:     p.Status,
			Feedback:   p.Feedback,
		})
	}
	e.doc.UpdatedAt = eventTimestamp(ev)
	snap := cloneDocument(&e.doc)
	t.mu.Unlock()

	t.broadcast(Update{URI: snap.URI, EventType: ev.Type, Document: snap})
	return true, nil
}

func (t *Tracker) handleSectionApplied(ev api.Event) (bool, error) {
	var p SectionAppliedEvent
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return false, fmt.Errorf("collab: decode %s: %w", ev.Type, err)
	}
	if p.URI == "" || p.SectionID == "" {
		return false, nil
	}

	t.mu.Lock()
	e := t.ensureDocLocked(p.URI, ev.StreamID)
	if isOlderThanSnapshot(ev, e.snapshotTS) {
		t.mu.Unlock()
		return false, nil
	}
	sec := ensureSectionLocked(&e.doc, p.SectionID)
	if p.SectionHash != "" {
		sec.SectionHash = p.SectionHash
	}
	if p.SessionID != "" {
		sec.LastAuthorSessionID = p.SessionID
	}
	// Do not clobber another session's active lease (working / needs_input).
	activeLease := isLeasedState(sec.State) && sec.OwnerSessionID != ""
	heldByOther := activeLease && p.SessionID != sec.OwnerSessionID
	if !heldByOther {
		if p.SessionID != "" {
			sec.OwnerSessionID = p.SessionID
		}
		if sec.State == "" || sec.State == StateStaged {
			sec.State = StateDone
		}
	}
	if p.ProposalID != "" {
		if idx := findProposalLocked(&e.doc, p.ProposalID); idx >= 0 && e.doc.Proposals[idx].Status == ProposalStatusPending {
			e.doc.Proposals[idx].Status = ProposalStatusAccepted
		}
	}
	e.doc.UpdatedAt = eventTimestamp(ev)
	startRev := e.contentRev
	snap := cloneDocument(&e.doc)
	t.mu.Unlock()

	t.broadcast(Update{URI: snap.URI, EventType: ev.Type, Document: snap})
	t.refreshMarkdownAsync(p.URI, p.SessionID, startRev)
	return true, nil
}

func (t *Tracker) handleCommentAdded(ev api.Event) (bool, error) {
	var p CommentAddedEvent
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return false, fmt.Errorf("collab: decode %s: %w", ev.Type, err)
	}
	uri := p.URI
	if uri == "" {
		uri = p.Comment.URI
	}
	if uri == "" || p.Comment.CommentID == "" {
		return false, nil
	}
	comment := p.Comment
	comment.URI = uri
	if comment.Severity == "" {
		comment.Severity = "info"
	}

	t.mu.Lock()
	e := t.ensureDocLocked(uri, ev.StreamID)
	if isOlderThanSnapshot(ev, e.snapshotTS) {
		t.mu.Unlock()
		return false, nil
	}
	upsertCommentLocked(&e.doc, comment)
	e.doc.UpdatedAt = eventTimestamp(ev)
	snap := cloneDocument(&e.doc)
	t.mu.Unlock()

	t.broadcast(Update{URI: snap.URI, EventType: ev.Type, Document: snap})
	return true, nil
}

func (t *Tracker) handleArtifactWritten(ev api.Event) (bool, error) {
	var p api.ArtifactWritten
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return false, fmt.Errorf("collab: decode %s: %w", ev.Type, err)
	}
	if p.URI == "" {
		return false, nil
	}

	t.mu.Lock()
	existing, tracked := t.docs[p.URI]
	if !tracked && !isMarkdownURI(p.URI) {
		t.mu.Unlock()
		return false, nil
	}
	// Do not let a historical event with an older timestamp overwrite newer
	// Markdown content (e.g. replaying an older session's artifact_written).
	if tracked && !ev.TS.IsZero() && !existing.contentTS.IsZero() && ev.TS.Before(existing.contentTS) {
		t.mu.Unlock()
		return false, nil
	}
	e := t.ensureDocLocked(p.URI, ev.StreamID)
	if p.Truncated {
		e.doc.Truncated = true
		e.doc.Markdown = ""
	} else {
		e.doc.Truncated = false
		e.doc.Markdown = p.Content
	}
	ts := eventTimestamp(ev)
	e.doc.UpdatedAt = ts
	e.contentRev++
	e.contentTS = ts
	startRev := e.contentRev
	snap := cloneDocument(&e.doc)
	t.mu.Unlock()

	t.broadcast(Update{URI: snap.URI, EventType: ev.Type, Document: snap})
	if p.Truncated {
		t.refreshMarkdownAsync(p.URI, p.SessionID, startRev)
	}
	return true, nil
}

// refreshMarkdownAsync asks the installed DocFetcher (if any) for the live
// buffer content of uri and updates the tracker only if the document is still
// open and no newer content revision landed while the read was in flight.
func (t *Tracker) refreshMarkdownAsync(uri string, sessionID api.SessionID, startRev uint64) {
	t.mu.RLock()
	f := t.fetcher
	t.mu.RUnlock()
	if f == nil || uri == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		content, err := f.ReadDoc(ctx, uri, sessionID)
		if err != nil {
			slog.Debug("tend-ui: collab markdown refresh failed", "uri", uri, "err", err)
			return
		}
		now := time.Now().UTC()
		t.mu.Lock()
		e, ok := t.docs[uri]
		if !ok || e.contentRev != startRev {
			t.mu.Unlock()
			return
		}
		e.doc.Markdown = content
		e.doc.Truncated = false
		e.doc.UpdatedAt = now
		e.contentRev++
		e.contentTS = now
		snap := cloneDocument(&e.doc)
		t.mu.Unlock()

		t.broadcast(Update{URI: snap.URI, EventType: "collab_refresh", Document: snap})
	}()
}

func (t *Tracker) broadcast(u Update) {
	if t.hub != nil {
		t.hub.Broadcast(u)
	}
}

// ensureDocLocked returns the tracked entry for uri, creating it if needed.
// A doc:* StreamID takes precedence over non-doc stream IDs so artifact_written
// events arriving on a session:* stream do not clobber a document's doc stream.
func (t *Tracker) ensureDocLocked(uri string, streamID api.StreamID) *docEntry {
	e, ok := t.docs[uri]
	if !ok {
		e = &docEntry{
			doc: Document{
				URI:       uri,
				ApplyMode: ApplyModeStaged,
			},
		}
		t.docs[uri] = e
	}
	if isDocStream(streamID) {
		e.doc.StreamID = streamID
	} else if e.doc.StreamID == "" && streamID != "" {
		e.doc.StreamID = streamID
	}
	return e
}

func ensureSectionLocked(d *Document, sectionID string) *Section {
	for i := range d.Sections {
		if d.Sections[i].SectionID == sectionID {
			return &d.Sections[i]
		}
	}
	d.Sections = append(d.Sections, Section{SectionID: sectionID})
	return &d.Sections[len(d.Sections)-1]
}

func findProposalLocked(d *Document, proposalID string) int {
	for i := range d.Proposals {
		if d.Proposals[i].ProposalID == proposalID {
			return i
		}
	}
	return -1
}

func upsertProposalLocked(d *Document, prop Proposal) {
	if idx := findProposalLocked(d, prop.ProposalID); idx >= 0 {
		d.Proposals[idx] = prop
		return
	}
	d.Proposals = append(d.Proposals, prop)
}

func upsertCommentLocked(d *Document, comment Comment) {
	for i := range d.Comments {
		if d.Comments[i].CommentID == comment.CommentID {
			d.Comments[i] = comment
			return
		}
	}
	d.Comments = append(d.Comments, comment)
}

func cloneDocument(d *Document) Document {
	out := *d
	if len(d.Sections) > 0 {
		out.Sections = make([]Section, len(d.Sections))
		copy(out.Sections, d.Sections)
	}
	if len(d.Proposals) > 0 {
		out.Proposals = make([]Proposal, len(d.Proposals))
		copy(out.Proposals, d.Proposals)
	}
	if len(d.Comments) > 0 {
		out.Comments = make([]Comment, len(d.Comments))
		copy(out.Comments, d.Comments)
	}
	return out
}

func isDocStream(id api.StreamID) bool {
	return strings.HasPrefix(string(id), "doc:")
}

func isLeasedState(state string) bool {
	return state == StateWorking || state == StateNeedsInput
}

func isMarkdownURI(uri string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimPrefix(uri, "file://")))
	return ext == ".md" || ext == ".markdown"
}

func isOlderThanSnapshot(ev api.Event, snapshotTS time.Time) bool {
	return !ev.TS.IsZero() && !snapshotTS.IsZero() && ev.TS.Before(snapshotTS)
}

func eventTimestamp(ev api.Event) time.Time {
	if !ev.TS.IsZero() {
		return ev.TS
	}
	return time.Now().UTC()
}
