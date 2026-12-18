# Contributing

Issues and pull requests are welcome.

- `make check` and `make e2e` pass before a pull request; a new behaviour comes with a test that fails
  without it.
- The schema moves only forward: add a migration in `internal/schema`, never edit one that has shipped.
- Nothing private in the repository: no real hostnames, addresses, account ids or tokens. Examples use
  `example.com`.
- One logical change per commit. Releases are tags (`vX.Y.Z`) made with `deploy/release.sh`.
