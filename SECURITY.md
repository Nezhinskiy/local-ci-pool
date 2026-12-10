# Security

## Threat model

The pool serves **private repositories that you own and trust**. Everything that runs in a job
container is code from those repositories. It is not a sandbox for untrusted code:

- Do not point it at a repository that accepts workflow runs from forks or from people you do not
  trust. Public repositories are refused. A served repository that turns public can still get a
  runner for at most one minute: before each runner starts, the pool needs GitHub's answer that the
  repository is private, and it caches that answer for one minute. While the project has jobs
  assigned, the pool also asks again at its listener's next call (about every 50 seconds) once
  the answer is a minute old. The age is read by wall clock, so a sleep of the Mac does not keep an
  old answer fresh. When the answer is "not private", it refuses the runner, stops and removes the
  project's job containers at once, busy ones and those a previous pool process left included, and
  deletes the scale set, retrying for up to three minutes while GitHub still counts a removed job.
  A failed check, or an answer that names no visibility, refuses the runner too; it is never read
  as private.
- Repository owner, pool operator and the account behind the GitHub login are the same person.

## Blast radius

- The pool process uses your `gh` login at run time. A compromised pool process holds that
  login's rights over every repository the account owns. The token is read from `gh auth token`,
  never written to disk, never logged and never passed to a container. The `git` calls that fetch a
  project's image inputs get it in their environment, never in an argument or a git config file.
  On a Linux host without a keyring, `gh` itself keeps the token in `~/.config/gh/hosts.yml` (mode
  0600), the file the installer's check expects the service to read.
- On Linux the pool's user is in group `docker`, and group `docker` is root on the host: a process
  that can use the rootful socket can become root. Jobs never get the socket, but the pool process,
  and anything that runs as its user, can. On a Mac the socket leads into Docker Desktop's VM.
- Jobs never see that token. A job sees the `GITHUB_TOKEN` its workflow grants it. By default, keep
  jobs that need `contents: write` on hosted runners, so that no token that can move a default branch
  reaches the Mac. A repository may opt such jobs onto the pool all the same, as its owner's decision:
  the token is scoped to its job and expires with it, it lives only in that job's throwaway container,
  and the Mac already holds the owner's own `gh` login, which can do more. Record the decision in the
  repository that makes it.
