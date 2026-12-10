package machine

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

const oneGiB = int64(1) << 30

func TestSlots(t *testing.T) {
	cases := []struct {
		name string
		mem  int64
		cpus int
		want int
	}{
		{"10 GiB, 10 CPUs", 10 * oneGiB, 10, 2},
		{"18 GiB, 10 CPUs", 18 * oneGiB, 10, 4},
		{"18 GiB, 4 CPUs", 18 * oneGiB, 4, 2},
		{"5 GiB, 10 CPUs", 5 * oneGiB, 10, 0},
		{"64 GiB, 32 CPUs", 64 * oneGiB, 32, 8},
		// Docker Desktop's VM reports MemTotal below its slider, so the memory
		// term rounds to the nearest GiB instead of flooring.
		{"9.7 GiB, 10 CPUs", 10414000000, 10, 2},
		{"7.75 GiB (8 GB slider), 10 CPUs", 8319504384, 10, 1},
		{"just under 6 GiB rounds to 6", 6*oneGiB - 1, 10, 1},
		{"5.4 GiB rounds down to 5", 5*oneGiB + oneGiB*4/10, 10, 0},
		{"memory is the limit, not CPUs", 10 * oneGiB, 64, 2},
		{"CPUs are the limit, not memory", 64 * oneGiB, 4, 2},
		{"one CPU is no slot", 64 * oneGiB, 1, 0},
		{"zero memory", 0, 10, 0},
		{"negative memory", -oneGiB, 10, 0},
		{"negative CPUs", 64 * oneGiB, -2, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Slots(Darwin, tc.mem, tc.cpus); got != tc.want {
				t.Fatalf("Slots(%d, %d) = %d, want %d", tc.mem, tc.cpus, got, tc.want)
			}
		})
	}
}

// Bare Linux keeps the host reserve (8 GiB) out of the slots; WSL's VM is a
// slice like Docker Desktop's and keeps the VM reserve (2 GiB). Every row is
// in whole GiB but one, which rounds. Mutation: the VM reserve on Linux turns
// the Linux rows red; the host reserve on WSL turns the WSL rows red.
func TestSlotsByHost(t *testing.T) {
	cases := []struct {
		host Host
		gib  float64
		cpus int
		want int
	}{
		{Linux, 31, 12, 5},
		{Linux, 16, 8, 2},
		{Linux, 15.6, 4, 2},
		{Linux, 64, 32, 8},
		{Linux, 11, 8, 0},
		{Linux, 12, 8, 1},
		{WSL, 31, 12, 6},
		{WSL, 8, 4, 1},
		{WSL, 7, 4, 1},
		{WSL, 5, 4, 0},
	}
	for _, tc := range cases {
		if got := Slots(tc.host, int64(tc.gib*float64(oneGiB)), tc.cpus); got != tc.want {
			t.Errorf("Slots(%v, %v GiB, %d) = %d, want %d", tc.host, tc.gib, tc.cpus, got, tc.want)
		}
	}
}

