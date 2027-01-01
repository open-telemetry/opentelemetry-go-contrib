# Shared

Code under this directory contains reusable internal code
which is distributed across packages using `//go:generate gotmpl`
in `gen.go` files.

## Workflow

- Edit the `.tmpl` source files under `internal/shared/` rather than generated `// DO NOT MODIFY` files.
- Check sibling templates in the same directory when changing shared behavior or contracts.
- Keep `git diff` under `internal/shared/` focused on your change before regenerating so unrelated edits do not fan out into generated copies.
- Run `make go-generate` from the repository root to regenerate every consuming module.
- Wire any new hooks, options, or behavioral tests into each consuming module and run `go test -race ./...` in every affected module.
- Keep companion design docs (such as [logutil/DESIGN.md](./logutil/DESIGN.md)) aligned when changing shared invariants.
