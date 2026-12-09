# Contributing

## Tests

- Building from source needs Go 1.27.3 or newer, the `go` line of `go.mod`; CI and the release use
  the current stable Go. `go build ./cmd/pool` builds the binary. The installer never uses it: it
  installs a published release.
- Run `go test -race ./...` before every change. CI runs the same command.
- CI also runs `gofmt -l .`, `go vet`, `staticcheck`, `govulncheck`, `actionlint` and `shellcheck`
  on every script. Run them locally with the same versions the workflow installs.
- A test ships with the mutation that reddens it. If you add an assertion, break the code under
  test once and watch it fail.
- Tests use a fake GitHub server and a fake Docker; none touches the network.
- `go test -tags docker ./...` adds the smoke tests against the real Docker daemon. They need Docker
  running and network access: they download the actions/runner release and build the runner image.
  CI's `docker-linux` job runs them on Linux (`scripts/real-docker-tests.sh`), and fails if any of
  them skips; run them on macOS before a change to the runner mount, the entrypoint or the container
  spec.

## AI-assisted contributions

You may use coding assistants. In the pull request, say which parts a tool wrote. Run
`go test -race ./...` and the other checks above that your change touches, read every changed line,
and be ready to explain any of them. Pull requests that cannot answer a reviewer's question about
their own code are closed. Issues and comments must be written or checked by you; do not paste
unreviewed model output. Open tasks are labelled
[`help wanted`](https://github.com/Nezhinskiy/local-ci-pool/issues?q=is%3Aissue+is%3Aopen+label%3A%22help+wanted%22).

## Public repository hygiene

This repository is public and serves private ones. Keep every fixture, comment, document and
commit message free of private repository names, machine names and owner handles. Use neutral
names: `alpha`, `beta`, `examplemac`, `Example-MacBook`. `hygiene_test.go` rejects any `owner/repo`
reference other than this repository, and the `deny-list` CI job (`scripts/deny-list.sh`) checks the
tree, the file names, each pushed commit's message, author and committer, and every annotated tag's
name, tagger and message against a list that lives in an Actions secret.

## Workflows

- Every `runs-on` is a literal GitHub-hosted label. `hygiene_test.go` enforces it.
- Pin every action by its full commit SHA and note the version in a trailing comment.
