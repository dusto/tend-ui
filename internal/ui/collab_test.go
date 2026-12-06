package ui_test

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dusto/tend/api"

	"github.com/dusto/tend-ui/internal/bridge"
	"github.com/dusto/tend-ui/internal/collab"
	"github.com/dusto/tend-ui/internal/ui"
)

func newTestCollabServer(t *testing.T, extra ...ui.ServerOption) (*ui.Server, *collab.Tracker, *bridge.Hub[collab.Update]) {
	t.Helper()
	hub := bridge.NewHub[collab.Update]()
	tr := collab.NewTracker(hub)
	opts := append([]ui.ServerOption{ui.WithCollab(tr, hub)}, extra...)
	s, err := ui.NewServer(
		bridge.NewHub[api.Event](),
		bridge.NewHub[string](),
		&fakeLister{},
		&fakeSurface{},
		fakeConn{up: true},
		&fakeCmd{},
		opts...,
	)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, tr, hub
}

type fakeCollabWatcher struct {
	tracker *collab.Tracker
	watched []struct {
		uri    string
		stream api.StreamID
	}
	doc collab.Document
	err error
}

func (f *fakeCollabWatcher) Watch(_ context.Context, uri string, stream api.StreamID) (collab.Document, error) {
	f.watched = append(f.watched, struct {
		uri    string
		stream api.StreamID
	}{uri: uri, stream: stream})
	if f.err != nil {
		return collab.Document{}, f.err
	}
	doc := f.doc
	if doc.URI == "" {
		doc.URI = uri
	}
	if doc.StreamID == "" {
		doc.StreamID = stream
	}
	if f.tracker != nil {
		f.tracker.Upsert(doc)
	}
	return doc, nil
}

func TestCollabRoutesTokenGuardedAndReadOnly(t *testing.T) {
	s, tr, _ := newTestCollabServer(t)
	uri := "file:///repo/docs/adr/0009.md"
	tr.SetMarkdown(uri, "# ADR 0009")

	// Untokened paths must 404.
	u, _ := url.Parse(s.Base())
	for _, p := range []string{"/collab", "/collab/doc?uri=" + url.QueryEscape(uri), "/collab/events", "/collab/watch"} {
		u.Path = strings.SplitN(p, "?", 2)[0]
		if _, q, ok := strings.Cut(p, "?"); ok {
			u.RawQuery = q
		} else {
			u.RawQuery = ""
		}
		if status, _ := get(t, u.String()); status != http.StatusNotFound {
			t.Errorf("untokened GET %s = %d, want 404", p, status)
		}
	}

	// Read-only routes must reject POST with 405; watch rejects GET with 405.
	for _, p := range []string{"collab", "collab/doc?uri=" + url.QueryEscape(uri), "collab/events"} {
		if code := postForm(t, s.Base()+p, "x=1"); code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d, want 405", p, code)
		}
	}
	if status, _ := get(t, s.Base()+"collab/watch"); status != http.StatusMethodNotAllowed {
		t.Errorf("GET collab/watch = %d, want 405", status)
	}
}

func TestShellLinksToCollabPreviewAndBack(t *testing.T) {
	s, _, _ := newTestCollabServer(t)

	status, shellBody := get(t, s.Base())
	if status != http.StatusOK {
		t.Fatalf("GET shell = %d", status)
	}
	if !strings.Contains(shellBody, `href="collab"`) {
		t.Errorf("desktop shell missing link to collab preview:\n%s", shellBody)
	}

	if status, _ := get(t, s.Base()+"collab"); status != http.StatusOK {
		t.Fatalf("GET collab = %d", status)
	}
	_, collabBody := get(t, s.Base()+"collab")
	for _, want := range []string{
		`href="./"`,
		`action="collab/watch"`,
		`name="uri"`,
		`name="stream"`,
		"Watch document",
		`id="conn"`,
	} {
		if !strings.Contains(collabBody, want) {
			t.Errorf("collab preview missing %q:\n%s", want, collabBody)
		}
	}
}

