---
name: shuntman
description: Set up shuntman, a pool of self-hosted GitHub Actions runners on the user's own machines, for a private repository on their personal GitHub account. Use when the user wants to run GitHub Actions jobs on their own Mac (Apple silicon), Linux PC (Ubuntu 24.04, x86_64 or arm64) or Windows PC through WSL2, wants to save hosted Actions minutes on a private repository, or asks to install, check or troubleshoot shuntman. It writes the marker and the route job, runs the installer with the user's consent on macOS (on Linux and WSL2 the user runs it, since it needs sudo), and checks that a job runs on the machine.
---

# Set up shuntman

shuntman runs each job of a private repository in a throwaway Docker container on a machine the user
owns. A short `route` job on a GitHub-hosted runner picks the label for each run: the machines'
label while one of them is awake, otherwise the fallback the user chose (GitHub-hosted runners by
default). No token goes into the repository.

Work through the steps in order. Each one ends with a check. When a check fails, stop, tell the user
what you saw, and follow the link given for that step. Do not guess past a failed check.

The repository's README is the source of truth: <https://github.com/shuntman/shuntman#quick-start>.
If it disagrees with this file, follow the README and tell the user.

## Rules

- Ask before you run the installer, and before every commit and push to the user's repository.
- Never type a password, a token or a one-time code. Never run `gh auth token`, and never pass
  `--show-token` to `gh auth status`: the setup never needs the token's value. Never read or print
  the pool's health token (`health-*.token` in the pool's folder) and never call `/healthz` with it;
  use `shuntman status`, which sends it itself.
- Never run a command with `sudo`. On Linux and WSL2 the user runs the installer in their own
  terminal, and so every `sudo` command the runbook names (`systemctl`, `hostnamectl`, `chcon`), and
  every edit of `/etc/wsl.conf` or `.wslconfig`. Show the user the command; do not run it.
- Never run `./install.sh --uninstall` or `--replace-other-user`, and never delete
  `SHUNTMAN_HB_*` variables, unless the user asks for exactly that.
- Never put a token or secret in the repository. The setup does not need one.
- Do not change Docker's or the system's settings yourself. Tell the user what to change.
- Do not promise more than the README does. In particular, do not say it is faster or slower than
  GitHub-hosted runners: say that it depends on the machine and the jobs, as the README's FAQ does.
  Do not say CI keeps running once the account's hosted jobs are blocked.

## 0. Check that shuntman fits

Ask the user, or check, and stop if any answer is no:

1. **The repository is private and owned by the user's personal account.** Public repositories are
   refused and organization repositories are not served.
   `gh api repos/OWNER/NAME --jq '"\(.private) \(.owner.type)"'` prints `true User`.
2. **The machine is supported:**
   - a Mac with Apple silicon and Docker Desktop (tested on macOS 27), awake and logged in;
     the pool finds OrbStack's and Colima's sockets, but no job has run on either;
   - Ubuntu 24.04 with systemd, on x86_64 or arm64, with rootful Docker Engine 28 or newer;
   - a Windows PC on x86_64 through WSL2: Ubuntu 24.04 with `systemd=true`, and Docker Engine in
     the distro or Docker Desktop's WSL integration turned on for it.
   Only these combinations are tested. Anything else (an Intel Mac, another Linux distribution,
   another Docker on a Mac) is untested: say so and let the user decide. Rootless Docker is not
   supported: stop.
3. **The jobs do not need Docker.** A job container has no Docker socket, so `services:`, a job
   `container:`, Docker container actions and `docker build` do not work. Keep such jobs on
   GitHub-hosted runners. On macOS they can use the docker class instead:
   <https://github.com/shuntman/shuntman/blob/main/docs/docker-class.md>.
4. **The jobs are Linux jobs.** They run in the machine's architecture: arm64 on Apple silicon,
   usually amd64 on Linux and WSL2. macOS and Windows jobs stay on GitHub-hosted runners.

## 1. Check the tools

```sh
gh auth status
docker version --format '{{.Server.Version}} (API {{.Server.APIVersion}})'
```

Check:
- `gh` is 2.68 or newer (`gh --version`) and logged in as the account that owns the repository, with
  the `repo` and `workflow` scopes. If a scope is missing, ask the user to run
  `gh auth refresh --scopes repo,workflow,read:org`; it opens a browser sign-in that only they can
  finish.
