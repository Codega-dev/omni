# Agent entry files

`CLAUDE.md` and `AGENTS.md` at the repository root are the first files a model reads in omni. They are pointers into this knowledge base, never a second home for rules.

## CLAUDE.md is a pointer

`TestClaudeMdIsAPointer` in `internal/kbdocs/claudemd_test.go` keeps it so. It runs under `go test -short ./...` and asserts that `CLAUDE.md` exists, has at most 15 non-blank lines, contains `docs/kb/index.md`, names only paths that exist (every backticked token without a space that contains `/` or ends in `.md`), has no list items, and has at most one `# ` and one `## ` heading.

Why: a model reads `CLAUDE.md` before anything else. A rule written there forks the knowledge base: the two copies drift, and the model follows whichever it read first. So `CLAUDE.md` says what omni is, points at [the index](index.md), and names the gate. Every rule lives in a kb page.

`AGENTS.md` follows the same rule. It exists, has at most 6 non-blank lines, and points at `CLAUDE.md`; the same test asserts this.

To add a rule, write it in the kb page that owns the subject and link that page from [the index](index.md). Do not add it to `CLAUDE.md` or `AGENTS.md`.