func TestCollabWatchEndpointAndDeepLink(t *testing.T) {
	// Without a watcher attached, POST /collab/watch returns 503.
	noWatchSrv, _, _ := newTestCollabServer(t)
	if code := postForm(t, noWatchSrv.Base()+"collab/watch", "uri=file:///repo/adr.md"); code != http.StatusServiceUnavailable {
		t.Errorf("POST collab/watch without watcher = %d, want 503", code)
	}

	hub := bridge.NewHub[collab.Update]()
	tr := collab.NewTracker(hub)
	watcher := &fakeCollabWatcher{
		tracker: tr,
		doc: collab.Document{
			URI:       "file:///repo/docs/adr/0010.md",
			StreamID:  "doc:ws-1:0010",
			ApplyMode: collab.ApplyModeDirect,
			Markdown:  "# ADR 0010\n\nSeeded via watcher.",
		},
	}
	s, err := ui.NewServer(
		bridge.NewHub[api.Event](),
		bridge.NewHub[string](),
		&fakeLister{},
		&fakeSurface{},
		fakeConn{up: true},
		&fakeCmd{},
		ui.WithCollab(tr, hub),
		ui.WithCollabWatcher(watcher),
	)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() { _ = s.Close() }()

	// Validation errors -> 400.
	if code := postForm(t, s.Base()+"collab/watch", ""); code != http.StatusBadRequest {
		t.Errorf("POST collab/watch missing uri = %d, want 400", code)
	}
	if code := postForm(t, s.Base()+"collab/watch", "uri=file:///repo/a.md&stream=session:s1"); code != http.StatusBadRequest {
		t.Errorf("POST collab/watch non-doc stream = %d, want 400", code)
	}

	// Valid POST /collab/watch seeds the tracker and returns the rendered doc.
	req, _ := http.NewRequest(http.MethodPost, s.Base()+"collab/watch", strings.NewReader("uri=file:///repo/docs/adr/0010.md&stream=doc:ws-1:0010"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST collab/watch: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST collab/watch status = %d: %s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), "<h1>ADR 0010</h1>") || !strings.Contains(string(raw), "Seeded via watcher.") {
		t.Errorf("POST collab/watch body missing seeded markdown:\n%s", string(raw))
	}
	if !strings.Contains(string(raw), `hx-swap-oob="outerHTML:#collab-rail"`) {
		t.Errorf("POST collab/watch response missing OOB rail update:\n%s", string(raw))
	}
	if len(watcher.watched) != 1 || watcher.watched[0].stream != "doc:ws-1:0010" {
		t.Errorf("watcher calls = %+v", watcher.watched)
	}

	// Unsupported daemon returns 501 Not Implemented.
	watcher.err = collab.ErrCollabUnsupported
	if code := postForm(t, s.Base()+"collab/watch", "uri=file:///repo/docs/adr/0010.md"); code != http.StatusNotImplemented {
		t.Errorf("POST collab/watch unsupported daemon = %d, want 501", code)
	}
	watcher.err = nil

	// Deep link GET /collab?uri=...&stream=doc:... also invokes watcher and renders the page.
	tr.Close("file:///repo/docs/adr/0010.md")
	deepURL := s.Base() + "collab?uri=" + url.QueryEscape("file:///repo/docs/adr/0010.md") + "&stream=" + url.QueryEscape("doc:ws-1:0010")
	status, body := get(t, deepURL)
	if status != http.StatusOK {
		t.Fatalf("GET collab deep link = %d", status)
	}
	if !strings.Contains(body, "<h1>ADR 0010</h1>") || len(watcher.watched) != 3 {
		t.Errorf("deep link did not watch & render doc (watched=%d):\n%s", len(watcher.watched), body)
	}
}

