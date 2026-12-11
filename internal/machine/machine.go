// Package machine derives what the pool needs to know about the machine it
// runs on: a short name, a session owner that tells a restart from a second
// machine of the same name, and how many runner slots Docker can carry.
package machine

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// Host is the kind of machine the pool runs on. The zero value is macOS.
type Host int

const (
	// Darwin is a Mac: Docker runs in Docker Desktop's VM, which the owner sized.
	Darwin Host = iota
	// Linux is a Linux host: Docker shares the host's own memory.
	Linux
	// WSL is a WSL2 distro: Docker runs in the WSL VM, a slice of the Windows
	// PC sized in .wslconfig, as Docker Desktop's VM is on a Mac.
	WSL
)

// HostOf is the host for goos (runtime.GOOS). Off macOS it reads the kernel
// release, which names Microsoft under WSL.
func HostOf(goos string) (Host, error) {
	return hostOf(goos, os.ReadFile)
}

func hostOf(goos string, readFile func(string) ([]byte, error)) (Host, error) {
	if goos == "darwin" {
		return Darwin, nil
	}
	b, err := readFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return Linux, fmt.Errorf("telling WSL from Linux: %w", err)
	}
	if strings.Contains(strings.ToLower(string(b)), "microsoft") {
		return WSL, nil
	}
	return Linux, nil
}

const (
	maxNameLen = 12
	gib        = int64(1) << 30
	maxSlots   = 8
)

// ErrHostName is wrapped when the host name cannot give a machine name; it is a
// configuration error that waiting does not fix.
var ErrHostName = errors.New("the host name has no letters or digits")

// Fingerprint identifies the Docker VM. The pool compares it with its start
// value on every watchdog ping and exits when it changes.
type Fingerprint struct {
	ID   string
	Mem  int64 // bytes
	CPUs int
}

// Machine is this machine as the pool sees it.
type Machine struct {
	Name  string
	Owner string
	Slots int
	FP    Fingerprint
}

// Name turns the host name into the machine name: lower case, [a-z0-9] only,
// at most 12 characters, and not empty.
func Name(localHostName string) (string, error) {
	var b strings.Builder
	for _, r := range strings.ToLower(localHostName) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			if b.Len() == maxNameLen {
				break
			}
		}
	}
	if b.Len() == 0 {
		return "", fmt.Errorf("%w: %q", ErrHostName, localHostName)
	}
	return b.String(), nil
}

// Owner is the scale-set session owner: the name plus the first 8 hex of
// sha256(platformUUID). It is computed at run time and never committed.
func Owner(name, platformUUID string) string {
	sum := sha256.Sum256([]byte(platformUUID))
	return name + "-" + hex.EncodeToString(sum[:])[:8]
}

// What the slots leave out, in GiB: in a VM Docker runs in (Docker Desktop's,
// WSL's), room for Docker itself; on a Linux host, room for the host. A job's
// memory share keeps the same two (supervisor.JobMemory).
const (
	VMReserveGiB   = 2
	HostReserveGiB = 8
)

// Slots is the number of runners Docker can carry:
//
//	min(floor((round(mem GiB) - reserve) / 4), floor(cpus / 2), 8)
//
// and never below 0, with HostReserveGiB on a Linux host and VMReserveGiB
// elsewhere. The memory term rounds to the nearest GiB because Docker
// Desktop's VM reports MemTotal slightly below its slider (7.75 GiB at an
// 8 GB slider), and flooring would take a slot away for no reason.
func Slots(host Host, memBytes int64, cpus int) int {
	reserve := int64(VMReserveGiB)
	if host == Linux {
		reserve = HostReserveGiB
	}
	rounded := (memBytes + gib/2) / gib
	return int(max(min((rounded-reserve)/4, int64(cpus/2), maxSlots), 0))
}

