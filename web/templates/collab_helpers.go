package templates

import (
	"net/url"
	"strings"

	"github.com/dusto/tend-ui/internal/collab"
)

func collabDocPageURL(uri string) string {
	return "collab?uri=" + url.QueryEscape(uri)
}

func collabSectionLabel(s collab.Section) string {
	if s.Heading != "" {
		return s.Heading
	}
	return s.SectionID
}

func collabApplyModeLabel(mode string) string {
	if mode != "" {
		return mode
	}
	return collab.ApplyModeStaged
}

func collabSeverityLabel(sev string) string {
	if sev != "" {
		return sev
	}
	return "info"
}

// collabStateClass maps a section state to a closed allowlist of CSS classes so
// untrusted state values cannot inject arbitrary class names.
func collabStateClass(state string) string {
	switch state {
	case collab.StateWorking:
		return "collab-state-working"
	case collab.StateStaged:
		return "collab-state-staged"
	case collab.StateNeedsInput:
		return "collab-state-needs-input"
	case collab.StateDone:
		return "collab-state-done"
	case collab.StateError:
		return "collab-state-error"
	case collab.StateQueued:
		return "collab-state-queued"
	default:
		return "pill-idle"
	}
}

// collabSeverityClass maps a review comment severity to a safe CSS class.
func collabSeverityClass(sev string) string {
	switch strings.ToLower(sev) {
	case "error":
		return "collab-sev-error"
	case "warning", "warn":
		return "collab-sev-warning"
	default:
		return "collab-sev-info"
	}
}

// collabApplyModeClass maps a document apply mode to a safe CSS class.
func collabApplyModeClass(mode string) string {
	switch mode {
	case collab.ApplyModeDirect:
		return "collab-mode-direct"
	case collab.ApplyModeGated:
		return "collab-mode-gated"
	default:
		return "collab-mode-staged"
	}
}

func collabResolvedStatusClass(status string) string {
	if status == collab.ProposalStatusAccepted {
		return "collab-state-done"
	}
	return "collab-state-error"
}