func TestCollabRendersTruncatedNoticeAndLastAuthor(t *testing.T) {
	s, tr, _ := newTestCollabServer(t)
	uri := "file:///repo/docs/big.md"
	tr.Upsert(collab.Document{
		URI:       uri,
		Truncated: true,
		Sections: []collab.Section{{
			SectionID:           "sec-1",
			Heading:             "Large Section",
			OwnerSessionID:      "ses-holder",
			LastAuthorSessionID: "ses-applier",
			State:               collab.StateWorking,
		}},
	})

	status, body := get(t, s.Base()+"collab/doc?uri="+url.QueryEscape(uri))
	if status != http.StatusOK {
		t.Fatalf("GET collab/doc = %d", status)
	}
	for _, want := range []string{"Content truncated by daemon event size cap", "ses-holder", "last: ses-applier"} {
		if !strings.Contains(body, want) {
			t.Errorf("collab/doc missing %q:\n%s", want, body)
		}
	}
}

func TestCollabPageEmptyState(t *testing.T) {
	s, _, _ := newTestCollabServer(t)
	status, body := get(t, s.Base()+"collab")
	if status != http.StatusOK {
		t.Fatalf("GET collab = %d, want 200", status)
	}
	for _, want := range []string{
		"tend-ui · collab preview",
		"No collaborative documents open.",
		`sse-connect="collab/events"`,
		`sse-swap="collab"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("empty collab page missing %q:\n%s", want, body)
		}
	}
}

func TestCollabRendersMarkdownSectionsProposalsAndComments(t *testing.T) {
	s, tr, _ := newTestCollabServer(t)
	uri := "file:///repo/docs/adr/0009-live-collab.md"
	tr.Upsert(collab.Document{
		URI:       uri,
		StreamID:  "doc:ws-1:0009",
		ApplyMode: collab.ApplyModeStaged,
		Sections: []collab.Section{
			{SectionID: "sec-context", Heading: "Context", OwnerSessionID: "ses-1", State: collab.StateDone, StatusMessage: "complete"},
			{SectionID: "sec-auth", Heading: "Security", OwnerSessionID: "ses-2", State: collab.StateWorking, StatusMessage: "checking sandbox CSP"},
			{SectionID: "sec-diff", Heading: "Diff Strategy", OwnerSessionID: "ses-3", State: collab.StateStaged, StatusMessage: "proposal prop-1"},
			{SectionID: "sec-open", Heading: "Open Questions", OwnerSessionID: "ses-4", State: collab.StateNeedsInput, StatusMessage: "confirm TTL"},
		},
		Proposals: []collab.Proposal{
			{
				ProposalID: "prop-1",
				URI:        uri,
				SectionID:  "sec-diff",
				SessionID:  "ses-3",
				Summary:    "Use anchor-scoped patches",
				Diff:       "@@ -1,2 +1,2 @@\n-whole file write\n+anchor patch",
				Status:     collab.ProposalStatusPending,
			},
			{
				ProposalID: "prop-0",
				URI:        uri,
				SectionID:  "sec-context",
				SessionID:  "ses-1",
				Summary:    "Initial outline",
				Status:     collab.ProposalStatusRejected,
				Feedback:   "too brief",
			},
		},
		Comments: []collab.Comment{
			{CommentID: "c-1", URI: uri, SectionID: "sec-auth", SessionID: "ses-rev", Severity: "warning", Body: "Verify bluemonday allowlist"},
			{CommentID: "c-2", URI: uri, SectionID: "sec-open", Severity: "error", Body: "Blocking decision needed"},
		},
		Markdown: strings.Join([]string{
			"# ADR 0009: Live Collab",
			"",
			"<!-- @tend id=sec-auth role=security -->",
			"## Security",
			"",
			"| Layer | Policy |",
			"|---|---|",
			"| Shell | Inert HTML |",
			"",
			"```mermaid",
			"graph TD; A-->B;",
			"```",
			"<!-- @tend:end -->",
		}, "\n"),
	})

	// Check both the full /collab page and the /collab/doc fragment endpoint.
	for _, endpoint := range []string{
		s.Base() + "collab",
		s.Base() + "collab?uri=" + url.QueryEscape(uri),
		s.Base() + "collab/doc?uri=" + url.QueryEscape(uri),
	} {
		resp, err := http.Get(endpoint)
		if err != nil {
			t.Fatalf("GET %s: %v", endpoint, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", endpoint, resp.StatusCode)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s missing X-Content-Type-Options=nosniff, got %q", endpoint, got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s missing Cache-Control=no-store, got %q", endpoint, got)
		}
	}

	status, body := get(t, s.Base()+"collab/doc?uri="+url.QueryEscape(uri))
	if status != http.StatusOK {
		t.Fatalf("GET collab/doc = %d", status)
	}

	for _, want := range []string{
		"0009-live-collab.md",
		"doc:ws-1:0009",
		"read-only",
		// Compiled Markdown ADR + mermaid preserved as code block.
		"<h1>ADR 0009: Live Collab</h1>",
		"<table>",
		"Inert HTML",
		`class="language-mermaid"`,
		// Active section badges and statuses.
		"collab-state-done",
		"collab-state-working",
		"collab-state-staged",
		"collab-state-needs-input",
		"checking sandbox CSP",
		"confirm TTL",
		// Pending proposal diff card + diff line coloring.
		"prop-1",
		"Use anchor-scoped patches",
		`class="d-hunk"`,
		`class="d-del"`,
		`class="d-add"`,
		"anchor patch",
		`data-doc="file:///repo/docs/adr/0009-live-collab.md"`,
		// Resolved proposals collapsed with feedback.
		"Resolved Proposals",
		"too brief",
		// Review comments with severity badges.
		"collab-sev-warning",
		"collab-sev-error",
		"Verify bluemonday allowlist",
		"Blocking decision needed",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("collab/doc missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "@tend") {
		t.Errorf("directive comment leaked into rendered markdown:\n%s", body)
	}
}

func TestCollabDocErrorsAndMultiDocSelection(t *testing.T) {
	s, tr, _ := newTestCollabServer(t)
	uriA := "file:///repo/docs/a.md"
	uriB := "file:///repo/docs/b.md"
	tr.SetMarkdown(uriA, "# Doc A")
	tr.SetMarkdown(uriB, "# Doc B")

	// Missing uri on /collab/doc -> 400.
	if status, _ := get(t, s.Base()+"collab/doc"); status != http.StatusBadRequest {
		t.Errorf("GET collab/doc without uri = %d, want 400", status)
	}
	// Unknown uri -> 404.
	if status, _ := get(t, s.Base()+"collab/doc?uri=file:///missing.md"); status != http.StatusNotFound {
		t.Errorf("GET collab/doc unknown = %d, want 404", status)
	}
	if status, _ := get(t, s.Base()+"collab?uri=file:///missing.md"); status != http.StatusNotFound {
		t.Errorf("GET collab unknown = %d, want 404", status)
	}

	// Selecting Doc B via ?uri= renders Doc B and targets its SSE stream.
	status, body := get(t, s.Base()+"collab?uri="+url.QueryEscape(uriB))
	if status != http.StatusOK {
		t.Fatalf("GET collab?uri=B = %d", status)
	}
	if !strings.Contains(body, "<h1>Doc B</h1>") {
		t.Errorf("expected Doc B rendered:\n%s", body)
	}
	if !strings.Contains(body, `sse-connect="collab/events?uri=`+url.QueryEscape(uriB)+`"`) {
		t.Errorf("sse-connect did not target Doc B:\n%s", body)
	}
}

func TestCollabEscapesUntrustedContentNoJSExecution(t *testing.T) {
	s, tr, _ := newTestCollabServer(t)
	nastyURI := `file:///repo/<script>alert(1)</script>.md`
	tr.Upsert(collab.Document{
		URI:       nastyURI,
		ApplyMode: `" onclick="evil()`,
		Sections: []collab.Section{{
			SectionID:      `sec"><script>alert(2)</script>`,
			Heading:        `<img src=x onerror=alert(3)>`,
			OwnerSessionID: `ses"><svg onload=alert(4)>`,
			State:          `working" onmouseover="evil()`,
			StatusMessage:  `<script>alert(5)</script>`,
		}},
		Proposals: []collab.Proposal{{
			ProposalID: `p"><script>alert(6)</script>`,
			SectionID:  "sec-1",
			Summary:    `<img src=x onerror=alert(7)>`,
			Diff:       "+<script>alert(8)</script>",
			Status:     collab.ProposalStatusPending,
		}},
		Comments: []collab.Comment{{
			CommentID: "c-1",
			SectionID: "sec-1",
			Severity:  `error" onclick="evil()`,
			Body:      `<script>alert(9)</script>`,
		}},
		Markdown: "# Safe Heading\n\n<script>alert(10)</script>\n\n[bad](javascript:alert(11))\n\n<img src=x onerror=alert(12)>",
	})

	status, body := get(t, s.Base()+"collab/doc?uri="+url.QueryEscape(nastyURI))
	if status != http.StatusOK {
		t.Fatalf("GET collab/doc = %d", status)
	}
	// Parse the rendered HTML tokens using stdlib encoding/xml (HTML mode) and
	// verify zero untrusted elements, zero inline event-handler attributes, and
	// zero javascript:/data: URLs exist.
	dec := xml.NewDecoder(strings.NewReader(body))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	dec.Entity = xml.HTMLEntity
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("parse rendered HTML: %v", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch strings.ToLower(se.Name.Local) {
		case "script", "img", "svg", "iframe", "object", "embed":
			t.Errorf("forbidden element <%s> rendered in collab preview:\n%s", se.Name.Local, body)
		}
		for _, a := range se.Attr {
			key := strings.ToLower(a.Name.Local)
			if strings.HasPrefix(key, "on") {
				t.Errorf("event-handler attribute %s=%q rendered on <%s>", a.Name.Local, a.Value, se.Name.Local)
			}
			if key == "href" || key == "src" {
				val := strings.ToLower(strings.TrimSpace(a.Value))
				if strings.HasPrefix(val, "javascript:") || strings.HasPrefix(val, "data:") {
					t.Errorf("unsafe URL %s=%q rendered on <%s>", a.Name.Local, a.Value, se.Name.Local)
				}
			}
		}
	}
	for _, forbidden := range []string{"<script", "<img ", "<svg ", "javascript:", "#ZgotmplZ"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("untrusted markup %q leaked into collab preview:\n%s", forbidden, body)
		}
	}
	if !strings.Contains(body, "<h1>Safe Heading</h1>") {
		t.Errorf("safe markdown dropped:\n%s", body)
	}
}

