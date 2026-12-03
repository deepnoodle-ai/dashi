package mcp

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/deepnoodle-ai/dashi/internal/toolname"
)

// maxNameLen is the longest tool name that every model provider accepts.
const maxNameLen = toolname.MaxLen

// toolName returns the model-facing name of a remote tool. It depends only on
// the server name and the remote name, never on start order, so a resumed
// session finds the same tool. The form matches Claude Code, so a user keeps
// the permission rules written for it.
func toolName(server, remote string) string {
	name := "mcp__" + toolname.Sanitize(server) + "__" + toolname.Sanitize(remote)
	if len(name) <= maxNameLen {
		return name
	}
	// Hash the raw names: distinct names can sanitize to the same text.
	sum := sha256.Sum256([]byte(server + "\x00" + remote))
	return name[:maxNameLen-7] + "_" + hex.EncodeToString(sum[:3])
}
