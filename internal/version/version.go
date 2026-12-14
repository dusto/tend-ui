// Package version exposes the build version for tend-ui. The default is "dev";
// release builds override it at link time via
// -ldflags "-X github.com/dusto/tend-ui/internal/version.Version=<tag>".
package version

// Version is the build version: a release tag (e.g. "v0.1.0") in a released
// binary, or "dev" in a local build.
var Version = "dev"
