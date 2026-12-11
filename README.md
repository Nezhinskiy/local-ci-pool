<h1 align="center">
  <img src="docs/img/logo-light.svg#gh-light-mode-only" alt="shuntman" width="433">
  <img src="docs/img/logo-dark.svg#gh-dark-mode-only" alt="shuntman" width="433">
</h1>

<p align="center">
  <b>Self-hosted GitHub Actions runners for private repos, on the Macs and Linux machines you already own (Windows too, through WSL2).</b><br>
  When no machine for the job is awake, GitHub-hosted runners take it. No token in the repo, no SaaS in the middle, a throwaway container per job.<br>
  <sub>Local-first CI, after push: your real CI, not a pre-push check.</sub>
</p>

<p align="center">
  <a href="https://github.com/shuntman/shuntman/actions/workflows/ci.yml?query=branch%3Amain"><img alt="ci" src="https://github.com/shuntman/shuntman/actions/workflows/ci.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/shuntman/shuntman/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/shuntman/shuntman?labelColor=172420&color=E9B04D"></a>
  <a href="LICENSE"><img alt="License: MIT" src="https://img.shields.io/badge/license-MIT-E9B04D?labelColor=172420"></a>
  <a href="#requirements"><img alt="Runs on: macOS, Linux, Windows (WSL2)" src="https://img.shields.io/badge/runs%20on-macOS%20%C2%B7%20Linux%20%C2%B7%20Windows%20%28WSL2%29-E9B04D?labelColor=172420"></a>
  <a href="skills/shuntman/SKILL.md"><img alt="Coding agents: any, through the Agent Skills format" src="https://img.shields.io/badge/coding%20agents-any%20%28Agent%20Skills%29-E9B04D?labelColor=172420"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#requirements">Requirements</a> ·
  <a href="#what-does-not-work">What does not work</a> ·
  <a href="SECURITY.md">Security</a>
</p>

shuntman turns the Macs and Linux machines you already own into self-hosted GitHub Actions runners
for your private repositories, and sends jobs to GitHub-hosted runners when none of them is awake.
Windows PCs join through WSL2. The repositories are on a personal account; each job runs in a
throwaway Docker container, and no token is stored in the repository.

![A push fans out 13 jobs across the slots of a Mac, a Linux PC and a Windows PC through WSL2; at night the fallback setting sends jobs to GitHub-hosted runners, makes them wait, or lets the workflow skip them](docs/img/demo.gif)

Status: 1.x, one maintainer. Jobs have run on Apple silicon with Docker Desktop on macOS 27; on bare Ubuntu 24.04, x86_64 and arm64, with Docker Engine; and on Ubuntu 24.04 under WSL2 on an x86_64 Windows PC, with Docker Engine in the distro and with Docker Desktop's WSL backend. Other combinations are untested ([Requirements](#requirements)).