func TestCollabSSEStreamsInitialSnapshotRailSyncAndClosure(t *testing.T) {
	s, tr, _ := newTestCollabServer(t)
	uriA := "file:///repo/adr-a.md"
	uriB := "file:///repo/adr-b.md"
	// Seed uriA BEFORE connecting so SSE must immediately push its initial snapshot.
	tr.SetMarkdown(uriA, "# INITIAL SNAPSHOT A")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	sseURL := s.Base() + "collab/events?uri=" + url.QueryEscape(uriA)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, sseURL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open collab SSE: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}

	sc := bufio.NewScanner(resp.Body)
	var (
		currentEvent   string
		sawInitialDoc  bool
		sawInitialOOB  bool
		triggeredLive  bool
		triggeredClose bool
		sawRailForB    bool
		sawLiveUpdateA bool
		sawClosedA     bool
	)
	for sc.Scan() {
		line := sc.Text()
		if ev, ok := strings.CutPrefix(line, "event: "); ok {
			currentEvent = ev
			continue
		}
		if strings.Contains(line, "INITIAL SNAPSHOT A") && currentEvent == "collab" {
			sawInitialDoc = true
		}
		if strings.Contains(line, `hx-swap-oob="outerHTML:#collab-rail"`) && currentEvent == "collab" {
			sawInitialOOB = true
		}
		if sawInitialDoc && sawInitialOOB && !triggeredLive {
			triggeredLive = true
			// Update an UNSELECTED document (uriB): must emit only event: collab-rail,
			// refreshing #collab-rail with adr-b.md without hijacking #collab-doc!
			tr.SetMarkdown(uriB, "# OTHER DOC MARKER")
			// Update selected document (uriA) via HandleEvent: must emit event: collab.
			payload, _ := json.Marshal(collab.AgentStatusEvent{
				URI:       uriA,
				SectionID: "sec-live",
				SessionID: "ses-live",
				State:     collab.StateWorking,
				Message:   "live-sse-marker-99",
			})
			if _, err := tr.HandleEvent(api.Event{
				StreamID: "doc:ws-1:a",
				Type:     collab.EventAgentStatus,
				Payload:  payload,
			}); err != nil {
				t.Fatalf("HandleEvent: %v", err)
			}
			continue
		}
		if strings.Contains(line, "OTHER DOC MARKER") {
			t.Fatalf("unselected doc content hijacked SSE stream (event=%q): %s", currentEvent, line)
		}
		if currentEvent == "collab-rail" && strings.Contains(line, "adr-b.md") {
			sawRailForB = true
		}
		if currentEvent == "collab" && strings.Contains(line, "live-sse-marker-99") {
			sawLiveUpdateA = true
			if !triggeredClose {
				triggeredClose = true
				// Close uriA after observing the live update: must emit closure notice.
				tr.Close(uriA)
			}
		}
		if currentEvent == "collab" && strings.Contains(line, "Collaborative document closed") {
			sawClosedA = true
			break
		}
	}
	if !sawInitialDoc || !sawInitialOOB {
		t.Fatalf("initial SSE snapshot incomplete: doc=%v oobRail=%v", sawInitialDoc, sawInitialOOB)
	}
	if !sawRailForB {
		t.Fatal("unselected document update did not refresh #collab-rail via event: collab-rail")
	}
	if !sawLiveUpdateA {
		t.Fatal("did not receive live collab update for selected doc over SSE")
	}
	if !sawClosedA {
		t.Fatal("did not receive document close notice over SSE")
	}
}

