# Agent Guidelines

## Pre-Commit Checks

Always run both linting and tests before creating a commit:

```sh
task lint
task test
```

- `task lint` runs `golangci-lint` (via Docker, matching CI) across the root module (`.`), `ocisqlite`, `ociui`, and `ocis3`.
- `task test` runs Go tests across the root module, `ocisqlite`, `ociui`, and `ocis3`. When modifying code under `ociui`, `ocisqlite`, or `ocis3`, also run `go test -race -count=1 ./...` in that module.
- Do not commit if lint or tests fail.

## Module Structure

- The root module (`github.com/ohseeeye/oci`) must remain standard-library-only at runtime (external dependencies in the root `go.mod` are for tests only).
- `ocisqlite`, `ocis3`, `ociui`, and `cmd/ocisrv` are separate Go modules with their own `go.mod` files.
- Keep `IDEAS.local.md` and `.worktrees/` out of version control.
