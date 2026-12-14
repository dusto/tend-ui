package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/dusto/tend-ui/internal/version"
)

func TestHandleArgs(t *testing.T) {
	orig := version.Version
	version.Version = "v0.1.0-test"
	t.Cleanup(func() { version.Version = orig })

	tests := []struct {
		name        string
		args        []string
		wantHandled bool
		wantErr     bool
		wantStdout  string
	}{
		{
			name:        "no flags launches app",
			args:        nil,
			wantHandled: false,
		},
		{
			name:        "double dash version prints version and exits",
			args:        []string{"--version"},
			wantHandled: true,
			wantStdout:  "tend-ui v0.1.0-test\n",
		},
		{
			name:        "single dash version prints version and exits",
			args:        []string{"-version"},
			wantHandled: true,
			wantStdout:  "tend-ui v0.1.0-test\n",
		},
		{
			name:    "unknown flag returns error",
			args:    []string{"--unknown-flag"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			handled, err := handleArgs(tc.args, &stdout, &stderr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if handled != tc.wantHandled {
				t.Fatalf("handled = %v, want %v", handled, tc.wantHandled)
			}
			if stdout.String() != tc.wantStdout {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tc.wantStdout)
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), version.Version) {
				t.Fatalf("stdout %q missing version %q", stdout.String(), version.Version)
			}
		})
	}
}
