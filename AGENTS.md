# Agent guidance

`squelchbeat` is a Go application deployed as a Docker container for capturing and transcribing digital radio transmissions (P25, DMR, NXDN) into an RF monitoring console and a chat-inspired talkgroup interface.

## Conventions

- Repository boilerplate (GitHub Actions, `Dockerfile`, `docs/_config.yml`, `justfile`, etc.) is managed via `.gitrepoforge` and tracked in `.managedfiles`. Update `.gitrepoforge` rather than hand-editing managed files when changing standard settings.
- Documentation lives under `docs/` and can be previewed locally with `just docs-serve`.

## Development

- Run `go build ./...`, `go vet ./...`, and `go test ./...` before committing changes.
- Keep tests self-contained using temporary directories and synthetic fixtures; do not depend on live radio hardware or production data.