- A job container mounts only the runner image mount, read-only: no host volumes and no Docker socket.
  It runs with `--init`, a memory limit of at least 4 GiB (its share of Docker's memory: the VM on
  macOS and under WSL2, the host on Linux) and a limit of 4096 processes and threads, and is removed
  after its job. It is capped at its share of Docker's CPUs (the CPUs divided by the cap
  on jobs, or by the slots; the runbook's "Limiting concurrent jobs"). With no Docker socket,
  nothing inside a job can use Docker (`services:`, a job `container:`, Docker container actions,
  `docker build`); see [What does not work](README.md#what-does-not-work). On Linux the pool refuses
  to start when `docker info` reports that Docker cannot apply the memory, pids or CPU-quota
  limits: a precondition for these limits, not a control against a job.
- A job runs as a non-root user, outside group root. The image's `USER` is kept unless it is root,
  and root is refused in every spelling: `root`, any number Docker reads as 0 (`0`, `00`, `+0`,
  `0000:0`), and a passwd name with uid 0, which the preflight catches by reading the effective uid
  from the kernel. Such an image runs as `1001:1001` instead. A group of root (`1000:0`, a passwd
  entry whose primary group is 0, or a member of group root in `/etc/group`, which Docker adds as a
  supplementary group) becomes group 1001 with the same user; with a group given, Docker adds no
  supplementary groups. The preflight empties
  `BASH_ENV` and `ENV`, so an image's start-up file cannot print a uid line before the entrypoint's.
  The check still guards against an image that is root by mistake, not one built to be: the uid is
  reported from inside the image, so such an image can fake it (with its own `bash`, say), and a
  setuid program in the image, such as a passwordless `sudo`, lets a job step become root inside
  its container anyway. The pool does not set `no-new-privileges`, which would stop that, because
  it would also break every image whose jobs rely on `sudo`. Keep such programs out of the images
  you serve.
- Job containers join one bridge network per pool instance, shared by every project the instance
  serves: `shuntman-<instance>`, where the instance is `main` for the installed pool and
  `probe-<owner>` for a probe.
  It is not one network per project. Traffic between the containers on it is off
  (`com.docker.network.bridge.enable_icc=false`), so a job cannot reach a port that another job
  opened, of its own repository or another, and cannot reach containers on Docker's default bridge
  either. The rule is the host's netfilter rules, which the root daemon installs; a job without
  `CAP_NET_ADMIN` on the host changes none of them. On Linux it relies on the kernel's
  `br_netfilter`, which rootful Docker loads. The network takes the default bridge's MTU, where
  Docker puts a daemon-wide `mtu`. A job can still reach the internet, your LAN, and services on the
  host (see the residual below).
- Release binaries are built by this repository's CI and carry build provenance. `install.sh`
  verifies each archive against `shuntman/shuntman`, whose release workflow signs it; verify one
  by hand with `gh attestation verify --repo shuntman/shuntman` before you run it.

## The routing and the heartbeat variables

The `route` action decides from repository variables, `SHUNTMAN_HB_<MACHINE>`, and anyone with write
access to the repository can set a variable. That person can already edit the workflows, so running
code gives them nothing they lack. What the variable gives them is routing:

- Availability. A fresh heartbeat sends jobs to the local label. If no runner serves that label, for
  example because the heartbeat was forged, the jobs sit queued (GitHub keeps a queued job up to 24
  hours) instead of falling back to the hosted label.
- With the `local-label` input, a different target. A heartbeat routes jobs to whatever self-hosted
  runner serves that label, which may be another machine than the one you meant.

`route/heartbeat.sh` writes a heartbeat for runners that are not this pool. Run it with a
fine-grained personal access token limited to that one repository, with *Variables: read and
write*, passed as `GH_TOKEN`, and not with the ambient `gh` login, which is usually a broad
`repo`-scoped token on a machine where the script runs unattended. Keep the file that holds the token
private (`chmod 600`). `heartbeat.sh` refuses a public repository (exit 2), as the pool does, because a
pull request from a fork would run on your machine. The check is the repository's visibility, not
its owner, so a private repository owned by an organization is served.

## Residual risk: host services are reachable from jobs

What a job on the pool's network reaches of its host depends on the setup:

- **macOS with Docker Desktop.** `ExtraHosts` points the two host names `host.docker.internal` and
  `gateway.docker.internal` at the container's own loopback, so those names do not lead to the Mac.
  It does not close the Docker Desktop host gateway address itself (`192.168.65.254` on current
  releases): a job that connects to that address reaches every port bound to `127.0.0.1` on the
  Mac. That includes the pool's own `/healthz`, which answers a forged loopback `Host` header, and
  any other development service you run on loopback.
- **Linux with rootful Docker Engine.** Services bound to `127.0.0.1` are out of reach: the kernel
  drops packets for 127/8 that arrive on the bridge while its `route_localnet` is 0, its default
  under Docker's default `userland-proxy=true`. Only root changes that (`userland-proxy=false` in
  `/etc/docker/daemon.json` sets it to 1, and then loopback services are in reach). Services bound
  to `0.0.0.0` or `::`, the host's LAN address and the bridge gateway are in reach: Docker does not
  filter a container's traffic to its own host. These are your real machine's services, not a VM's.
  On a cloud VM a job also reaches the provider's metadata service (169.254.169.254), which can
  hand out the instance's credentials. CI measures this on `ubuntu-24.04` with Docker Engine -
  Community 28.0.4: the bridge's `route_localnet` is 0, and a host listener on `0.0.0.0` answers a
  job through the gateway.