// TooSmall is how the pool refuses Docker's fp on host when it carries no
// slot.
func TooSmall(host Host, fp Fingerprint) string {
	need := "one slot needs 6 GB of memory and 2 CPUs"
	if host == Linux {
		need = "on Linux one slot needs 12 GB of memory and 2 CPUs, since 8 GB stays with the host"
	}
	return fmt.Sprintf("Docker gives the pool %.1f GB of memory and %d CPUs, too little for one runner slot: %s",
		float64(fp.Mem)/(1<<30), fp.CPUs, need)
}

// HostNameFix is what to do on host about a host name that gives no machine
// name (ErrHostName).
func HostNameFix(host Host) string {
	if host == Darwin {
		return "set a LocalHostName with letters or digits"
	}
	return "set a host name with letters or digits (hostnamectl set-hostname, or [network] hostname in /etc/wsl.conf)"
}

// ScaleSetName is "<identity>-<machine>". A name longer than limit, at least
// 8, is cut and gets "-" plus the first 6 hex of sha256 of the full name, so
// two long names with a common prefix stay distinct and the result is stable.
func ScaleSetName(identity, machine string, limit int) string {
	full := identity + "-" + machine
	if len(full) <= limit {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	hash := hex.EncodeToString(sum[:])[:6]
	prefix := strings.TrimRight(full[:limit-len(hash)-1], "-")
	if prefix == "" {
		return hash
	}
	return prefix + "-" + hash
}

// RunnerArch maps Docker's Architecture to the actions/runner asset token.
func RunnerArch(dockerArch string) (string, error) {
	switch strings.ToLower(dockerArch) {
	case "aarch64", "arm64":
		return "arm64", nil
	case "x86_64", "amd64":
		return "x64", nil
	}
	return "", fmt.Errorf("unsupported Docker architecture %q", dockerArch)
}

// LabelArch maps the actions/runner asset token (RunnerArch) to the
// architecture token of the labels and the heartbeat: arm64, or amd64 for x64.
// The token comes from Docker's own report of the machine, never from a
// repository, so a machine registers only its own architecture's label.
func LabelArch(runnerArch string) (string, error) {
	switch runnerArch {
	case "arm64":
		return "arm64", nil
	case "x64":
		return "amd64", nil
	}
	return "", fmt.Errorf("unsupported runner architecture %q", runnerArch)
}

// ValidArch reports whether s is exactly an architecture token: arm64 or
// amd64.
func ValidArch(s string) bool { return s == "arm64" || s == "amd64" }

type runFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// sys is what the machine is read through: commands on a Mac, files and the
// host name elsewhere.
type sys struct {
	run      runFunc
	readFile func(string) ([]byte, error)
	hostname func() (string, error)
}

var realSys = sys{run: execRun, readFile: os.ReadFile, hostname: os.Hostname}

func execRun(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

var platformUUID = regexp.MustCompile(`"IOPlatformUUID"\s*=\s*"([0-9A-Fa-f-]{8,64})"`)

// Detect reads the host name and the machine's id (on a Mac scutil and
// ioreg's platform UUID, elsewhere the kernel's host name and /etc/machine-id),
// asks info for Docker, and derives the machine. A machine with fewer than one
// slot is returned as it is: refusing to start is the caller's decision.
func Detect(ctx context.Context, host Host, info func(ctx context.Context) (Fingerprint, error)) (Machine, error) {
	return detect(ctx, host, realSys, info)
}

// LocalName is the machine name alone, from the host name. A command that
// needs no Docker, such as removing this machine's heartbeat variable, uses it.
func LocalName(ctx context.Context) (string, error) {
	host := Linux // WSL names itself as Linux does
	if runtime.GOOS == "darwin" {
		host = Darwin
	}
	return localName(ctx, host, realSys)
}

// localName reads LocalHostName on a Mac; elsewhere the kernel's host name,
// cut to its first DNS label.
func localName(ctx context.Context, host Host, sys sys) (string, error) {
	var raw string
	if host == Darwin {
		out, err := sys.run(ctx, "scutil", "--get", "LocalHostName")
		if err != nil {
			return "", fmt.Errorf("reading LocalHostName: %w", err)
		}
		raw = strings.TrimSpace(string(out))
	} else {
		h, err := sys.hostname()
		if err != nil {
			return "", fmt.Errorf("reading the host name: %w", err)
		}
		raw, _, _ = strings.Cut(strings.TrimSpace(h), ".")
	}
	name, err := Name(raw)
	if err != nil {
		return "", fmt.Errorf("deriving the machine name: %w; the host name must contain a letter or a digit", err)
	}
	return name, nil
}

func detect(ctx context.Context, host Host, sys sys, info func(ctx context.Context) (Fingerprint, error)) (Machine, error) {
	name, err := localName(ctx, host, sys)
	if err != nil {
		return Machine{}, err
	}
	owner, err := ownerOf(ctx, host, sys, name)
	if err != nil {
		return Machine{}, err
	}
	fp, err := info(ctx)
	if err != nil {
		return Machine{}, fmt.Errorf("reading Docker: %w", err)
	}
	return Machine{
		Name:  name,
		Owner: owner,
		Slots: Slots(host, fp.Mem, fp.CPUs),
		FP:    fp,
	}, nil
}

// ownerKey keys the hash of /etc/machine-id: machine-id(5) asks that the id
// is never used as it is, but hashed with a fixed, application-specific key.
var ownerKey = []byte("shuntman session owner")

// ownerOf is the session owner: on a Mac from the platform UUID (Owner),
// elsewhere name plus the first 8 hex of HMAC-SHA256(ownerKey, machine id).
func ownerOf(ctx context.Context, host Host, sys sys, name string) (string, error) {
	if host == Darwin {
		out, err := sys.run(ctx, "ioreg", "-rd1", "-c", "IOPlatformExpertDevice")
		if err != nil {
			return "", fmt.Errorf("reading IOPlatformUUID: %w", err)
		}
		m := platformUUID.FindSubmatch(out)
		if m == nil {
			return "", errors.New("reading IOPlatformUUID: not found in the ioreg output")
		}
		return Owner(name, string(m[1])), nil
	}
	b, err := sys.readFile("/etc/machine-id")
	if err != nil {
		return "", fmt.Errorf("reading /etc/machine-id: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errors.New("reading /etc/machine-id: the file is empty")
	}
	mac := hmac.New(sha256.New, ownerKey)
	mac.Write([]byte(id))
	return name + "-" + hex.EncodeToString(mac.Sum(nil))[:8], nil
}

// HostMemory is how a job's memory share reads the host's memory
// (supervisor.Deps.HostMem): on a Mac sysctl hw.memsize, on a Linux host
// MemTotal of /proc/meminfo. On WSL it is nil: the memory outside the WSL VM
// is Windows', and the VM's own would put the host reserve inside the slice.
func HostMemory(host Host) func() (int64, error) {
	return hostMemory(host, os.ReadFile)
}

func hostMemory(host Host, readFile func(string) ([]byte, error)) func() (int64, error) {
	switch host {
	case Darwin:
		return darwinMemory
	case Linux:
		return func() (int64, error) {
			b, err := readFile("/proc/meminfo")
			if err != nil {
				return 0, err
			}
			return parseMeminfo(string(b))
		}
	}
	return nil
}

// parseMeminfo is MemTotal in bytes; /proc/meminfo counts it in kB (KiB).
func parseMeminfo(s string) (int64, error) {
	for line := range strings.Lines(s) {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == "MemTotal:" && f[2] == "kB" {
			if n, err := strconv.ParseInt(f[1], 10, 64); err == nil && n > 0 {
				return n << 10, nil
			}
		}
	}
	return 0, errors.New("/proc/meminfo: no MemTotal in kB")
}

func darwinMemory() (int64, error) {
	out, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return 0, fmt.Errorf("sysctl hw.memsize: %w", err)
	}
	return parseMemsize(string(out))
}

func parseMemsize(s string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("sysctl hw.memsize: not a positive byte count: %q", strings.TrimSpace(s))
	}
	return n, nil
}
