# Agent Guidelines

## Pre-Commit Checks

Always run both linting and tests before creating a commit:

```sh
task lint
task test
```

- `task lint` runs `golangci-lint` (via Docker, matching CI) across the root module (`.`), `ocisqlite`, and `ociui`.
- `task test` runs Go tests across the root module, `ocisqlite`, and `ociui`. When modifying code under `ociui` or `ocisqlite`, also run `go test -race -count=1 ./...` in that module.
- Do not commit if lint or tests fail.

## Module Structure

- The root module (`github.com/ohseeeye/oci`) stays lightweight at runtime: its only non-stdlib runtime dependency is `github.com/ohseeeye/pail-go` (itself standard-library-only, used by `ocis3`). Other external dependencies in the root `go.mod` are for tests only.
- `ocisqlite`, `ociui`, and `cmd/ocisrv` are separate Go modules with their own `go.mod` files.
- Keep `IDEAS.local.md` and `.worktrees/` out of version control.