func TestName(t *testing.T) {
	good := map[string]string{
		"Example-MacBook": "examplemacbo",
		"examplemac":      "examplemac",
		"Example Mac 2":   "examplemac2",
		"A":               "a",
		"abcdefghijkl":    "abcdefghijkl",
		"abcdefghijklm":   "abcdefghijkl",
		"  mac\n":         "mac",
	}
	for in, want := range good {
		got, err := Name(in)
		if err != nil || got != want {
			t.Errorf("Name(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"!!!", "", "---", "\n"} {
		if got, err := Name(in); !errors.Is(err, ErrHostName) {
			t.Errorf("Name(%q) = %q, want an error", in, got)
		}
	}
}

func TestOwner(t *testing.T) {
	sum := sha256.Sum256([]byte("00000000-0000-0000-0000-000000000001"))
	want := "examplemac-" + hex.EncodeToString(sum[:])[:8]
	if got := Owner("examplemac", "00000000-0000-0000-0000-000000000001"); got != want {
		t.Fatalf("Owner = %q, want %q", got, want)
	}
	if Owner("examplemac", "00000000-0000-0000-0000-000000000002") == want {
		t.Fatal("two UUIDs gave the same owner")
	}
	if !regexp.MustCompile(`^examplemac-[0-9a-f]{8}$`).MatchString(want) {
		t.Fatalf("owner shape: %q", want)
	}
}

func TestScaleSetNameTruncates(t *testing.T) {
	const limit = 20
	got := ScaleSetName("alpha-very-long-identity", "examplemac", limit)
	if len(got) > limit {
		t.Fatalf("%q is %d characters, limit %d", got, len(got), limit)
	}
	if !regexp.MustCompile(`-[0-9a-f]{6}$`).MatchString(got) {
		t.Fatalf("%q does not end with a 6-hex suffix", got)
	}
	if again := ScaleSetName("alpha-very-long-identity", "examplemac", limit); again != got {
		t.Fatalf("not stable: %q then %q", got, again)
	}
	sum := sha256.Sum256([]byte("alpha-very-long-identity-examplemac"))
	if !strings.HasSuffix(got, hex.EncodeToString(sum[:])[:6]) {
		t.Fatalf("%q: the suffix is not the hash of the full name", got)
	}
	// Distinct full names that share a truncated prefix stay distinct.
	other := ScaleSetName("alpha-very-long-identity", "examplemad", limit)
	if other == got {
		t.Fatalf("different machines collapsed to %q", got)
	}
}

func TestScaleSetNameWithinLimitIsUntouched(t *testing.T) {
	if got := ScaleSetName("alpha", "examplemac", 64); got != "alpha-examplemac" {
		t.Fatalf("got %q", got)
	}
	exact := ScaleSetName("alpha", "examplemac", len("alpha-examplemac"))
	if exact != "alpha-examplemac" {
		t.Fatalf("a name of exactly the limit was changed: %q", exact)
	}
}

func TestScaleSetNameNeverEndsWithDoubleDash(t *testing.T) {
	// The cut falls right after a "-": the prefix must not leave "--".
	// Characters 0..12 of the full name end with "-", where the cut falls.
	got := ScaleSetName("aaaaaaaaaaaa-bbbbbbbbbbbb", "examplemac", 20)
	if strings.Contains(got, "--") || len(got) > 20 {
		t.Fatalf("%q", got)
	}
	for _, limit := range []int{1, 3, 6, 7, 8} {
		got := ScaleSetName("alpha-very-long-identity", "examplemac", limit)
		if len(got) > limit {
			t.Errorf("limit %d: %q is too long", limit, got)
		}
	}
}

func TestDetectComposesTheMachine(t *testing.T) {
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "scutil":
			if strings.Join(args, " ") != "--get LocalHostName" {
				t.Errorf("scutil args = %v", args)
			}
			return []byte("Example-MacBook\n"), nil
		case "ioreg":
			if strings.Join(args, " ") != "-rd1 -c IOPlatformExpertDevice" {
				t.Errorf("ioreg args = %v", args)
			}
			return []byte(`+-o Root  <class IORegistryEntry>
  +-o Example-MacBook  <class IOPlatformExpertDevice>
    {
      "IOPlatformSerialNumber" = "EXAMPLE0001"
      "IOPlatformUUID" = "00000000-0000-0000-0000-00000000ABCD"
    }
`), nil
		}
		t.Errorf("unexpected command %s", name)
		return nil, errors.New("unexpected")
	}
	info := func(context.Context) (Fingerprint, error) {
		return Fingerprint{ID: "docker-id", Mem: 18 * oneGiB, CPUs: 10}, nil
	}
	m, err := detect(context.Background(), Darwin, sys{run: run}, info)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "examplemacbo" || m.Slots != 4 || m.FP != (Fingerprint{ID: "docker-id", Mem: 18 * oneGiB, CPUs: 10}) {
		t.Fatalf("machine = %+v", m)
	}
	if m.Owner != Owner("examplemacbo", "00000000-0000-0000-0000-00000000ABCD") {
		t.Fatalf("owner = %q", m.Owner)
	}
}

