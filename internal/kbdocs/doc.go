// Package kbdocs holds tests that keep the agent entry files (CLAUDE.md and
// AGENTS.md at the repository root) short pointers into docs/kb/index.md.
// It has no runtime code. See docs/kb/agent-entry-files.md.
//
// **invariant:** CLAUDE.md and AGENTS.md carry no rules of their own; every
// rule lives in docs/kb, reached from docs/kb/index.md.
package kbdocs
