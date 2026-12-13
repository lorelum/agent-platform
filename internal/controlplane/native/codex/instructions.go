package codex

// UserInstructionsPath stays on the existing Codex home PVC. A nonempty
// AGENTS.override.md takes precedence; applying AGENTS.md never removes it.
const UserInstructionsPath = "/root/.codex/AGENTS.md"