func TestDetectReportsEachFailure(t *testing.T) {
	okInfo := func(context.Context) (Fingerprint, error) { return Fingerprint{Mem: 18 * oneGiB, CPUs: 10}, nil }
	runWith := func(host, ioreg string, hostErr, ioErr error) func(context.Context, string, ...string) ([]byte, error) {
		return func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name == "scutil" {
				return []byte(host), hostErr
			}
			return []byte(ioreg), ioErr
		}
	}
	uuid := `"IOPlatformUUID" = "00000000-0000-0000-0000-00000000ABCD"`
	cases := map[string]struct {
		run  func(context.Context, string, ...string) ([]byte, error)
		info func(context.Context) (Fingerprint, error)
		want string
	}{
		"scutil fails":   {runWith("", uuid, errors.New("x"), nil), okInfo, "LocalHostName"},
		"bad host name":  {runWith("!!!", uuid, nil, nil), okInfo, "host name"},
		"ioreg fails":    {runWith("mac", "", nil, errors.New("x")), okInfo, "IOPlatformUUID"},
		"no uuid":        {runWith("mac", "nothing here", nil, nil), okInfo, "IOPlatformUUID"},
		"docker failure": {runWith("mac", uuid, nil, nil), func(context.Context) (Fingerprint, error) { return Fingerprint{}, errors.New("daemon down") }, "daemon down"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := detect(context.Background(), Darwin, sys{run: tc.run}, tc.info)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestDetectLeavesZeroSlotsToTheCaller(t *testing.T) {
	run := func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "scutil" {
			return []byte("mac"), nil
		}
		return []byte(`"IOPlatformUUID" = "00000000-0000-0000-0000-00000000ABCD"`), nil
	}
	m, err := detect(context.Background(), Darwin, sys{run: run}, func(context.Context) (Fingerprint, error) {
		return Fingerprint{Mem: 4 * oneGiB, CPUs: 8}, nil
	})
	if err != nil || m.Slots != 0 {
		t.Fatalf("machine = %+v, %v; the supervisor refuses 0 slots, not Detect", m, err)
	}
}

func TestRunnerArch(t *testing.T) {
	good := map[string]string{"aarch64": "arm64", "arm64": "arm64", "x86_64": "x64", "amd64": "x64", "AARCH64": "arm64"}
	for in, want := range good {
		got, err := RunnerArch(in)
		if err != nil || got != want {
			t.Errorf("RunnerArch(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "armv7l", "s390x", "riscv64", "x64"} {
		if got, err := RunnerArch(in); err == nil {
			t.Errorf("RunnerArch(%q) = %q, want an error", in, got)
		}
	}
}

func TestLabelArch(t *testing.T) {
	for in, want := range map[string]string{"arm64": "arm64", "x64": "amd64"} {
		if got, err := LabelArch(in); err != nil || got != want {
			t.Errorf("LabelArch(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"riscv64", "", "amd64", "X64", "ARM64"} {
		if got, err := LabelArch(in); err == nil {
			t.Errorf("LabelArch(%q) = %q, want an error", in, got)
		}
	}
}

func TestValidArch(t *testing.T) {
	for in, want := range map[string]bool{
		"arm64": true, "amd64": true,
		"arm64 ": false, "ARM64": false, "X64": false, "x64": false, "": false, "arm64\n": false,
	} {
		if got := ValidArch(in); got != want {
			t.Errorf("ValidArch(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestLocalName(t *testing.T) {
	run := func(host string, err error) runFunc {
		return func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "scutil" || strings.Join(args, " ") != "--get LocalHostName" {
				t.Errorf("unexpected command %s %v", name, args)
			}
			return []byte(host), err
		}
	}
	got, err := localName(context.Background(), Darwin, sys{run: run("Example-MacBook\n", nil)})
	if err != nil || got != "examplemacbo" {
		t.Fatalf("localName = %q, %v", got, err)
	}
	if _, err := localName(context.Background(), Darwin, sys{run: run("", errors.New("x"))}); err == nil || !strings.Contains(err.Error(), "LocalHostName") {
		t.Fatalf("scutil failure = %v", err)
	}
	if _, err := localName(context.Background(), Darwin, sys{run: run("!!!\n", nil)}); !errors.Is(err, ErrHostName) {
		t.Fatalf("bad host name = %v, want ErrHostName", err)
	}
}

func TestParseMemsize(t *testing.T) {
	if n, err := parseMemsize("51539607552\n"); err != nil || n != 51539607552 {
		t.Fatalf("parseMemsize = %d, %v", n, err)
	}
	for _, bad := range []string{"", "0", "-1", "48G"} {
		if _, err := parseMemsize(bad); err == nil {
			t.Fatalf("parseMemsize(%q) accepted", bad)
		}
	}
}

// files is a readFile seam over a fixed set of paths; any other path is
// missing.
func files(m map[string]string) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		s, ok := m[path]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return []byte(s), nil
	}
}

func noRun(t *testing.T) runFunc {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Errorf("off macOS nothing is run, got %s %v", name, args)
		return nil, errors.New("unexpected")
	}
}

// Off macOS the name is the host name's first DNS label, reduced as on a Mac.
// Mutation: dropping the cut at the first dot turns "ci-box.lan" into
// "ciboxlan".
func TestLocalNameOnLinux(t *testing.T) {
	good := map[string]string{
		"ci-box.lan":              "cibox",
		"Example-Host-0123456789": "examplehost0",
		"localhost":               "localhost",
		"examplehost\n":           "examplehost",
	}
	for in, want := range good {
		host := func() (string, error) { return in, nil }
		got, err := localName(context.Background(), Linux, sys{run: noRun(t), hostname: host})
		if err != nil || got != want {
			t.Errorf("localName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := func() (string, error) { return "---", nil }
	if _, err := localName(context.Background(), WSL, sys{run: noRun(t), hostname: bad}); !errors.Is(err, ErrHostName) {
		t.Fatalf("--- = %v, want ErrHostName", err)
	}
	failing := func() (string, error) { return "", errors.New("uname failed") }
	if _, err := localName(context.Background(), Linux, sys{run: noRun(t), hostname: failing}); err == nil || !strings.Contains(err.Error(), "uname failed") {
		t.Fatalf("hostname failure = %v", err)
	}
}

// The Linux owner is an HMAC of /etc/machine-id under the pool's own key,
// never the id or its plain hash (machine-id(5)). Mutation: hashing the id
// with plain sha256 makes it equal the plain hash.
func TestDetectOnLinux(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	s := sys{
		run:      noRun(t),
		hostname: func() (string, error) { return "ci-box.lan", nil },
		readFile: files(map[string]string{"/etc/machine-id": id + "\n"}),
	}
	info := func(context.Context) (Fingerprint, error) {
		return Fingerprint{ID: "d", Mem: 32 * oneGiB, CPUs: 16}, nil
	}
	m, err := detect(context.Background(), Linux, s, info)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, ownerKey)
	mac.Write([]byte(id))
	// 32 GiB and 16 CPUs give 6 slots on Linux, 7 on a Mac.
	if want := "cibox-" + hex.EncodeToString(mac.Sum(nil))[:8]; m.Name != "cibox" || m.Owner != want || m.Slots != 6 {
		t.Fatalf("machine = %+v, want owner %q", m, want)
	}
	if m.Owner == Owner("cibox", id) || strings.Contains(m.Owner, id[:8]) {
		t.Fatalf("owner %q is the plain id or its plain hash", m.Owner)
	}
	for name, content := range map[string]*string{"missing": nil, "empty": new(string)} {
		t.Run(name, func(t *testing.T) {
			m := map[string]string{}
			if content != nil {
				m["/etc/machine-id"] = "\n"
			}
			s := s
			s.readFile = files(m)
			if _, err := detect(context.Background(), Linux, s, info); err == nil || !strings.Contains(err.Error(), "/etc/machine-id") {
				t.Fatalf("want an error naming /etc/machine-id, got %v", err)
			}
		})
	}
}

// WSL is told from Linux by the kernel release; macOS reads no file.
// Mutation: comparing case-sensitively misses "Microsoft" in older kernels'
// releases; dropping the check makes the WSL row Linux.
func TestHostOf(t *testing.T) {
	cases := []struct {
		goos, release string
		want          Host
	}{
		{"linux", "6.18.58.1-microsoft-standard-WSL2\n", WSL},
		{"linux", "4.4.0-19041-Microsoft\n", WSL},
		{"linux", "6.8.0-49-generic\n", Linux},
	}
	for _, tc := range cases {
		got, err := hostOf(tc.goos, files(map[string]string{"/proc/sys/kernel/osrelease": tc.release}))
		if err != nil || got != tc.want {
			t.Errorf("hostOf(%q, %q) = %v, %v; want %v", tc.goos, tc.release, got, err, tc.want)
		}
	}
	if got, err := hostOf("darwin", files(nil)); err != nil || got != Darwin {
		t.Fatalf("darwin = %v, %v", got, err)
	}
	if _, err := hostOf("linux", files(nil)); err == nil {
		t.Fatal("an unreadable kernel release was accepted")
	}
}

// A job's memory share reads the host's memory on a Mac and on bare Linux, and
// none on WSL, whose memory outside the VM is Windows'. Mutation: returning
// the meminfo reader for WSL makes its row non-nil.
func TestHostMemory(t *testing.T) {
	meminfo := "MemTotal:       32768000 kB\nMemFree:         1000 kB\n"
	read := hostMemory(Linux, files(map[string]string{"/proc/meminfo": meminfo}))
	if read == nil {
		t.Fatal("bare Linux reads no host memory")
	}
	if n, err := read(); err != nil || n != 32768000*1024 {
		t.Fatalf("MemTotal = %d, %v", n, err)
	}
	if hostMemory(WSL, files(nil)) != nil {
		t.Fatal("WSL reads the VM's own memory as the host's")
	}
	if hostMemory(Darwin, files(nil)) == nil {
		t.Fatal("macOS reads no host memory")
	}
	for _, bad := range []string{"", "MemFree: 1 kB\n", "MemTotal: lots kB\n", "MemTotal: 0 kB\n", "MemTotal: 12 MB\n"} {
		read := hostMemory(Linux, files(map[string]string{"/proc/meminfo": bad}))
		if _, err := read(); err == nil {
			t.Errorf("meminfo %q accepted", bad)
		}
	}
	if _, err := hostMemory(Linux, files(nil))(); err == nil {
		t.Fatal("a missing /proc/meminfo was accepted")
	}
}
