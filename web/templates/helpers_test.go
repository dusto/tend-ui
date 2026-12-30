package templates

import (
	"context"
	"encoding/json"
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dusto/tend/api"
)

func TestChoiceButtons(t *testing.T) {
	for _, tc := range []struct {
		kind, class, endpoint string
	}{
		{api.ChoiceAllowOnce, "btn approve", "approve"},
		{api.ChoiceAllowAlways, "btn approve always", "approve"},
		{api.ChoiceRejectOnce, "btn deny", "deny"},
		{api.ChoiceRejectAlways, "btn deny always", "deny"},
	} {
		c := api.ApprovalChoice{Kind: tc.kind}
		if got := choiceClass(c); got != tc.class {
			t.Errorf("choiceClass(%s) = %q, want %q", tc.kind, got, tc.class)
		}
		if got := choiceEndpoint(c); got != tc.endpoint {
			t.Errorf("choiceEndpoint(%s) = %q, want %q", tc.kind, got, tc.endpoint)
		}
	}
}

func TestEventSummaryShowsHowAnApprovalWasAnswered(t *testing.T) {
	ev := func(r api.ApprovalResolved) api.Event {
		raw, _ := json.Marshal(r)
		return api.Event{Type: "approval_resolved", Payload: raw}
	}
	for _, tc := range []struct {
		r    api.ApprovalResolved
		want string
	}{
		{api.ApprovalResolved{Approved: true, Choice: api.ChoiceAllowAlways, Responder: "nvim-1"}, "always allowed by nvim-1"},
		{api.ApprovalResolved{Approved: false, Choice: api.ChoiceRejectOnce, Responder: "tend-approvals-7"}, "denied by tend-approvals-7"},
		{api.ApprovalResolved{Approved: false, Reason: "cancelled: turn ended"}, "denied — cancelled: turn ended"},
	} {
		if got := evSummary(ev(tc.r)); got != tc.want {
			t.Errorf("evSummary(%+v) = %q, want %q", tc.r, got, tc.want)
		}
	}
	if evSummary(api.Event{Type: "task_created"}) != "" {
		t.Error("non-approval events have no summary")
	}
}

// The shared golden approval.list fixtures, vendored from
// tend/testdata/approval-fixtures (G-0013 R4): every populated display field of
// every fixture must render, and detail never does.
func TestApprovalsPanelRendersGoldenFixtures(t *testing.T) {
	files, _ := filepath.Glob("testdata/approval-fixtures/*.json")
	if len(files) < 10 {
		t.Fatalf("golden fixtures missing: %v", files)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var res api.ApprovalListResult
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		var b strings.Builder
		if err := ApprovalsPanel(res.Approvals, "").Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		out := html.UnescapeString(b.String())
		d := res.Approvals[0].Display
		want := []string{d.Title, d.Subtitle, d.Context, d.Command}
		want = append(want, d.Body...)
		for _, r := range d.Risk {
			want = append(want, "⚠ "+r)
		}
		want = append(want, strings.Split(d.Diff, "\n")...)
		for _, c := range d.Choices {
			want = append(want, c.Label)
		}
		for _, w := range want {
			if w != "" && !strings.Contains(out, w) {
				t.Errorf("%s: missing %q", filepath.Base(f), w)
			}
		}
		if strings.Contains(out, "tool_call_id") {
			t.Errorf("%s: rendered detail", filepath.Base(f))
		}
	}
}