func TestCollabSSERendersLatestTrackerStateOnStaleHubWakeup(t *testing.T) {
	s, tr, hub := newTestCollabServer(t)
	uri := "file:///repo/converge.md"
	tr.SetMarkdown(uri, "# LATEST STATE V9")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.Base()+"collab/events?uri="+url.QueryEscape(uri), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open collab SSE: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	sc := bufio.NewScanner(resp.Body)
	sentStale := false
	sawAfterStale := false
	for sc.Scan() {
		line := sc.Text()
		if !sentStale && strings.Contains(line, "LATEST STATE V9") {
			sentStale = true
			// Broadcast a stale hub payload carrying V1 while Tracker holds V9;
			// SSE must read Tracker.Get and render V9 (not V1).
			hub.Broadcast(collab.Update{
				URI:       uri,
				EventType: collab.EventArtifactWritten,
				Document:  collab.Document{URI: uri, Markdown: "# STALE V1"},
			})
			continue
		}
		if strings.Contains(line, "STALE V1") {
			t.Fatalf("SSE rendered stale hub payload instead of latest tracker state: %s", line)
		}
		if sentStale && strings.Contains(line, "LATEST STATE V9") {
			sawAfterStale = true
			break
		}
	}
	if !sawAfterStale {
		t.Fatal("did not receive latest tracker state after wakeup")
	}
}
