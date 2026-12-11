package ui

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/dusto/tend/api"

	"github.com/dusto/tend-ui/internal/bridge"
	"github.com/dusto/tend-ui/internal/collab"
	"github.com/dusto/tend-ui/web/templates"
)

// CollabStore provides read-only snapshots of open collaborative documents for
// the /collab preview surface. *collab.Tracker satisfies it.
type CollabStore interface {
	List() []collab.Document
	Get(uri string) (collab.Document, bool)
}

// CollabWatcher attaches tend-ui to a live collaborative document on the daemon
// (seeding state via collab.status + file.read/disk fallback and subscribing
// to its doc:* stream). *collab.Watcher satisfies it.
type CollabWatcher interface {
	Watch(ctx context.Context, uri string, streamID api.StreamID) (collab.Document, error)
}

// ServerOption configures optional surfaces on Server.
type ServerOption func(*Server)

// WithCollab attaches a collaborative document store and live update hub to
// Server, backing the /collab, /collab/doc, and /collab/events routes.
func WithCollab(store CollabStore, hub *bridge.Hub[collab.Update]) ServerOption {
	return func(s *Server) {
		s.collab = store
		s.collabHub = hub
	}
}

// WithCollabWatcher attaches a live doc:* stream watcher to Server, enabling
// POST /<token>/collab/watch and GET /<token>/collab?uri=...&stream=doc:...
// to seed and follow collaborative documents from the daemon.
func WithCollabWatcher(w CollabWatcher) ServerOption {
	return func(s *Server) {
		s.collabWatcher = w
	}
}

func renderTempl(ctx context.Context, c templ.Component) string {
	var buf bytes.Buffer
	if err := c.Render(ctx, &buf); err != nil {
		return ""
	}
	return buf.String()
}

// handleCollabPage serves the collaborative ADR preview page using the shared
// Base + ConnIndicator shell. When ?uri=...&stream=doc:... is provided and a
// CollabWatcher is configured, it attaches and seeds the document first.
func (s *Server) handleCollabPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	reqURI := r.URL.Query().Get("uri")
	reqStream := r.URL.Query().Get("stream")
	if reqStream != "" {
		if reqURI == "" {
			http.Error(w, "uri is required when stream is set", http.StatusBadRequest)
			return
		}
		if !strings.HasPrefix(reqStream, "doc:") {
			http.Error(w, "stream must start with doc:", http.StatusBadRequest)
			return
		}
		if s.collabWatcher != nil {
			if doc, err := s.collabWatcher.Watch(r.Context(), reqURI, api.StreamID(reqStream)); err != nil {
				if _, exists := s.collab.Get(reqURI); !exists {
					if errors.Is(err, collab.ErrCollabUnsupported) {
						http.Error(w, err.Error(), http.StatusNotImplemented)
						return
					}
					http.Error(w, err.Error(), http.StatusBadGateway)
					return
				}
			} else if doc.URI != "" {
				reqURI = doc.URI
			}
		}
	}

	docs := s.collab.List()

	var selected *collab.Document
	if reqURI != "" {
		doc, ok := s.collab.Get(reqURI)
		if !ok {
			http.NotFound(w, r)
			return
		}
		selected = &doc
	} else if len(docs) > 0 {
		first := docs[0]
		selected = &first
	}

	selectedURI := ""
	sseConnect := "collab/events"
	if selected != nil {
		selectedURI = selected.URI
		sseConnect = "collab/events?uri=" + url.QueryEscape(selected.URI)
	}

	var buf bytes.Buffer
	if err := templates.CollabPage("/"+s.token+"/", s.conn.Connected(), docs, selected, selectedURI, sseConnect).Render(r.Context(), &buf); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}

	setCollabHTMLHeaders(w)
	_, _ = w.Write(buf.Bytes())
}

// handleCollabDoc serves a read-only HTML fragment for a single collaborative
// document identified by ?uri=...
func (s *Server) handleCollabDoc(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	uri := r.URL.Query().Get("uri")
	if uri == "" {
		http.Error(w, "uri is required", http.StatusBadRequest)
		return
	}
	doc, ok := s.collab.Get(uri)
	if !ok {
		http.NotFound(w, r)
		return
	}

	var buf bytes.Buffer
	if err := templates.CollabDoc(doc).Render(r.Context(), &buf); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}

	setCollabHTMLHeaders(w)
	_, _ = w.Write(buf.Bytes())
}

