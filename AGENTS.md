# Repository Guidelines

## Project Structure & Module Organization

This is a Go OpenAI-compatible routing gateway. Single module `github.com/nanorouter/nanorouter`; executable entry point is `cmd/nanorouter/main.go`. All core logic (routing, upstream adaptation, usage parsing, SQLite/PostgreSQL persistence, request sanitization, backpressure) lives in one package, `internal/router/`, so `go test ./...` is effectively a single package. Tests sit beside implementation as `internal/router/*_test.go`. Keep user-facing setup in `README.md`, architectural decisions in `docs/design.md`, and runnable provider examples in `config.example.yaml`.

## Design Reference

Read [docs/design.md](docs/design.md) before changing routing, upstream protocol adaptation, retry or
backpressure behavior, persistence, observability, deployment boundaries, or security assumptions. Keep
that document updated when a change alters the architecture or one of its explicit trade-offs; avoid
duplicating the full design rationale in this file.

## Build, Test, and Development Commands

- `go run ./cmd/nanorouter --config config.yaml` — run the gateway locally; `--debug` forces colored text logs at DEBUG level. `make build` (outputs `bin/nanorouter`) and `make run` are equivalent shortcuts.
- `go test ./...` — run all unit tests; execute before every handoff. Focused runs: `go test ./internal/router` or `go test ./internal/router -run '^Test<Name>$'`. Perf work uses the benchmarks in `internal/router/benchmark_test.go` or `scripts/bench.sh` / `scripts/profile.sh`.
- `go vet ./...` — detect common Go correctness issues.
- `make smoke-api-keys` — build the binary and start three temporary gateways to verify API Key auth modes, generation scope and revocation; requires `go` and `python3`.
- `NANOROUTER_TEST_POSTGRES_DSN=... go test ./internal/router -run APIKeyPostgres` — PostgreSQL migration/store test; skipped when the DSN is unset.
- `go build -buildvcs=false ./cmd/nanorouter` — build without requiring Git metadata; use this in this workspace (the Dockerfile also builds this way).
- `gofmt -w cmd internal` — format changed Go files before testing.

Copy `config.example.yaml` to `config.yaml`; both are gitignored along with `nanorouter.db` and `bin/` — never commit real API keys, the generated database, or build artifacts.

## Coding Style & Naming Conventions

Use standard Go formatting and package names in lowercase. Prefer small, focused functions and explicit error handling. Keep provider-specific transformations in `internal/router/` rather than the HTTP entry point. Use `goccy/go-json` (`json` import alias) for JSON handling, `zap` for structured logs, and avoid logging prompts, completions, authorization headers, or keys. Add short Chinese comments for non-obvious routing, fallback, streaming, or compatibility decisions (docs and config comments are in Chinese too).

## Testing Guidelines

Use the standard `testing` package with `httptest` and in-memory SQLite (`sql.Open("sqlite3", ":memory:")`). Name tests `Test<Behavior>` (for example, `TestCandidateSpecificRequestSanitization`). Cover both success and failure behavior when changing routing: 429 fallback, disabled candidates, request rewriting, SSE usage extraction, and provider-specific adapters. Do not call real upstream APIs in tests.

## Commit & Pull Request Guidelines

Branch is `main` mirrored to two remotes: `origin` (Gitea, `git@coding.fly97.fun:fly97/nanorouter.git`) and `github` (private GitHub, `https://github.com/flyzstu/nanorouter.git`). By default every commit, tag, and history rewrite must be pushed to both remotes and both must end up pointing at the same SHAs — only skip one side when the user explicitly asks. Push both and verify with `git push origin main && git push github main` (add `--tags` / `--force` as needed) and `git ls-remote origin main && git ls-remote github main`.

Use Conventional Commit-style messages: `feat: add cerebras route`, `fix: preserve stream usage`, or `docs: update provider setup`. Keep commits focused. Pull requests should explain the affected endpoints/providers, configuration changes, fallback or compatibility implications, and verification commands run. Include sanitized request/response examples for protocol changes.

## CI & Container

The Gitea Actions workflow in `.gitea/workflows/image-on-tags.yaml` builds the Docker image only on **tag pushes** (plus `workflow_dispatch` for manual reruns); `main` pushes and PRs no longer trigger it, so one release is never built twice. A tag run pushes `:<sha>`, `:<tag>` and `:latest` to the Gitea container registry; a manual run on a branch pushes `:<sha>` and `:main`. Dockerfile deploys distroless non-root and reads `/etc/nanorouter/config.yaml`.

## Security & Configuration

Use environment variables referenced by `api_key_env`; do not place secrets in YAML. The sanctioned on-disk exceptions are `~/.nanorouter/zcode_token.json`, `~/.nanorouter/mistral_token.json`, `~/.nanorouter/qwen_oauth_creds.json` and `~/.nanorouter/qwen_subscription_credentials.json` (0600, written only by the `login zcode` / `login mistral` / `login qwen` subcommands and read back by candidates with `zcode_token_file: true` / `mistral_token_file: true` / `qwen_oauth: true` / `qwen_subscription: true`). The official CLI credential files (`~/.zcode/`, `~/.qwen/`) are read-only fallbacks and must never be written or deleted by the gateway. Treat `responses_via_chat_completions` as a limited adapter: unsupported Responses features must fail explicitly rather than being silently dropped.
