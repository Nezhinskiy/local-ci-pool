# Routing

The reference for the `route` action: the sharded workflow, every input and output, the heartbeat,
and how to route to a runner that is not this pool. The [README](../README.md#routing) has the minimal
workflow and what a run says when it [falls back](../README.md#when-it-falls-back).

Every machine that serves a repository in the container class registers a scale set with three
labels: the set's name, `<identity>`; `<identity>-local`, shared by all of those machines; and
`<identity>-local-<arch>` for its architecture, `arm64` or `amd64` (for the identity `alpha` on an
Apple silicon Mac: `alpha-local` and `alpha-local-arm64`). The docker class registers
`<identity>-docker` instead, and neither `-local` label. The `route` action emits
`<identity>-local` when at least one machine has a fresh heartbeat, and the hosted label you pass
otherwise. With `arch`, it counts only the machines of that architecture and emits
`<identity>-local-<arch>` (see [below](#tie-a-job-to-one-architecture)).

```yaml
jobs:
  route:
    runs-on: ubuntu-24.04
    outputs:
      label: ${{ steps.route.outputs.label }}
      shards: ${{ steps.route.outputs.shards }}
      local: ${{ steps.route.outputs.local }}
    steps:
      - id: route
        uses: Nezhinskiy/local-ci-pool/route@<40-hex sha>
        with:
          vars-json: ${{ toJSON(vars) }}
          identity: alpha
          hosted-label: ubuntu-24.04-arm
          hosted-shards: 4

  test:
    needs: route
    runs-on: ${{ needs.route.outputs.label }}
    strategy:
      matrix:
        # `shards` is 1 to 4 from the pool, and `hosted-shards` when it falls back:
        # this map has entries up to 4, so keep `hosted-shards` at 4 or less
        # (or extend the map) or the matrix is null exactly on fallback.
        shard: ${{ fromJSON('{"1":[1],"2":[1,2],"3":[1,2,3],"4":[1,2,3,4]}')[needs.route.outputs.shards] }}
    steps:
      - run: echo "shard ${{ matrix.shard }} of ${{ needs.route.outputs.shards }}"
```

`ubuntu-24.04-arm` runs the same architecture as an Apple silicon Mac, so where every machine of the
repository is one, a job runs on the same instructions whether it lands on a Mac or falls back, and
it costs less than the x64 label. It was available to a private repository of a personal account on
2026-10-28. Where your account has no arm runners, or every machine is an Intel Mac or an amd64
Linux or WSL2 machine, pass `hosted-label: ubuntu-24.04` instead; the Linux installer prints the
label that matches the machine. Where machines of both architectures serve the repository, a step
without `arch` can land on either: a job that needs one architecture takes its label from a step
with `arch` and that architecture's hosted label (see
[Tie a job to one architecture](#tie-a-job-to-one-architecture)).

Pin the action by its full commit SHA; Renovate's `github-actions` manager keeps it current. Take the
SHA of the latest release:

```sh
gh api "repos/Nezhinskiy/local-ci-pool/commits/$(gh release view --repo Nezhinskiy/local-ci-pool --json tagName --jq .tagName)" --jq .sha
```

| Input | Meaning |
|---|---|
| `vars-json` | `${{ toJSON(vars) }}`, the repository variables, which carry the heartbeats |
| `identity` | the repository identity, which is also the label prefix: 1 to 40 of `[a-z0-9-]` |
| `hosted-label` | the label to use when no machine is fresh: 1 to 64 of `[a-z0-9.-]` |
| `hosted-shards` | the shard count to use when no machine is fresh: 1 to 99 |
| `arch` | empty (default) counts every machine; `arm64` or `amd64` counts only the machines of that architecture. Anything else, GitHub's `ARM64` and `X64` included, fails the step |
| `local-label` | the label to use when a machine is fresh, 1 to 64 of `[a-z0-9.-]`; default `<identity>-local`, or `<identity>-local-<arch>` with `arch` (see [below](#use-the-routing-with-another-runner)) |
| `mode` | `auto` (default), or `hosted` to force the hosted label |
| `fallback` | what `auto` does when no machine is fresh: `hosted` (default) emits the hosted label; `wait` emits the local label with `shards` 1, so the jobs wait for a machine; `skip` emits the hosted label and `skip: true`. Each says so in a notice |

| Output | Meaning |
|---|---|
| `label` | use it directly in `runs-on`, without `fromJSON` |
| `shards` | how many parallel shards to run: the sum of the fresh machines' slots, at most 4, or `hosted-shards` (1 to 99) when no machine is fresh |
| `local` | `true` when the local label was emitted (a fresh machine, or `fallback: wait`), `false` otherwise |
| `skip` | `true` only when no machine is fresh and `fallback` is `skip`; gate the jobs on it with `if:` |

`mode` forces a route whatever the heartbeats say; `fallback` applies only in `auto`, and only when
no machine is fresh.

A heartbeat is the variable `CI_POOL_HB_<MACHINE>` with the value
`"<unix epoch> <slots> <free> <arch>"`, for example `"1796916768 3 2 arm64"`: `<slots>` is 1 to 8,
`<free>` (0 to 8) is the slots that machine would fill now, and `<arch>` is `arm64` or `amd64`. The
routing counts the slots alone. It is fresh when it is at most 300 seconds old and at most 30 seconds
in the future. Keys and values that do not match that shape are ignored.

When it falls back, `route` says so in an annotation. With `arch`, `<a>` below is the architecture
and a space, and the newest heartbeat is the newest of that architecture; without it, `<a>` is
empty:

```
::notice title=local-ci-pool::no <a>heartbeat found; running on <label>
::warning title=local-ci-pool::no fresh <a>heartbeat (the newest, CI_POOL_HB_EXAMPLEMACBO, is 1d 18h old); running on <label>
::warning title=local-ci-pool::no fresh <a>heartbeat (the newest, CI_POOL_HB_EXAMPLEMACBO, is in the future); running on <label>
::notice title=local-ci-pool::no fresh <a>machine; jobs wait for one on <label>
::notice title=local-ci-pool::no fresh <a>machine; skip is true
```

## Tie a job to one architecture

A job whose label comes from a step without `arch` runs on any fresh machine, of either
architecture. A job that needs one takes its label from a step with `arch`, and falls back to that
step's own `hosted-label` when no machine of that architecture is fresh. A workflow with both kinds
runs the action twice in its `route` job, with no extra job:

```yaml
  route:
    runs-on: ubuntu-24.04
    outputs:
      any: ${{ steps.any.outputs.label }}
      arm64: ${{ steps.arm64.outputs.label }}
    steps:
      - id: any
        uses: Nezhinskiy/local-ci-pool/route@<40-hex sha>
        with: { vars-json: "${{ toJSON(vars) }}", identity: alpha, hosted-label: ubuntu-24.04-arm, hosted-shards: 1 }
      - id: arm64
        uses: Nezhinskiy/local-ci-pool/route@<40-hex sha>
        with: { vars-json: "${{ toJSON(vars) }}", identity: alpha, arch: arm64, hosted-label: ubuntu-24.04-arm, hosted-shards: 1 }
```

A tied job then has `runs-on: ${{ needs.route.outputs.arm64 }}`, and an untied one
`runs-on: ${{ needs.route.outputs.any }}`.

## Use the routing with another runner

The `route` action does not care what serves the local label. For a runner that is not this pool
(deckhand, runscaler, mac-runner, a plain self-hosted runner), pass the label it registers with as
`local-label`, and publish the heartbeat with [`route/heartbeat.sh`](../route/heartbeat.sh):

```yaml
        with:
          vars-json: ${{ toJSON(vars) }}
          identity: alpha
          local-label: my-mac
          hosted-label: ubuntu-24.04-arm
          hosted-shards: 4
```

```sh
route/heartbeat.sh --repo OWNER/NAME --machine MYMAC --slots 2 --arch arm64 --check 'docker info >/dev/null'
```

It sets `CI_POOL_HB_<MACHINE>` to `"<unix epoch> <slots> 0 <arch>"`; run it every two minutes.
`--arch` is required, `arm64` or `amd64`, so that a step with `arch` (and an explicit `local-label`,
which is used as given) counts the machine only for its architecture. `<free>` is always 0: the
script does not know what is in use, so it never holds a pool back in `machines`. If `--check`
fails, nothing is written, so the routing falls back. Authenticate with a fine-grained personal
access token limited to that one repository, with *Variables: read and write*, in `GH_TOKEN`, not
with your ambient `gh` login. launchd starts a job with a minimal `PATH`, so the plist sets both. This
is the example from the script's header, which also has the cron form:

```xml
<key>ProgramArguments</key>
<array>
  <string>/path/to/heartbeat.sh</string>
  <string>--repo</string><string>OWNER/NAME</string>
  <string>--machine</string><string>MYMAC</string>
  <string>--slots</string><string>2</string>
  <string>--arch</string><string>arm64</string>
  <string>--check</string><string>docker info >/dev/null</string>
</array>
<key>EnvironmentVariables</key>
<dict>
  <key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string>
  <key>GH_TOKEN</key><string>github_pat_...</string>
</dict>
<key>StandardErrorPath</key><string>/Users/YOU/Library/Logs/heartbeat.err</string>
<key>StartInterval</key><integer>120</integer>
```

Keep that plist private (`chmod 600`): the token is in it. `heartbeat.sh` refuses a public repository
(exit 2), as the pool does, because a pull request from a fork would run on your machine. Unlike the
pool, the script checks only the repository's visibility, not its owner, so it also publishes
heartbeats for a private repository owned by an organization. The pool itself serves only your
personal account's repositories.