- Docker answers, and the API is 1.48 or higher. If it is lower or Docker is not running, stop.
- Docker has room for at least one slot: one slot needs 6 GB of memory and 2 CPUs in Docker's VM
  (on WSL2, in the WSL VM), or 12 GB and 2 CPUs on a bare Linux host. On a Mac, 8 GB with 4 CPUs
  gives 1 slot and 16 GB with 8 CPUs gives 3. Too little memory: tell the user to raise it in Docker
  Desktop under Settings → Resources.

`gh` and Docker are not installed by shuntman. If one is missing, tell the user and stop.

## 2. Mark the repository

The marker `.github/shuntman.json` on the default branch opts the repository in. It names the image
the jobs run in. Start with one the pool builds from the repository:

```json
{ "dockerfile": "ci/Dockerfile", "inputs": ["ci"] }
```

```dockerfile
# ci/Dockerfile
FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*
```

The image must have `bash`, glibc, a CA bundle and a user that is not root. Without a non-root
`USER` the job runs as `1001:1001`. It needs no runner and no `ENTRYPOINT`.

The job runs in this image, not in GitHub's runner image, so none of GitHub's preinstalled tools are
there. Read the repository's existing workflows and add to the Dockerfile what their steps call
(`git`, compilers, language runtimes, `make`, …). Do not plan on `sudo apt-get` in a step: the job is
not root. To tie one job to one architecture, use the `arch` input of its `route` step (step 3). The
marker's `"arch"` list is for the whole repository: a machine of an architecture it does not list
does not serve the repository at all.

Show the user both files, then, with their consent, commit and push them to the default branch.

Check:

```sh
gh api repos/OWNER/NAME/contents/.github/shuntman.json --jq .path
```

prints `.github/shuntman.json`.

## 3. Route the workflow

Work out the identity: the repository name lower-cased, every character outside `[a-z0-9-]` turned
into `-`, runs of `-` collapsed, and `-` trimmed from both ends. `alpha` stays `alpha`; `My_Repo.js`
becomes `my-repo-js`.

Get the commit of the latest release, and pin the action to that full 40-character SHA:

```sh
gh api "repos/shuntman/shuntman/commits/$(gh release view --repo shuntman/shuntman --json tagName --jq .tagName)" --jq .sha
```

Pick the hosted label, used when no machine is awake:
- `ubuntu-24.04-arm` for a Mac with Apple silicon or an arm64 Linux machine, if the account has arm
  runners;
- `ubuntu-24.04` for an amd64 Linux or WSL2 machine, or when the account has no arm runners.

A label that no runner serves leaves the jobs queued with no error, so if unsure, ask.

Add a `route` job, and point every job that should run on the machines at its output. In a new
workflow, `.github/workflows/ci.yml`:

```yaml
name: ci
on: push
jobs:
  route:
    runs-on: ubuntu-slim
    outputs:
      label: ${{ steps.route.outputs.label }}
    steps:
      - id: route
        uses: shuntman/shuntman/route@<40-hex sha>
        with:
          vars-json: ${{ toJSON(vars) }}
          identity: <identity>
          hosted-label: ubuntu-24.04-arm
          hosted-shards: 1
  test:
    needs: route
    runs-on: ${{ needs.route.outputs.label }}
    steps:
      - run: echo "runner $RUNNER_NAME on $(uname -m)"
```

In an existing workflow, add the `route` job as it is above, then on each job that moves: add
`route` to its `needs`, and set `runs-on: ${{ needs.route.outputs.label }}`. Leave alone the jobs that
need Docker, macOS or Windows (step 0).

What happens when no machine is awake is the `fallback` input of the `route` step. Ask the user which
one they want:
- `hosted` (the default): the jobs run on the hosted label;
- `wait`: the jobs keep the machines' label and start when one wakes up;
- `skip`: the `route` job sets its `skip` output to `true`; gate the jobs with
  `if: needs.route.outputs.skip != 'true'` and add `skip: ${{ steps.route.outputs.skip }}` to the
  `route` job's `outputs`.

A job that needs one architecture takes its label from a second step in the `route` job, with
`arch: arm64` or `arch: amd64`; it falls back to that step's own `hosted-label` when no machine of
that architecture is fresh. The form is in
<https://github.com/shuntman/shuntman/blob/main/docs/routing.md#tie-a-job-to-one-architecture>.
Sharded jobs and every input and output are in the same file.