![Your machines (a Mac, a Linux PC, a Windows PC through WSL2) write heartbeats into repository variables; a GitHub-hosted route job reads them and sends the jobs to the machines' label, or applies the fallback (hosted by default, wait or skip) when no heartbeat is fresh](docs/img/routing-light.svg#gh-light-mode-only)
![Your machines (a Mac, a Linux PC, a Windows PC through WSL2) write heartbeats into repository variables; a GitHub-hosted route job reads them and sends the jobs to the machines' label, or applies the fallback (hosted by default, wait or skip) when no heartbeat is fresh](docs/img/routing-dark.svg#gh-dark-mode-only)

## Why run GitHub Actions on your own machines

- **Past the plan's included usage, hosted minutes cost money; a machine you already own does not.**
  A private repository's jobs draw on the account's included Actions usage and are then billed by
  the minute. Here the jobs run on your machines, and GitHub's runners take only the jobs that arrive
  while none of them is serving, plus the short `route` job of every run.
- **CI still runs when your machines sleep, with no secret.** Each machine writes a heartbeat into a
  repository variable, and a `route` job reads it to choose the machines' label or a hosted one. The
  usual selector, runner-fallback-action, chooses from the runners the REST API lists, with a token
  that can read the repository's runners
  ([Compared with](#compared-with-other-self-hosted-runner-tools)). For a scale-set pool like this
  one, that API lists no runner while the pool is idle, and a runner with no labels while one is up.
- **A job gets a throwaway container, not your machine.** A plain self-hosted runner runs jobs as your
  user, with your files and your Docker. Here each job runs in a fresh container that is removed
  when it ends, as a non-root user, with no Docker socket and no host folders.
  [SECURITY.md](SECURITY.md) lists what a job can still reach.

It is for a developer with private repositories on a personal account and a machine or two that are
on most of the day: a Mac, a Linux box or a Windows PC through WSL2. Whether it is faster depends
on your machine and your jobs ([FAQ](#is-it-faster-than-github-hosted-runners));
[bench/](bench/README.md) is a harness to measure your own jobs. Check
[What does not work](#what-does-not-work) before you install.

## Quick start at a glance

The [Quick Start](#quick-start) below has each step with what you should see. In short, on a Mac
that meets the [Requirements](#requirements):

```sh
gh auth login --scopes repo,workflow,read:org
# in a private repository you own: commit the marker and the route job (Quick Start steps 2 and 3)
gh repo clone shuntman/shuntman && cd shuntman
git checkout "$(gh release view --json tagName --jq .tagName)" && ./install.sh
"$HOME/Library/Application Support/shuntman/bin/shuntman" status   # Linux: ~/.local/share/shuntman/bin/shuntman status
```

## Requirements

| What | Needs | Check |
|---|---|---|
| Mac | macOS, awake and logged in (the pool is a per-user launchd agent). Tested on macOS 27 only (the runbook measured 27.0.1); no older release has been tried. Apple silicon is verified; an Intel build (`darwin_amd64`) is released but untested | `sw_vers -productVersion` |
| Linux | 64-bit, systemd as PID 1, and `sudo` for the installer (the pool runs as a systemd system unit with `User=` set to you). Verified on Ubuntu 24.04 (kernel 7.0, cgroup v2) on both x86_64 and arm64 with Docker Engine 29.10.2: the installer set up the service, which published its heartbeat and ran a real job in each architecture, in a container with the slot's memory, pids and CPU limits, and the uninstaller removed it. CI also runs the installer and the service's lifecycle on GitHub's `ubuntu-24.04` image with Docker Engine - Community 28.0.4. Other distributions are untested but not refused: the installer checks systemd, the CPU architecture and Docker, not the distribution. SELinux-enforcing ones may need [a label on the binary](docs/runbook.md#linux-and-wsl2) | `systemctl --version` |
| Windows | WSL2, an Ubuntu distro with `systemd=true` and either Docker Engine installed in it or Docker Desktop's WSL integration turned on for it. A real job ran on Ubuntu 24.04 under WSL2 (the PC's `wsl --version`: 3.0.5) with Docker Engine 29.10.1, and with Docker Desktop 4.102.0 (Engine 29.10.1, WSL2 kernel 6.18.58.1) and no Docker Engine in the distro | `wsl --version` |
| Docker | Engine 28 or newer, which is Engine API 1.48 (the runner is mounted as an image). On a Mac, Docker Desktop is the verified one; the pool finds OrbStack's and Colima's sockets, but no job has run on either. On Linux and WSL2, rootful Docker Engine with the memory, pids and CPU-quota cgroup controllers, or on WSL2 Docker Desktop's WSL integration in its place; rootless Docker is not supported. One [slot](#slots) needs 6 GB of memory and 2 CPUs in Docker's VM (WSL2: in the WSL VM), or 12 GB and 2 CPUs on a bare Linux host | `docker version --format '{{.Server.Version}} (API {{.Server.APIVersion}})'` |
| Docker class (optional) | macOS with [Lima](https://lima-vm.io), or Linux and WSL2 with `/dev/kvm`, Lima and QEMU. The class runs one throwaway VM per job ([docs/docker-class.md](docs/docker-class.md)); without these it is reported as not served here and the pool still runs its container jobs | `test -w /dev/kvm && command -v limactl && (command -v qemu-system-x86_64 || command -v qemu-system-aarch64)` |
| `gh` | 2.68 or newer (the installer verifies the release with `gh attestation verify --source-ref`, which 2.68 introduced), logged in as the account that owns the repositories. The pool's own calls need the `repo` scope; `workflow` lets the same login push the workflow of the Quick Start over HTTPS; `read:org` is part of every `gh` login | `gh auth status` |
| Repository | private, owned by your personal account, with a [marker](#the-marker) on its default branch. Public and organization-owned repositories are not served | `gh repo view OWNER/NAME --json visibility,owner` |
| Job image | `bash`, glibc, a CA bundle, and a user that is not root (see [the image](#2-mark-a-repository)). A bare `ubuntu:24.04` has no CA bundle | the pool's preflight |
| Disk and network | the first start downloads the actions/runner release (about 190 MB) and pulls or builds your image | |
| Only for [another runner's heartbeat](docs/routing.md#use-the-routing-with-another-runner) | a fine-grained personal access token limited to that one repository, with *Variables: read and write*. The pool itself needs no token of its own: it uses your `gh` login | |

## What does not work

- No Docker inside jobs: `services:`, a job `container:`, Docker container actions and
  `docker build` do not work, because a job container gets no Docker socket. A repository whose
  jobs need Docker opts them into the docker class instead, one throwaway VM per job
  ([docs/docker-class.md](docs/docker-class.md)).
- Linux jobs only, in each machine's architecture (arm64 on Apple silicon, usually amd64 on Linux
  and WSL2). In a repository served by both, a job runs on either, unless the marker lists one `arch`
  or the job's `route` step names one.
- The docker class runs on macOS, and on Linux and WSL2 hosts with `/dev/kvm` (plus Lima and
  QEMU; macOS uses Lima's `vz`). A Linux or WSL2 host without `/dev/kvm` reports the class as not
  served here.
- Private repositories of a personal account only. A public repository is refused.
- The job runs in your marker image, not in GitHub's runner image, so the tools GitHub preinstalls
  are not there unless your image has them.
- A job runs as a non-root user outside group root (the image's own non-root `USER`, otherwise
  `1001:1001`) under a memory limit and a CPU cap at its share of the Docker VM (at least 4 GiB, and
  never more than the machine holds beside its own system) and a 4096-process limit. Install what the job needs in
  the image, not with `sudo apt-get` in a step.
- Jobs cannot reach each other's ports: every job container of the pool joins one bridge network
  with traffic between containers turned off.
- A Mac must be awake and logged in. A WSL2 distro must be running, and WSL stops an idle one; a
  stopped or shut-down distro cuts a drain to 10 to 30 seconds, and its running jobs are lost
  ([runbook](docs/runbook.md#wsl2)).
- In `auto` mode, `route` sends jobs to the hosted label only when no machine has a fresh heartbeat.
  It does not overflow while the fresh machines are busy: their jobs queue for a free slot.
- The `route` job itself runs on a GitHub-hosted runner. When GitHub blocks the account's hosted jobs
  (the included usage used up, with a budget set to stop usage or no valid payment method), `route`
  does not start and nothing is routed. Whether self-hosted jobs run during such a block is untested.

## Quick Start

Five steps. Each says what you should see and where to look when you do not. The steps take a few
minutes of your own time; the first start of the pool then downloads the runner and builds the image
in the background, which takes longer. `gh` and Docker are not installed by this project:
`brew install gh` installs `gh`, and Docker Desktop comes from docker.com.

### 1. Check the tools

```sh
gh auth login --scopes repo,workflow,read:org
gh auth status
docker version --format '{{.Server.Version}} (API {{.Server.APIVersion}})'
```

Already logged in? Skip the first line, or add the missing scope with
`gh auth refresh --scopes workflow`.

You should see, from `gh auth status`, a `Logged in to github.com account …` line whose token scopes
include `repo`; and from `docker`, a line such as `29.9.2 (API 1.56)` (yours differs), where the API
is 1.48 or higher. Set Docker's memory and CPUs in Docker Desktop under Settings → Resources: a Mac runs one
job per [slot](#slots), and 8 GB with 4 CPUs gives 1 slot, 16 GB with 8 CPUs gives 3.

If it fails: the installer in step 4 names the same checks and says what to change; see
[Install](docs/runbook.md#install).

### 2. Mark a repository

Opt a private repository that your account owns in by committing [the marker](#the-marker),
`.github/shuntman.json`, to its default branch. (For a trial, create one with `gh repo create alpha
--private --clone --add-readme`, and `cd` into it.) The job runs in the image the marker names, not in GitHub's runner image. To start, let
the pool build a minimal one from the repository itself:

```json
{ "dockerfile": "ci/Dockerfile", "inputs": ["ci"] }
```

```dockerfile
# ci/Dockerfile
FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*
```

The pool needs three things from any job image, and this one has them:

- `bash`: the pool's entrypoint is a bash script.
- glibc and a CA bundle, at `/etc/ssl/certs/ca-certificates.crt` or `/etc/pki/tls/certs/ca-bundle.crt`
  and not empty: without one the runner retries its TLS handshake forever, so the preflight refuses
  the image (`shuntman: image has no CA bundle`). A bare `ubuntu:24.04` fails that way.
- A user that is not root. Without a non-root `USER` in the Dockerfile the job runs as `1001:1001`.

The pool mounts the runner at `/opt/shuntman` and starts its own entrypoint there, so the image needs
no runner and no `ENTRYPOINT`. The image has no toolchain and no `git`; add what your jobs need to
the Dockerfile, and pin `FROM` by digest once it works. The marker can also name a prebuilt image
pinned by digest ([below](#the-marker)).

Write the two files, then commit and push them to the default branch. `OWNER/NAME` below and in the
later steps is your repository as `gh repo view --json nameWithOwner --jq .nameWithOwner` prints it:

```sh
git add .github/shuntman.json ci/Dockerfile
git commit -m "Opt in to shuntman"
git push
gh api repos/OWNER/NAME/contents/.github/shuntman.json --jq .path
```

You should see the file on the default branch:

```
.github/shuntman.json
```

If it fails: the marker is read when the pool starts and then on every discovery pass, within 10
minutes. A repository that never shows up in step 5 is explained in
[A repository is not served](docs/runbook.md#a-repository-is-not-served), and the image's
failures in [Opting a project in or out](docs/runbook.md#opting-a-project-in-or-out).

### 3. Route a workflow

Put this in `.github/workflows/ci.yml` of the same repository, with `identity` set to the repository
name reduced to `[a-z0-9-]` ([how](#the-marker)), and `<40-hex sha>` replaced by the commit of the
latest release:

```sh
gh api "repos/shuntman/shuntman/commits/$(gh release view --repo shuntman/shuntman --json tagName --jq .tagName)" --jq .sha
```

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
          identity: alpha
          hosted-label: ubuntu-24.04-arm
          hosted-shards: 1
  test:
    needs: route
    runs-on: ${{ needs.route.outputs.label }}
    steps:
      - run: echo "runner $RUNNER_NAME on $(uname -m)"
```

Until the pool is up, `route` falls back to the hosted label, so committing this first is safe: the
run goes green on a hosted runner. The `route` job itself always runs on a hosted runner, and
GitHub bills each hosted job by the started minute, so every run costs at least one hosted minute.
`ubuntu-slim`, a single-CPU container runner with bash and jq (all `route.sh` needs), is the
cheapest label that runs it: $0.002 a minute for a private repository, as of December 2026.
Where your account has no arm runners, or the pool runs on an Intel Mac or an amd64 Linux or WSL2
machine, use `hosted-label: ubuntu-24.04` instead (the Linux installer prints the label that
matches); with a label no runner serves, the `test` job waits in the queue without an error (see
[Routing](#routing-and-fallback-to-github-hosted-runners)).

You should see, after a push, a green run whose `route` job ends with the notice
`no heartbeat found; running on ubuntu-24.04-arm` and whose `test` job ran on a GitHub-hosted
runner.

If it fails: the push of a workflow file over HTTPS needs the `workflow` scope (step 1); a typo in
the SHA or the inputs fails the `route` job in the "Set up job" step; and a `test` job that stays
queued means the hosted label is one your account does not have (see above).

### 4. Install the pool

The installer downloads the latest release, verifies its build provenance with `gh attestation`, and
starts a launchd agent. `./install.sh --dry-run` shows what it would do first.

```sh
gh repo clone shuntman/shuntman && cd shuntman
git checkout "$(gh release view --json tagName --jq .tagName)"
./install.sh
```

You should see, among its lines, the verified release, your machine and its slots as the new pool
finds them, and the pool answering (the version is the latest release; the machine name is your
`LocalHostName`, lower-cased and cut to its letters and digits, at most 12):

```
downloading v1.0.0 for darwin_arm64
verifying the build provenance of …
release: v1.0.0 7c4a8d0
machine: examplemacbo (3 slots; heartbeat variable SHUNTMAN_HB_EXAMPLEMACBO)
…
the pool v1.0.0 answers on http://127.0.0.1:8737/healthz
```

If it fails, it says why, and the checks run before it replaces anything: `gh is not logged in`,
`Docker Engine API … is older than 1.48`, `the attestation … did not verify; nothing was
installed`, or the new pool's own start-up check, such as too little Docker memory for one slot. See [Install](docs/runbook.md#install). A pool that is not
ready within a minute is only reported: the first start downloads the runner and builds its image.
The installed binary is not on your `PATH`, and the pool does not run in your shell; it logs to
`~/Library/Logs/shuntman/shuntman.log`.

On Linux and WSL2 the same commands install the pool as the systemd unit `shuntman`. The
installer prints the commands it runs with `sudo` before the first one, and `--dry-run` lists them.
The binary is `~/.local/share/shuntman/bin/shuntman`, and the logs are in the journal
(`journalctl -u shuntman`). A first start that is still building the runner image after
about a minute ends with `the pool … runs and is still getting ready`. The [runbook](docs/runbook.md#linux-and-wsl2) has the
rest, WSL2's lifetime settings included.

### 5. Check the pool and run a job

```sh
"$HOME/Library/Application Support/shuntman/bin/shuntman" status
```

While the runner and your image are being fetched or built, the project is not healthy yet:

```
pool v1.0.0 (7c4a8d0) on examplemacbo: docker ok, login ok, 3 slots, 0 in use
  alice/alpha  unhealthy: starting
```

Run it again until the project reads `healthy`:

```
pool v1.0.0 (7c4a8d0) on examplemacbo: docker ok, login ok, 3 slots, 0 in use
  alice/alpha  healthy
  alice/beta   healthy
```

`alice/beta` stands for any other repository you opted in. A healthy project gets its heartbeat
within two minutes: `gh variable list --repo OWNER/NAME`
shows `SHUNTMAN_HB_<MACHINE>` (here `SHUNTMAN_HB_EXAMPLEMACBO`). Then push a commit and open the
run's `test` job. The "Set up job" step names the runner, and the step prints it too: it reads
`runner shuntman-… on aarch64` when a Mac ran the job.

`shuntman status` exits 0 when the pool is up (whatever its projects' health), 1 when it answers 503
(Docker down or `gh` login lost), and 3 when nothing answers; with `--json` it prints the
`/healthz` body as it is.

If it fails:

- `shuntman: not running (nothing answers …)`, exit 3: the agent is not loaded. Run
  `launchctl print gui/$(id -u)/io.github.shuntman` and read `shuntman.log`; see
  [Health and logs](docs/runbook.md#health-and-logs-1).
- Your repository is missing from the list: [A repository is not served](docs/runbook.md#a-repository-is-not-served).
- The project stays `unhealthy`: the reason after the colon names the failure (an image that did
  not pull or build, a failed preflight, …); see [Opting a project in or out](docs/runbook.md#opting-a-project-in-or-out).
- The `test` job ran on the hosted label: the `route` job's annotation says why, and
  [What happens when no machine is awake](#what-happens-when-no-machine-is-awake) and
  [CI went hosted](docs/runbook.md#ci-went-hosted) walk through it.
- The job sits queued: [A job stays queued on a free pool](docs/runbook.md#a-job-stays-queued-on-a-free-pool).

To remove everything the installer placed, run `./install.sh --uninstall` (see
[Uninstall](docs/runbook.md#uninstall)).

## How it works: slots, heartbeats and labels

1. A repository opts in by committing a marker, `.github/shuntman.json`, on its default branch.
2. A `shuntman` program on each machine registers one scale set per served repository and starts one
   ephemeral runner container per job, up to the machine's slot limit.
3. Each machine publishes a heartbeat as a repository variable. A hosted `route` job reads the
   heartbeats and decides whether the expensive jobs run on your machines or on a hosted runner.

### The marker

The marker takes one of two forms. With a prebuilt image, pinned by digest:

```json
{ "image": "ghcr.io/example/ci-image:1.0@sha256:0000000000000000000000000000000000000000000000000000000000000000" }
```

Or built from the repository itself, where `inputs` lists the repository paths that make up the
build context (and so define the image tag):

```json
{ "dockerfile": "ci/Dockerfile", "inputs": ["ci", "requirements.txt"] }
```

A marker can keep the repository on some architectures with `"arch"`, a list of `arm64` and
`amd64`, each once. A machine of an architecture it does not list leaves the repository alone: no
image, no runners, no heartbeat. Without it, every machine serves the repository.

```json
{ "dockerfile": "ci/Dockerfile", "inputs": ["ci"], "arch": ["arm64"] }
```

The repository's identity is its name reduced to `[a-z0-9-]`: lower-cased, every other character
turned into `-`, runs of `-` collapsed and the ends trimmed. `alpha` stays `alpha`, and `My_Repo.js`
becomes `my-repo-js`. Pass it to `route` as `identity`.

### Slots

A machine runs at most `slots` jobs at once:

```
slots = min(floor((round(MemTotal / 2^30) - 2) / 4), floor(NCPU / 2), 8)
```

`MemTotal` and `NCPU` come from `docker info`. The memory term rounds to the nearest GiB because the
Docker Desktop VM reports slightly less than its slider value. On WSL2 the same formula applies to
the WSL VM, which `memory=` and `processors=` in `%UserProfile%\.wslconfig` size, and which your
other distros share. On bare Linux `docker info` is the whole host, so 8 GiB stay with it:

```
slots = min(floor((round(MemTotal / 2^30) - 8) / 4), floor(NCPU / 2), 8)
```

The pool refuses to start when `slots` is below 1. A [cap on jobs](#configuration-optional) can lower it.


## Routing and fallback to GitHub-hosted runners

Every machine of a repository carries the label `<identity>-local` (for the identity `alpha`:
`alpha-local`) and the label of its architecture, `<identity>-local-<arch>`. The `route` action emits
`<identity>-local` when at least one machine has a fresh heartbeat, and the hosted label you pass
otherwise; with `arch` it counts only the machines of that architecture. The workflow of
[step 3](#3-route-a-workflow) is the minimal form; [docs/routing.md](docs/routing.md) has the sharded
form, `arch`, every input and output, and the heartbeat format. `shuntman status --machines` shows every
machine of the pool ([runbook](docs/runbook.md#the-fleet)).

With several machines, the marker can order them: `"machines": ["ALPHA", "BETA"]` lists heartbeat machine
names (1 to 12 of `A-Z` and `0-9`, each once), and a machine it does not list comes after the listed ones,
by name. Each machine reads the repository's variables every 30 seconds and takes none of its jobs while a
machine of its own architecture earlier in the order has a fresh heartbeat with a free slot, so jobs go to
the first machine with room and spill over to the next. `machines` orders the machines of one
architecture: a machine of the other one never holds a machine back. A Mac that goes to sleep keeps a
fresh heartbeat for up to 5 minutes, so the machines after it may wait about 6 minutes before they take
its jobs. Without `machines` every fresh machine takes jobs as it can, and the docker class is never held
back.

### What happens when no machine is awake

When `route` falls back in `auto` mode, it says so in the run, as an annotation on the `route` job.
The jobs still run, on the hosted label. With the workflow of step 3, the three cases read:

```
::notice title=shuntman::no heartbeat found; running on ubuntu-24.04-arm
::warning title=shuntman::no fresh heartbeat (the newest, SHUNTMAN_HB_EXAMPLEMACBO, is 1d 18h old); running on ubuntu-24.04-arm
::warning title=shuntman::no fresh heartbeat (the newest, SHUNTMAN_HB_EXAMPLEMACBO, is in the future); running on ubuntu-24.04-arm
```

- The notice: the repository has no heartbeat variable at all. No machine has ever published one, or
  they were deleted.
- The first warning: the newest heartbeat is too old. It names the machine and its age; here it
  went quiet 42 hours ago. Start with `shuntman status` on that machine, and see
  [CI went hosted](docs/runbook.md#ci-went-hosted).
- The second warning: the newest heartbeat is more than 30 seconds ahead of the runner's clock; fix
  that machine's clock.

`mode: hosted` forces the hosted label and prints no annotation. The `fallback` input changes what
`auto` does when no machine is fresh: `wait` keeps the local label, so the jobs wait for one, and `skip`
sets the output `skip` to `true` for the workflow to skip the jobs; each prints a notice instead of the
lines above ([docs/routing.md](docs/routing.md)).

### Use the routing with another runner

The `route` action does not care what serves the local label. A runner that is not this pool passes
its own label as `local-label` and publishes the heartbeat with [`route/heartbeat.sh`](route/heartbeat.sh);
[docs/routing.md](docs/routing.md#use-the-routing-with-another-runner) has the setup and the token it
needs.


## Security model

The pool serves private repositories that you own and trust; it is not a sandbox for untrusted code.
It holds your `gh` login and never passes the token to a job. A job gets a throwaway container as a
non-root user, with no host folders and no Docker socket, but it can still reach your LAN, the
internet and some host services, and fill Docker's disk. A public repository is refused, and release
binaries carry build provenance that the installer verifies. [SECURITY.md](SECURITY.md) has the
threat model, each residual risk and how to report a vulnerability.

## Compared with other self-hosted runner tools

What the neighbouring projects document, read on 2026-10-28 (ARC and RunsOn on 2026-11-02).
`unverified` means the project's documentation did not settle it; `none documented` means the
pages we read describe no built-in fallback to GitHub-hosted runners.

| Project | Host | Ephemeral | Hosted fallback | Secret needed for fallback | Personal accounts |
|---|---|---|---|---|---|
| shuntman | macOS, Linux, WSL2; Docker Engine 28+ | yes, a container per job | built in (`route`, heartbeat variables) | none | yes (only) |
| [deckhand](https://github.com/roark-dev/deckhand) | macOS or Linux; Colima, OrbStack, Docker Desktop | yes, a container per job (optional warm runners) | none | n/a | yes (repository scale sets; reuses the `gh` login) |
| [runscaler](https://github.com/ysya/runscaler) | Linux or macOS | yes (container or Tart macOS VM) | none | n/a | repository or organization |
| [gharp](https://github.com/muhac/actions-runner-pool) | any Docker host; needs a public HTTPS URL | yes (webhook-driven containers) | none | n/a | yes |
| [omniaura/mac-runner](https://github.com/omniaura/mac-runner) | macOS 13+ | no (persistent native runners) | via runner-fallback-action | fine-grained PAT, *Administration: Read-only* | repository or organization |
| [Tartelet](https://github.com/framna-dk/tartelet) | macOS (Tart VMs) | unverified | unverified | unverified | unverified |
| [runner-fallback-action](https://github.com/mikehardy/runner-fallback-action) | a selector, not a runner: lists the registered self-hosted runners through the REST API | n/a | yes, from the registered runners the REST API lists | PAT, *Administration: Read* (repository) or organization admin | yes |
| [ARC](https://github.com/actions/actions-runner-controller) (runner scale sets) | Kubernetes; runner pods scale to 0 | yes, as documented ("can be ephemeral") | none documented | n/a | unverified: the docs name repository, organization and enterprise levels |
| [RunsOn](https://runs-on.com/docs/) | your own AWS account; a fresh EC2 runner per job | yes | none documented | n/a | unverified: the Flex setup mentions a personal account but its steps are about an organization; Fleet is organization or enterprise |
| [rhobuild/runpool](https://github.com/rhobuild/runpool) | Linux, rootful Docker Engine 28 | yes (a capsule per job with an inner dockerd) | unverified | unverified | unverified |


## Configuration (optional)

The pool needs no configuration. One optional setting caps the jobs it runs at once on the machine,
container jobs and [docker-class](docs/docker-class.md) VMs together, below what the slots allow,
for example to leave room for local builds; another lets more than one docker-class VM run at once:

```toml
[jobs]
max = 4      # a whole number, 1 or more

[docker]
vms = 2      # docker-class VMs at once, 1 to 4; 1 without it
```

The file is `~/.config/shuntman/config.toml` (`$XDG_CONFIG_HOME/shuntman/config.toml` for a pool
started where that is set; [the details](docs/runbook.md#limiting-concurrent-jobs)). Without the
file, or without `max`, the slots alone decide. With it, at most `min(slots, max)` container jobs run, and container jobs and the
docker VMs together never exceed `max`. Each docker VM keeps its own 4 CPUs and 6 GiB of the Mac. The pool reads the file again every 30 seconds, so an edit
takes effect without a restart; a lowered cap stops no running job. `shuntman status` shows the cap
(`at most 4 jobs`), and `/healthz` as `"jobs":{"max":4}`. A file the pool cannot use is ignored,
the last valid cap staying in force, and reported (`config invalid`); the runbook has
[the details](docs/runbook.md#limiting-concurrent-jobs). Nothing writes the file for you.

[coreslot](https://github.com/core-slot/coreslot) is a separate, optional memory guard for macOS
(Linux experimental); the pool runs without it, and finds it on any OS. The pool has run with it on
macOS only. Where coreslot is installed
([runbook](docs/runbook.md#coreslot)), each job's runner takes its job at once and
parks before the first step until coreslot admits its memory; `shuntman status` shows the parked runners
(`coreslot: parked 1, held 0`). That needs a coreslot whose `coreslot run` accepts `--age`; with an
older one the pool runs as it does without coreslot, and `shuntman status` says so under each class:
`coreslot: off, jobs run without the memory budget: the installed coreslot is too old for the budget (coreslot-too-old)`.
coreslot 0.19.0 and later also report `mem.admits_mib`, which caps the free slots the heartbeat
reports; without it the heartbeat reports the pool's own free slots.
Without coreslot the jobs run at once.


## Status

The latest release is the one `install.sh` installs, and `shuntman version` prints it; the
[releases page](https://github.com/shuntman/shuntman/releases) lists them, each with notes on
what changed. A release has `darwin_arm64`, `darwin_amd64`, `linux_amd64` and `linux_arm64`
archives, their checksums and build provenance. Jobs have run on `darwin_arm64` with Docker Desktop
on macOS 27, on `linux_amd64` and `linux_arm64` on bare Ubuntu 24.04 with Docker Engine, and on
`linux_amd64` under WSL2, with Docker Engine and with Docker Desktop's WSL backend; CI runs
`linux_amd64` as a service on `ubuntu-24.04`; `darwin_amd64` is untested
([Requirements](#requirements)).

Supported upstream: `actions/scaleset v0.5.0`, pinned exactly.

## FAQ

### How do I run GitHub Actions on my own Mac?

Install shuntman on a Mac with Apple silicon and Docker Desktop, add a marker file and a `route`
job to your private repository, and the Mac takes the repository's jobs as a self-hosted runner.
Each job runs in a fresh container that is removed when it ends. The [Quick Start](#quick-start)
has the five steps.

### Can I use a Linux PC or a Windows PC as a GitHub Actions runner?

Yes. Ubuntu 24.04 with systemd is supported on x86_64 and arm64, with rootful Docker Engine.
A Windows PC on x86_64 works through WSL2: Ubuntu 24.04 with systemd, and either Docker Engine in
the distro or Docker Desktop's WSL integration. The jobs themselves are Linux jobs, in the
machine's architecture.

### Are self-hosted runners safe for private repositories?

shuntman serves only private repositories of your personal account and refuses public ones. Each
job runs in a throwaway container, as a non-root user, with no Docker socket and no host folders,
and the pool never passes your `gh` token to a job. It is not a sandbox for untrusted code: a job
can still reach your LAN and some host services. [SECURITY.md](SECURITY.md) lists exactly what.

### What happens when my machine is asleep or offline?

Every machine writes a heartbeat into a repository variable. A heartbeat older than five minutes
counts as stale. When no machine for the job has a fresh one, the `route` job applies your
`fallback` setting:
- `hosted` (the default): the jobs go to GitHub-hosted runners, and the run says why;
- `wait`: the jobs keep your machines' label and start when one wakes up;
- `skip`: `route` sets its `skip` output to `true`, and the jobs skip when the workflow gates
  them on it with `if:` ([docs/routing.md](docs/routing.md)).

### Does it need a token or secret in my repository?

No. The pool uses the `gh` login on your machine, and the `route` job reads the heartbeats from
repository variables, so the fallback needs no secret. A token is needed only to feed a heartbeat
from another runner ([docs/routing.md](docs/routing.md)).

### Can jobs run in parallel across several machines?

Yes. Each machine runs as many jobs at once as it has slots, sized from its memory and CPUs, and
every machine of a repository carries the same `<identity>-local` label, so the jobs of a run can
start on several machines at once. Jobs that find no free slot queue; while a machine is awake they
are not sent to GitHub-hosted runners. A job accepted by one machine waits there for its slot
rather than moving to another, which matters once several repositories share the machines
([runbook](docs/runbook.md#adding-a-machine)).

### Can I pin a job to arm64 or amd64?

Yes. Take the job's label from a `route` step with `arch: arm64` or `arch: amd64`. It emits
`<identity>-local-arm64` or `<identity>-local-amd64` while a machine of that architecture is
fresh, and that step's own `hosted-label` when none is
([docs/routing.md](docs/routing.md#tie-a-job-to-one-architecture)). The marker's `arch` list is
different: it keeps the whole repository off machines of the other architecture.

### Can my jobs use Docker (services, container jobs, docker build)?

Not inside a regular job: a job container gets no Docker socket, so `services:`, a job
`container:`, Docker container actions and `docker build` do not work. On macOS, or on Linux and WSL2
with `/dev/kvm`, a repository can opt such jobs into the docker class, one throwaway VM per job
([docs/docker-class.md](docs/docker-class.md)).

### Does it work with organization repositories?

No. It serves private repositories owned by a personal account.

### Will it save GitHub Actions minutes?

Jobs that run on your machines use none of the hosted minutes. While a machine is awake, the hosted
cost of a run is fixed: the only hosted job among those you moved is `route`, one short job on
`ubuntu-slim` in the Quick Start, however many jobs the run has and however long they take. Jobs go
to hosted runners when no machine is awake and the fallback is `hosted`. If GitHub blocks the
account's hosted jobs, `route` cannot start, so nothing is routed. Whether self-hosted jobs run
during such a block has not been tested.

### Can a coding agent set it up for me?

Yes, any coding agent that loads the Agent Skills format.
[skills/shuntman/SKILL.md](skills/shuntman/SKILL.md) is one Markdown file that walks an agent
through the Quick Start: it checks that the repository and the machine fit, writes the marker and
the `route` job, and asks before it commits, pushes or runs the installer. On Linux and WSL2 you
run the installer yourself, since it needs `sudo`.

### Is it faster than GitHub-hosted runners?

It can be, depending on your machine and your jobs.

- A job's CPU cap is its share of Docker's CPUs, and never fewer than 2, since a machine has at most
  one slot per 2 CPUs. Fewer slots, or a lower `[jobs] max`, give each job more, up to 1 CPU per
  2 GiB of its memory. GitHub's standard Linux runner for a private repository has 2 CPUs and 8 GB
  (as of December 2026). On a 16 GiB Mac whose Docker VM has 12 GiB and 4 CPUs, 2 slots give each
  job 2 CPUs and 4 GiB; `max = 1` gives one job 4 CPUs and 8 GiB.
- The cap is a limit, not a reservation: your own work on the machine shares those cores.
- Every run starts with the `route` job on a hosted runner, and the other jobs wait for it.
- Jobs that find no free slot queue. They do not move to hosted runners while a machine is awake.
- The tools in your image are there when the job starts, with nothing to install per run.
- A job on your machine uses no Actions minutes, so a suite can be split into more parallel jobs;
  the `shards` output gives up to 4.

[bench/](bench/README.md) is a harness to time your own jobs on both.

## Documentation

- [docs/runbook.md](docs/runbook.md): install, upgrade, uninstall, health and logs, and what to do
  when CI went hosted, a repository is not served or a job stays queued.
- [docs/routing.md](docs/routing.md): the `route` action's inputs and outputs, the sharded form, the
  heartbeat format, and the routing with another runner.
- [docs/docker-class.md](docs/docker-class.md): jobs that need Docker, one throwaway VM per job.
- [skills/shuntman/SKILL.md](skills/shuntman/SKILL.md): the Quick Start as an Agent Skill, for a
  coding agent that sets the pool up with you.
- [SECURITY.md](SECURITY.md): the threat model, what a job can still reach, and how to report a
  vulnerability.
- [bench/README.md](bench/README.md): a harness to time your own jobs on a Mac and on hosted runners.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for the tests, the checks CI runs and the rules that keep this
public repository free of private names. Open tasks are labelled
[`help wanted`](https://github.com/shuntman/shuntman/issues?q=is%3Aissue+is%3Aopen+label%3A%22help+wanted%22).
You may use coding assistants: say in the pull request which parts a tool wrote, and be ready to
explain every changed line ([the rule](CONTRIBUTING.md#ai-assisted-contributions)). Report a vulnerability as [SECURITY.md](SECURITY.md#reporting)
describes. The code that adapts `actions/scaleset` is credited in [third_party/NOTICE](third_party/NOTICE).

## License

[MIT](LICENSE).
