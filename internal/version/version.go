// Package version holds the release version on its own, so that both the MCP
// server and the API clients under it can read it without importing each
// other.
package version

// Version is the release version. It is overridden at build time via
// -ldflags "-X github.com/datum-cloud/datum-mcp/internal/version.Version=..."
// so released binaries report their actual tag instead of this placeholder.
var Version = "dev"