Show the user the change, then, with their consent, commit and push it. The `route` job itself
always runs on a GitHub-hosted runner, so every run uses at least one hosted minute.

Check: the run is green, the `route` job ends with the notice
`no heartbeat found; running on <hosted label>`, and the other jobs ran on GitHub-hosted runners.
That is expected before the pool is installed. If the push is refused, the `gh` login lacks the
`workflow` scope (step 1).

## 4. Install the pool

Clone shuntman outside the user's repository and check out the latest release:

```sh
gh repo clone shuntman/shuntman && cd shuntman
git checkout "$(gh release view --json tagName --jq .tagName)"
./install.sh --dry-run
```

Show the user what the dry run says it will do. The installer verifies the release's build
provenance with `gh attestation` and checks `gh`, Docker and memory before it replaces anything.

- **macOS:** with the user's consent, run `./install.sh`. It installs a launchd agent for the user;
  no `sudo`.
- **Linux and WSL2:** the installer prints the commands it runs with `sudo`. Ask the user to run
  `./install.sh` in their own terminal, from the same folder. It installs the systemd unit
  `shuntman`.

Check: the output names the machine and its slots, the verified release, and ends with the pool
answering on `http://127.0.0.1:8737/healthz`. A first start that is not ready within a minute is
only reported, because it is still downloading the runner and building the image; that is fine, go
on. On Linux and WSL2 the
installer also prints the hosted label that matches the machine: if it differs from the one in step
3, fix the workflow.

If it fails, the installer says why. See <https://github.com/shuntman/shuntman/blob/main/docs/runbook.md#install>.

## 5. Check the pool and run a job

The binary is not on the `PATH`:
- macOS: `"$HOME/Library/Application Support/shuntman/bin/shuntman" status`
- Linux and WSL2: `~/.local/share/shuntman/bin/shuntman status`

Run it until the repository reads `healthy`. Right after the install it reads `unhealthy: starting`
while the runner is downloaded (about 190 MB) and the image is built; that can take several minutes.
Exit code 0 means the pool is up, 1 that it answers 503 (Docker down or the `gh` login lost), 3 that
nothing answers.

Then, within two minutes, `gh variable list --repo OWNER/NAME` shows `SHUNTMAN_HB_<MACHINE>`.

Push a commit, or re-run the workflow. Check: the `route` job prints no fallback notice, and a job
that moved names a `shuntman-…` runner in its "Set up job" step. With the test job from step 3 it
prints `runner shuntman-… on aarch64` on Apple silicon, or `on x86_64` on amd64.

Tell the user where the logs are: `~/Library/Logs/shuntman/shuntman.log` on macOS,
`journalctl -u shuntman` on Linux and WSL2.

## When something is wrong

| What you see | Where to look |
|---|---|
| `shuntman: not running (nothing answers …)`, exit 3 | macOS: [Health and logs](https://github.com/shuntman/shuntman/blob/main/docs/runbook.md#health-and-logs-1); Linux and WSL2: [Health and logs](https://github.com/shuntman/shuntman/blob/main/docs/runbook.md#health-and-logs) |
| The repository is missing from `status` | [A repository is not served](https://github.com/shuntman/shuntman/blob/main/docs/runbook.md#a-repository-is-not-served) |
| The repository stays `unhealthy` | the reason after the colon, then [Opting a project in or out](https://github.com/shuntman/shuntman/blob/main/docs/runbook.md#opting-a-project-in-or-out) |
| Jobs ran on the hosted label | the `route` job's annotation, then [CI went hosted](https://github.com/shuntman/shuntman/blob/main/docs/runbook.md#ci-went-hosted) |
| A job sits queued while the pool is free | [A job stays queued on a free pool](https://github.com/shuntman/shuntman/blob/main/docs/runbook.md#a-job-stays-queued-on-a-free-pool) |
| A WSL2 machine drops its jobs | [WSL2](https://github.com/shuntman/shuntman/blob/main/docs/runbook.md#wsl2): WSL stops an idle distro |

Another machine joins the same pool by repeating steps 1, 4 and 5 on it. The marker and the workflow
stay as they are. Two Macs whose names agree in their first 12 letters and digits collide; see
[Adding a machine](https://github.com/shuntman/shuntman/blob/main/docs/runbook.md#adding-a-machine).
