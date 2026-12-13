# Architecture

git-chat is headless. Its stable boundary is repository-aware chat,
knowledge storage, and read-only git tooling rather than an application UI.

## Entry points

- `git-chat chat` calls the chat service in-process for a single terminal turn.
- `git-chat mcp` exposes repository and knowledge tools over stdio.
- `git-chat local` serves the Connect API on loopback and issues a local claim
  token.
- `git-chat serve` serves the Connect API with SSH pairing and registered
  principals.

## Packages

- `internal/repo` owns confined, read-only repository inspection: trees, files,
  history, blame, status, comparisons, diffs, and search.
- `internal/chat` owns model turns, tool execution, and knowledge-card promotion
  and invalidation.
- `internal/storage` owns SQLite migrations and persistent sessions, cards,
  provenance, configuration, and search indexes.
- `internal/auth` owns local claims, session cookies, SSH identities, and
  authorization interceptors.
- `internal/rpc` wires the generated Go Connect handlers. It serves no static
  application assets.
- `internal/mcp` adapts repository operations to MCP tools.

## Data and trust boundaries

Repository IDs resolve through the registry; clients never supply arbitrary
server filesystem roots. Git reads use fixed executable arguments and repository
confinement. Connect repository and chat methods require an authenticated
principal. Local mode refuses non-loopback addresses. Knowledge cards retain the
commit and blob provenance used to derive them so changed source can invalidate
stale answers.

The chat service builds model context from repository metadata, recent commits,
a bounded tree and overview, supported `@path` mentions and session history.
It replays persisted tool results, not new reads inferred from assistant prose.
When available, `get_diff` supplies patches to the model. No client-side marker
expansion or particular renderer is required.

## Protocol

`proto/gitchat/v1` remains the source of truth. Buf generates Go messages and
Connect handlers under `gen/go`. Repokit maintains the generated TypeScript
descriptors in `@jpahd/git-chat-protocol`. Chatworks reexports those same
objects from its `/proto/auth`, `/proto/chat` and `/proto/repo` entries.

## User interfaces

git-chat does not serve a browser UI. A browser application can use Chatworks
components with its own hosts or connect them to git-chat. The application
chooses the repository and connection; the server authorizes each request.

Chatworks' optional history reader accepts a provider. Repokit's git-chat
provider uses only `ListBranches`, `ListCommits` and `GetDiff`. Other hosts can
implement the provider around local Git reads. Neither approach turns private
source annotations into knowledge cards: git-chat has no annotation RPC and
does not synchronize Repokit's private note store.
