# Contributing

Thanks for taking an interest in Bellwether. Issues and pull requests are welcome. This is a small project run by one maintainer, so replies may take a few days.

## Before you start

- **Found a bug or have an idea?** Open an issue first and describe what you expected and what happened. For anything larger than a small fix, agree on the approach before writing code.
- **Found a security problem?** Do not open an issue. See [SECURITY.md](SECURITY.md).

## Setting up

You need Go (the version in `go.mod`). Docker is optional and only needed for the Postgres-backed parts.

```bash
make test        # unit tests with the race detector
make selftest    # starts the real binary and checks it end to end (no Docker, no money)
make demo        # browser demo with Try-it buttons
make db          # throwaway Postgres in Docker on :5433
```

Never point `selftest` or the tests at a database you care about.

## Making a change

1. Fork the repository and create a branch.
2. Keep the change focused: one fix or feature per pull request.
3. Add or update tests. Anything that changes how calls are allowed or blocked needs a test.
4. Before pushing, run:
   ```bash
   gofmt -l .          # must print nothing
   go vet ./...
   go test -race -count=1 ./...
   ```
5. Open a pull request and explain what changed and why.

CI runs the same checks plus `staticcheck`, `govulncheck` and a container smoke test.

## Commit messages

Use conventional commits: `feat:`, `fix:`, `test:`, `docs:` or `chore:`, a short summary, then a body that explains why.

## Ground rules

- **Never store prompts or replies.** Bellwether records metadata only; changes must keep it that way.
- **Fail open.** A problem in the database, alerts or postmortems must never stop agents' calls. Only the rules the user configured may block a call.
- **Keep the call path fast.** Anything slow belongs in the background queues.
- Keep configuration in environment variables, with a safe default, documented in the README.

## License

By contributing, you agree that your contribution is licensed under the Apache License 2.0, the same as the project.
