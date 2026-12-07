# Issue tracker: GitHub Issues

All issues for this repo live on GitHub: [Yangshifu1024/WattHarbor](https://github.com/Yangshifu1024/WattHarbor/issues).
Do not create or maintain new issue markdown files locally; historical files under `docs/feats/` are kept for archive reference only.

## Conventions

- Query and manage issues via GitHub CLI (`gh issue list`, `gh issue view <number> --comments`, `gh issue create`, `gh issue comment`, `gh issue edit`).
- Record goals, dependencies, acceptance criteria, and verification evidence directly on the corresponding GitHub Issue.
- Triage state uses GitHub issue labels defined in [triage-labels.md](triage-labels.md).

## When a skill says "publish to the issue tracker"

Create or update a GitHub Issue on `Yangshifu1024/WattHarbor` via `gh` (with user approval before mutating remote state).

## When a skill says "fetch the relevant ticket"

Run `gh issue view <number> --comments` to fetch the issue body and discussion directly from GitHub.
