// Package docs embeds the agent-facing API reference (AGENT_API.md) so the
// server can serve it at GET /docs without the repo being present at runtime.
// AGENT_API.md in this directory is the single source of truth — edit it and
// rebuild to update the served docs. Keep it in sync with the redirect
// signposts in internal/web (they all point here).
package docs

import _ "embed"

// AgentAPI is the full agent-facing API reference: this directory's
// AGENT_API.md, embedded at build time.
//
//go:embed AGENT_API.md
var AgentAPI string
