// Package version holds build-time version information.
package version

// Version is set at build time via -ldflags.
var Version = "0.1.0-dev"

// ProtocolVersion is the client signaling protocol version (Architecture §5).
const ProtocolVersion = 1