// handleCollabWatch subscribes the daemon watcher to a collaborative document
// (file path or file:// URI plus optional doc:* stream) and seeds initial state
// from collab.status and ReadDoc, returning the rendered document fragment plus
// an out-of-band #collab-rail update.
func (s *Server) handleCollabWatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	uri := strings.TrimSpace(r.FormValue("uri"))
	if uri == "" {
		http.Error(w, "uri is required", http.StatusBadRequest)
		return
	}
	stream := strings.TrimSpace(r.FormValue("stream"))
	if stream != "" && !strings.HasPrefix(stream, "doc:") {
		http.Error(w, "stream must start with doc:", http.StatusBadRequest)
		return
	}
	if s.collabWatcher == nil {
		http.Error(w, "collab watcher unavailable", http.StatusServiceUnavailable)
		return
	}

	doc, err := s.collabWatcher.Watch(r.Context(), uri, api.StreamID(stream))
	if err != nil {
		switch {
		case errors.Is(err, collab.ErrInvalidDocStream):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, collab.ErrCollabUnsupported):
			http.Error(w, err.Error(), http.StatusNotImplemented)
		default:
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
		return
	}

	var buf bytes.Buffer
	if err := templates.CollabDoc(doc).Render(r.Context(), &buf); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	_ = templates.CollabRail(s.collab.List(), doc.URI, true).Render(r.Context(), &buf)

	setCollabHTMLHeaders(w)
	_, _ = w.Write(buf.Bytes())
}

// handleCollabEvents streams live collaborative document and rail updates over
// SSE. It subscribes to collabHub BEFORE reading initial state, pushes an
// immediate initial snapshot, and treats hub messages as wakeups — reading the
// latest state from s.collab on each wakeup so slow subscribers converge even
// if intermediate hub updates were dropped.
func (s *Server) handleCollabEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	uriFilter := r.URL.Query().Get("uri")

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Subscribe BEFORE reading initial state so no event between snapshot and
	// stream attachment can be missed.
	values, cancel := s.collabHub.Subscribe()
	defer cancel()

	bw := bufio.NewWriter(w)
	_, _ = bw.WriteString(": connected\n\n")
	if bw.Flush() != nil {
		return
	}
	flusher.Flush()

	if !s.writeInitialCollabSnapshot(r.Context(), bw, uriFilter) {
		return
	}
	flusher.Flush()

	ticker := time.NewTicker(sseHeartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			_, _ = bw.WriteString(": ping\n\n")
			if bw.Flush() != nil {
				return
			}
			flusher.Flush()
		case u, open := <-values:
			if !open {
				return
			}
			if !s.writeCollabUpdateFrame(r.Context(), bw, uriFilter, u) {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) writeInitialCollabSnapshot(ctx context.Context, bw *bufio.Writer, uriFilter string) bool {
	docs := s.collab.List()
	if uriFilter != "" {
		if doc, ok := s.collab.Get(uriFilter); ok {
			payload := renderTempl(ctx, templates.CollabDoc(doc)) + renderTempl(ctx, templates.CollabRail(docs, uriFilter, true))
			writeSSEFrame(bw, "collab", payload)
		} else if len(docs) > 0 {
			writeSSEFrame(bw, "collab-rail", renderTempl(ctx, templates.CollabRail(docs, uriFilter, false)))
		}
	} else if len(docs) > 0 {
		first := docs[0]
		payload := renderTempl(ctx, templates.CollabDoc(first)) + renderTempl(ctx, templates.CollabRail(docs, first.URI, true))
		writeSSEFrame(bw, "collab", payload)
	}
	return bw.Flush() == nil
}

func (s *Server) writeCollabUpdateFrame(ctx context.Context, bw *bufio.Writer, uriFilter string, u collab.Update) bool {
	docs := s.collab.List()
	if uriFilter != "" && u.URI != uriFilter {
		// Unselected document changed: refresh only #collab-rail so we do not
		// hijack the active #collab-doc preview.
		writeSSEFrame(bw, "collab-rail", renderTempl(ctx, templates.CollabRail(docs, uriFilter, false)))
		return bw.Flush() == nil
	}

	// Read the latest authoritative state from s.collab rather than rendering
	// u.Document directly, so slow subscribers converge even after dropped
	// intermediate hub messages.
	targetURI := uriFilter
	if targetURI == "" {
		targetURI = u.URI
	}
	var docHTML string
	selectedURI := uriFilter
	if doc, ok := s.collab.Get(targetURI); ok {
		docHTML = renderTempl(ctx, templates.CollabDoc(doc))
		if selectedURI == "" {
			selectedURI = doc.URI
		}
	} else {
		docHTML = renderTempl(ctx, templates.CollabClosed(targetURI))
	}
	railOOB := renderTempl(ctx, templates.CollabRail(docs, selectedURI, true))
	writeSSEFrame(bw, "collab", docHTML+railOOB)
	return bw.Flush() == nil
}

func setCollabHTMLHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
}
