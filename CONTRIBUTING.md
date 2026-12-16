# Contributing to flock

Thanks for your interest in contributing!

## Reporting issues

- Search existing issues first.
- Include your OS, architecture, Go version, and a minimal reproducer.
- Report security vulnerabilities privately, see [SECURITY.md](SECURITY.md).

## Issue first

Every pull request must be linked to an existing issue (bug report, feature request, or improvement).

1. Open an issue (or comment on an existing one) describing the problem and your proposed approach.
2. **Wait for feedback from a maintainer.** Do not open a pull request until a maintainer has confirmed that the change is wanted and the approach is acceptable.
3. Only then open a pull request that references the issue (e.g. `Fixes #123`).

Pull requests opened without a prior issue, or before maintainer feedback, may be closed without review.

## Development setup

Requirements:

- Go (see `go.mod`; CI tests `stable` and `oldstable`)
- [golangci-lint](https://golangci-lint.run/) v2
- `make`
- `jq` (only for cross-compilation checks)

## Workflow

1. Open an issue and wait for maintainer feedback (see [Issue first](#issue-first)).
2. Fork the repository and create a branch from `main`.
3. Make your changes.
4. Run the checks below.
5. Open a pull request describing what changes and why, and referencing the issue.

## Checks

```bash
make          # lint + test + cross-OS build
make test_race
```

On Linux, flock can use `fcntl` locks instead of `flock(2)` through the `flock_fcntl` build tag.
Run the matching targets when you touch Unix code:

```bash
make fcntl           # lint_fcntl + test_fcntl + build_fcntl
make test_race_fcntl
```

CI runs tests on Linux, macOS, and Windows.
Platform-specific code lives in `flock_unix.go`, `flock_unix_fcntl.go`, `flock_windows.go`, and `flock_others.go`,
so make sure your change doesn't break the other platforms: `make build_cross_os` helps.

## Code layout

Source files:

| File                  | Purpose                                                                                       |
|-----------------------|-----------------------------------------------------------------------------------------------|
| `flock.go`            | Platform-independent API: `Flock` type, `New`, options, `TryLockContext`/`TryRLockContext`.   |
| `flock_unix.go`       | `flock(2)` implementation (Linux without the `flock_fcntl` tag, macOS, BSDs, illumos).        |
| `flock_unix_fcntl.go` | POSIX `fcntl` implementation (AIX, Solaris, or Linux with the `flock_fcntl` tag).             |
| `flock_windows.go`    | Windows implementation based on `LockFileEx`.                                                 |
| `flock_others.go`     | Fallback for unsupported platforms (e.g. plan9): lock methods return `errors.ErrUnsupported`. |

Tests of non-exposed elements (`package flock`):

| File                                 | Purpose                                                            |
|--------------------------------------|--------------------------------------------------------------------|
| `flock_internal_test.go`             | Internal tests, shared by all implementations.                     |
| `flock_default_internal_test.go`     | Internal tests specific to the `flock(2)`/Windows implementations. |
| `flock_fcntl_linux_internal_test.go` | Internal tests specific to Linux with the `flock_fcntl` tag.       |
| `flock_unix_fcntl_internal_test.go`  | Internal tests of the `fcntl` implementation.                      |

Tests of exposed elements (`package flock_test`):

| File                        | Purpose                                                                                 |
|-----------------------------|-----------------------------------------------------------------------------------------|
| `flock_test.go`             | Public API tests, shared by all implementations.                                        |
| `flock_default_test.go`     | Public API tests specific to the `flock(2)`/Windows implementations (not `fcntl`).      |
| `flock_fcntl_linux_test.go` | Public API tests specific to Linux with the `flock_fcntl` tag.                          |
| `flock_unix_fcntl_test.go`  | Public API tests of the `fcntl` implementation (AIX, Solaris, Linux with `flock_fcntl`) |
| `flock_example_test.go`     | Runnable examples shown in the documentation.                                           |

## Code guidelines

- Code must pass `golangci-lint` (see `.golangci.yml`); `gofumpt` and `goimports` are used for formatting (`make lint_fix` fixes most issues).
- Add tests for bug fixes and new behavior.
- Keep tests of exposed elements and tests of non-exposed elements in separate files and packages:
  `*_test.go` files use `package flock_test` (public API only), and `*_internal_test.go` files use `package flock` (unexported elements).
- Tests must use [`github.com/stretchr/testify`](https://github.com/stretchr/testify) (`assert`/`require`) for assertions.
- Do not add new dependencies: changes must not modify the `require` blocks of `go.mod` (testify and `golang.org/x/sys` are the only ones in use).
- Keep the public API backward compatible.

## Commits and pull requests

- Use [Conventional Commits](https://www.conventionalcommits.org/) style titles, as in the history (e.g. `fix: tryCtx with context cancellation`, `chore: add more Make targets`).
- Keep pull requests focused: one logical change per PR.
- Make sure CI is green.

## License

By contributing, you agree that your contributions are licensed under the project's [BSD 3-Clause license](LICENSE).