- **WSL2 with Docker Engine in the distro (the default NAT networking).** The same rules as Linux:
  measured on Ubuntu 24.04 under WSL2 (the PC's `wsl --version` read 3.0.5) with Docker Engine
  29.10.1, `route_localnet` is 0 and
  `enable_icc` is false, and a connection between two containers on the pool's network timed out.
  Under NAT every distro on the PC shares one network namespace. So the pool is one per PC, not one
  per distro; the pool distro's dockerd writes its iptables rules into the namespace the other
  distros use; and a job reaches services that any distro binds to `0.0.0.0`, not only the pool
  distro's. Windows services bound to `0.0.0.0` are in reach through the WSL gateway, subject to the
  Windows and Hyper-V firewalls. With WSL's mirrored networking, assume that a job reaches the
  Windows services on the host's addresses; how it treats loopback differs across WSL and Docker
  versions. Mirrored mode is untested.
- **Docker Desktop's WSL backend.** Measured with Docker Desktop 4.102.0 (Engine 29.10.1) on WSL2
  kernel 6.18.58.1, its WSL integration turned on for an Ubuntu 24.04 distro with no Docker Engine
  of its own: `host.docker.internal` resolves to `192.168.65.254` in a plain container, and from a
  container on the pool's network that address reached the pool's own `/healthz`, bound to
  `127.0.0.1` in the WSL distro, and an SSH server on Windows on port 22. Whether Windows services
  bound only to loopback are reachable was not measured. The pool's bridge lives in Docker
  Desktop's VM, not in the distro's network namespace, and its `route_localnet` is 1, where Docker
  Engine's is 0. `enable_icc` is false, and a connection between two containers on the pool's
  network timed out. As on the Mac, the pool's `ExtraHosts` (see `internal/runner/container.go`)
  points the two host names at the container's own loopback, but does not close the address.

Mitigation is owner discipline: run on the host only the network services you would let your own
repositories' jobs use, and give the ones that matter their own authentication. On a cloud VM, close
the metadata service to containers (on AWS, IMDSv2 with a hop limit of 1). Real egress filtering
would need root inside the job container or a host firewall, and is out of scope for this pool.

What a job reads from `/healthz` is the redacted body: the pool's state, the repositories it serves,
whether each is healthy, and a fixed class for why one is not (`setup`, `image`, `preflight`, …). The
reasons themselves can quote another project's build or preflight output, so they, the image
references and the names of stuck jobs go only to a request that carries the pool's health token.
The pool writes a new random token at each start to `health-<port>.token` (mode 0600) in
`~/Library/Application Support/shuntman` on macOS and `~/.local/share/shuntman` on Linux,
which `shuntman status` reads and no job can. On Linux, and under WSL2 with NAT networking, with rootful
Docker Engine a job cannot reach `/healthz` at all. The redaction remains for the setups where it
can: a Mac, Docker Desktop's WSL backend, and, untested, WSL2's mirrored networking.

`/healthz` also shows a top-level `jobs` object: the cap on jobs from the settings file (`max`) and,
while that file is invalid, the error class `config`. It never names the file's path or the error's
text.

A docker-class job ([docs/docker-class.md](docs/docker-class.md)) is root inside its own throwaway
Lima VM, which holds no other runner, no pool credentials and no host mounts. It reaches the same: Lima's user-mode gateway `192.168.5.2` (`host.lima.internal`) leads to the Mac's
loopback. Measured with Lima 2.3.0 (`vz`, `--plain`): from the VM, a listener bound to `127.0.0.1`
on the Mac, one bound to `0.0.0.0`, and a Docker Desktop port published on `127.0.0.1` all
answered. The other direction is closed: in plain mode a port opened inside the VM is not forwarded
to the Mac. A firewall inside the VM would not count, since the job is root there. Lima itself
forwards a port on the Mac's loopback to the VM's SSH (how the pool runs the runner), so a local
process holding Lima's key could open a shell in a job VM. With `[docker] vms` above 1, a job VM can
reach another VM's SSH forward on the Mac's loopback the same way; it is key-authenticated, and no VM
holds Lima's key. No guest port is forwarded.

## Residual risk: no disk cap

A job can fill the Docker VM's disk by writing to its container's filesystem. Concurrent jobs of
every project, the pool's image builds and Docker itself then fail until the job ends and its
container is removed. There is no per-container cap on Docker Desktop: with its containerd image
store, `--storage-opt size=` is accepted and ignored (measured on Docker Desktop with Engine 29.9: a
300 MB write passed a 100 MB cap). Size the VM disk under Docker Desktop > Settings > Resources with
room for the largest job, and `docker system df` shows what takes it. On Linux, Docker's data root
is usually on the host's root filesystem, so a job that fills it fills the host, not a VM disk. Put
`/var/lib/docker` on a filesystem of its own where that matters.

## Residual risk: the JIT configuration on the same UID

The just-in-time runner configuration reaches the runner as a command-line argument, and the runner
decodes it into credential files (`.runner`, `.credentials` and the key file) under its runner root,
`/tmp/runner`, which is writable by the job's user. A job step running as that same user can read
the argv of the runner process and those files. The configuration is single-use and the runner is
ephemeral, which bounds the impact: it cannot be replayed once the job ends.

## Reporting

Report a vulnerability through GitHub private vulnerability reporting on this repository (the
Security tab, "Report a vulnerability"). Do not open a public issue for a security report.
