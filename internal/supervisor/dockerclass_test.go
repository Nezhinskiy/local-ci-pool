package supervisor

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/shuntman/shuntman/internal/admit"
	"github.com/shuntman/shuntman/internal/discovery"
	"github.com/shuntman/shuntman/internal/github"
	"github.com/shuntman/shuntman/internal/image"
	"github.com/shuntman/shuntman/internal/machine"
	"github.com/shuntman/shuntman/internal/runner"
	"github.com/shuntman/shuntman/internal/runnermount"
	"github.com/shuntman/shuntman/internal/vm"
)

const (
	alphaDockerSet = "alpha-docker-examplemac"
	betaDockerSet  = "beta-docker-examplemac"
)

func dockerMarker() string {
	return `{"image":"example.invalid/job@` + testDigest + `","docker":{"provision":"ci/vm/provision.sh","inputs":["ci/vm"]}}`
}

// ---- fake limactl ----

// fakeLima is limactl: it records every call, and a job clone's runner (its
// "shell ... entrypoint.sh") runs until finish or a delete of the clone ends
// it.
type fakeLima struct {
	mu       sync.Mutex
	calls    []string
	stdin    map[string]string     // the stdin of each call, by its arguments
	missing  bool                  // limactl is not installed
	fail     string                // a call whose arguments start with it fails
	failAlso string                // a second such prefix
	list     string                // instances listed besides those it made
	jobs     map[string]chan error // running job clones, by clone name
	made     map[string]bool       // instances made by create, clone and rename, not yet deleted
	version  string                // what --version prints; "" for 2.3.0
	hold     string                // the first call whose arguments start with it waits for release
	released chan struct{}         // closed to let the held call go on
	held     chan struct{}         // closed once the held call waits
}

// holdOnce makes the next call starting with prefix wait until the returned
// release is called, and returns a channel closed once that call waits.
func (f *fakeLima) holdOnce(prefix string) (held <-chan struct{}, release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hold, f.released, f.held = prefix, make(chan struct{}), make(chan struct{})
	ch := f.released
	return f.held, sync.OnceFunc(func() { close(ch) })
}

func newFakeLima() *fakeLima {
	return &fakeLima{stdin: map[string]string{}, jobs: map[string]chan error{}, made: map[string]bool{}}
}

func (f *fakeLima) Run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	in := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	joined := strings.Join(args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, joined)
	f.stdin[joined] = in
	if f.missing {
		f.mu.Unlock()
		return nil, &exec.Error{Name: "limactl", Err: exec.ErrNotFound}
	}
	if f.hold != "" && strings.HasPrefix(joined, f.hold) {
		f.hold = ""
		released := f.released
		close(f.held)
		f.mu.Unlock()
		select {
		case <-released:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		f.mu.Lock()
	}
	if (f.fail != "" && strings.HasPrefix(joined, f.fail)) || (f.failAlso != "" && strings.HasPrefix(joined, f.failAlso)) {
		f.mu.Unlock()
		return nil, errors.New("limactl failed")
	}
	switch {
	case args[0] == "--version":
		v := f.version
		f.mu.Unlock()
		if v == "" {
			v = "2.3.0"
		}
		return []byte("limactl version " + v + "\n"), nil
	case args[0] == "list":
		defer f.mu.Unlock()
		out := f.list
		for n := range f.made {
			out += `{"name":"` + n + `"}` + "\n"
		}
		return []byte(out), nil
	case strings.Contains(joined, "docker version"):
		f.mu.Unlock()
		return []byte("29.9.3\n"), nil
	case args[0] == "create" || args[0] == "clone" || args[0] == "rename":
		name := args[len(args)-1]
		if args[0] == "create" {
			name = strings.TrimPrefix(args[3], "--name=")
		}
		if args[0] == "rename" {
			delete(f.made, args[len(args)-2])
		}
		f.made[name] = true
	case args[0] == "delete":
		delete(f.made, args[len(args)-1])
		if ch := f.jobs[args[len(args)-1]]; ch != nil {
			delete(f.jobs, args[len(args)-1])
			ch <- errors.New("the VM is gone")
		}
	case args[0] == "shell" && strings.HasPrefix(args[1], testJobPrefix) && strings.HasSuffix(joined, "entrypoint.sh"):
		ch := make(chan error, 1)
		f.jobs[args[1]] = ch
		f.mu.Unlock()
		select {
		case err := <-ch:
			return nil, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Unlock()
	return nil, nil
}

// running lists the runners whose clone runs, sorted.
func (f *fakeLima) running() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for job := range f.jobs {
		out = append(out, strings.TrimPrefix(job, testJobPrefix))
	}
	slices.Sort(out)
	return out
}

// finish ends a runner's job: its clone's runner exits cleanly.
func (f *fakeLima) finish(runner string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ch := f.jobs[testJobName(runner)]; ch != nil {
		delete(f.jobs, testJobName(runner))
		ch <- nil
	}
}

func (f *fakeLima) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeLima) set(mut func(f *fakeLima)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mut(f)
}

func (f *fakeLima) input(call string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stdin[call]
}

func (f *fakeLima) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// ---- fake mirror ----

// fakeMirror resolves a ref to "commit-<ref>" and archives a commit as
// "archive of <commit>"; digest is the inputs' digest at every commit.
type fakeMirror struct {
	mu      sync.Mutex
	digest  string
	fetched []string
}

func (m *fakeMirror) Dir(repo string) string { return "/mirror/" + repo }

func (m *fakeMirror) Fetch(_ context.Context, repo, ref string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fetched = append(m.fetched, repo+"@"+ref)
	return "commit-" + ref, nil
}

func (m *fakeMirror) InputsDigest(context.Context, string, string, []string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.digest, nil
}

func (m *fakeMirror) Archive(_ context.Context, _, commit string, _ []string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("archive of " + commit)), nil
}

func (m *fakeMirror) setDigest(d string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.digest = d
}

// ---- the runner tree, from the fake Docker ----

func (f *fakeDocker) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	var res client.ImageInspectResult
	res.ID = "sha256:tree-of-" + ref
	return res, nil
}

func (f *fakeDocker) ContainerExport(context.Context, string, client.ContainerExportOptions) (client.ContainerExportResult, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "entrypoint.sh", Mode: 0o755, Size: 4})
	_, _ = tw.Write([]byte("TREE"))
	_ = tw.Close()
	return io.NopCloser(&buf), nil
}

// ---- harness ----

// withDocker gives the harness a docker backend and serves repos with a
// docker block in their marker.
func (h *harness) withDocker(repos ...string) {
	h.lima, h.mirror, h.freeGiB = newFakeLima(), &fakeMirror{digest: "d1"}, 50
	for _, r := range repos {
		h.gh.repos["example/"+r].marker = dockerMarker()
	}
}

func (h *harness) vmBackend() *vm.Backend {
	if h.lima == nil {
		return nil
	}
	return &vm.Backend{Lima: h.lima, CPUs: 4, MemoryGiB: 6, DiskGiB: 30, MinFreeGiB: 15, FreeGiB: func() (float64, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.freeGiB, nil
	}}
}

func (h *harness) mirrorDep() image.Mirror {
	if h.mirror == nil {
		return nil
	}
	return h.mirror
}

func (h *harness) dockerHealth(repo string) (ProjectHealth, bool) {
	for _, p := range h.sup.Snapshot().Projects {
		if p.Repo == repo && p.DockerClass {
			return p, true
		}
	}
	return ProjectHealth{}, false
}

func (h *harness) dockerHealthy(repo string) bool {
	p, ok := h.dockerHealth(repo)
	return ok && p.Healthy
}

// ---- tests ----

// A repository with a docker block gets a second scale set, labelled
// <identity>-docker, next to its container one; its base is built once; a VM
// left by a killed pool is deleted at start; and its job runs in a clone of
// the base, holding the docker slot and no container slot, and uncounted
// against the container class's survivors.
func TestDockerClassServesASecondScaleSet(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.lima.list = `{"name":"shuntman-docker-base-main-alpha"}` + "\n" + `{"name":"shuntman-docker-job-main-shuntman-0badc0ffee00"}` + "\n"
	survivor := instanceLabels("main", "shuntman-5u7v1v0r0000")
	survivor[runner.LabelProject] = "alpha"
	h.docker.addIn("shuntman-5u7v1v0r0000", survivor, container.StateRunning)
	h.start()
	h.eventually("both classes healthy", func() bool { return h.healthy(alphaRepo) && h.dockerHealthy(alphaRepo) })

	ss := h.actions.ScaleSet(alphaDockerSet)
	if ss == nil || !slices.Equal(labelNames(ss), []string{alphaDockerSet, "alpha-docker"}) {
		t.Fatalf("docker scale set %+v", ss)
	}
	if !h.logged("deleted a docker VM left by a previous run") || h.lima.count("delete --force shuntman-docker-job-main-shuntman-0badc0ffee00") != 1 {
		t.Fatalf("the leftover job VM was not swept: %v", h.lima.all())
	}
	if n := h.lima.count("create --tty=false --plain --name=shuntman-docker-new-main-alpha"); n != 1 {
		t.Fatalf("%d base builds, want 1", n)
	}

	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("a docker VM runs", func() bool { return len(h.lima.running()) == 1 })
	r := h.lima.running()[0]
	if got := h.lima.count("clone --tty=false shuntman-docker-base-main-alpha " + testJobName(r)); got != 1 {
		t.Fatalf("the runner's clone: %v", h.lima.all())
	}
	if s := h.sup.Snapshot(); s.InUse != 1 || h.sup.vmSlots.InUse() != 1 {
		t.Fatalf("container slots in use %d, docker slots in use %d; want the survivor's alone and 1", s.InUse, h.sup.vmSlots.InUse())
	}
	if got := h.docker.created(h.imageOf("alpha")); len(got) != 0 {
		t.Fatalf("a docker job started containers %v", got)
	}
	h.actions.Started(alphaDockerSet, r)
	h.actions.Completed(alphaDockerSet, r)
	h.delivered(alphaDockerSet)
	h.lima.finish(r)
	h.eventually("the docker slot freed", func() bool { return h.sup.vmSlots.InUse() == 0 })
}

// One docker VM runs at a time on the machine, whatever the repository: beta's
// waits for alpha's to end, and its end, the Launch's done callback, is what
// frees the slot.
func TestOneDockerVMAtATime(t *testing.T) {
	h := newHarness(t, 4, 1, "alpha", "beta") // wall speed: no watchdog reconcile stands in for the exit
	h.withDocker("alpha", "beta")
	h.start()
	h.eventually("both docker classes healthy", func() bool { return h.dockerHealthy(alphaRepo) && h.dockerHealthy(betaRepo) })

	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("alpha's VM runs", func() bool { return len(h.lima.running()) == 1 })
	alpha := h.lima.running()[0]
	h.eventually("beta advertises 0", func() bool { return h.actions.Capacity(betaDockerSet) == "0" })
	h.actions.IgnoreCapacity(betaDockerSet)
	h.actions.Assign(betaDockerSet, 1)
	h.delivered(betaDockerSet)
	time.Sleep(100 * time.Millisecond)
	if got := h.lima.running(); len(got) != 1 {
		t.Fatalf("VMs running %v, want alpha's alone", got)
	}
	// alpha's job runs, so no reap can end its VM; then it completes.
	h.actions.Started(alphaDockerSet, alpha)
	h.actions.Completed(alphaDockerSet, alpha)
	h.delivered(alphaDockerSet)
	time.Sleep(100 * time.Millisecond)
	if got := h.lima.running(); len(got) != 1 || got[0] != alpha {
		t.Fatalf("VMs running %v before alpha's ended, want alpha's alone", got)
	}
	h.lima.finish(alpha)
	h.eventually("beta's VM runs after alpha's ended", func() bool {
		got := h.lima.running()
		return len(got) == 1 && got[0] != alpha
	})
}

// [docker] vms sets the machine's docker VM slots: with 2, alpha's and beta's
// VMs run at once and a third job waits for one of them to end; /healthz shows
// the slots.
func TestDockerVMsRunAtOnce(t *testing.T) {
	h := newHarness(t, 4, 1, "alpha", "beta") // wall speed: no watchdog reconcile stands in for the exit
	h.withDocker("alpha", "beta")
	h.settings = &fakeSettings{vms: 2}
	h.start()
	h.eventually("both docker classes healthy", func() bool { return h.dockerHealthy(alphaRepo) && h.dockerHealthy(betaRepo) })
	if snap := h.sup.Snapshot(); snap.VMSlots != 2 {
		t.Fatalf("vm_slots %d with vms = 2", snap.VMSlots)
	}

	h.actions.Assign(alphaDockerSet, 1)
	h.actions.Assign(betaDockerSet, 1)
	h.eventually("alpha's and beta's VMs run", func() bool { return len(h.lima.running()) == 2 })
	if snap := h.sup.Snapshot(); snap.VMInUse != 2 {
		t.Fatalf("vm_in_use %d with two VMs running", snap.VMInUse)
	}
	first := h.lima.running()
	for _, set := range []string{alphaDockerSet, betaDockerSet} {
		h.actions.IgnoreCapacity(set)
	}
	h.actions.Assign(alphaDockerSet, 2)
	h.delivered(alphaDockerSet)
	time.Sleep(100 * time.Millisecond)
	if got := h.lima.running(); len(got) != 2 {
		t.Fatalf("VMs running %v with two slots, want two", got)
	}
	h.lima.finish(first[0])
	h.eventually("the third VM runs after one ended", func() bool {
		got := h.lima.running()
		return len(got) == 2 && !slices.Contains(got, first[0])
	})
}

// Without a cap on jobs every container slot and every VM slot takes a job:
// one container job beside two VMs on a machine of one slot.
func TestDockerVMsBesideEveryContainerSlot(t *testing.T) {
	h := newHarness(t, 1, 1000, "alpha", "beta")
	h.withDocker("alpha", "beta")
	h.settings = &fakeSettings{vms: 2}
	h.start()
	h.eventually("every class healthy", func() bool {
		return h.healthy(alphaRepo) && h.dockerHealthy(alphaRepo) && h.dockerHealthy(betaRepo)
	})
	h.actions.Assign(alphaSet, 1)
	h.actions.Assign(alphaDockerSet, 1)
	h.actions.Assign(betaDockerSet, 1)
	img := h.imageOf("alpha")
	h.eventually("a container job and two VMs", func() bool {
		return len(h.docker.runners(img)) == 1 && len(h.lima.running()) == 2
	})
}

// The VM slots nest within the cap on jobs: vms = 2 beside max = 1 runs one VM.
func TestDockerVMsWithinTheJobsCap(t *testing.T) {
	h := newHarness(t, 4, 1, "alpha", "beta")
	h.withDocker("alpha", "beta")
	h.settings = &fakeSettings{max: 1, vms: 2}
	h.start()
	h.eventually("both docker classes healthy", func() bool { return h.dockerHealthy(alphaRepo) && h.dockerHealthy(betaRepo) })
	for _, set := range []string{alphaDockerSet, betaDockerSet} {
		h.actions.IgnoreCapacity(set)
		h.actions.Assign(set, 1)
	}
	h.eventually("one VM runs", func() bool { return len(h.lima.running()) == 1 })
	h.delivered(betaDockerSet)
	time.Sleep(100 * time.Millisecond)
	if snap := h.sup.Snapshot(); len(h.lima.running()) != 1 || snap.VMSlots != 1 {
		t.Fatalf("VMs running %v, vm_slots %d with max = 1; want one and 1", h.lima.running(), snap.VMSlots)
	}
}

// [docker] vms is read again on every watchdog tick: raised, the job that
// waited for a slot starts without a restart.
func TestDockerVMsReadAgainWithoutARestart(t *testing.T) {
	h := newHarness(t, 4, 1000, "alpha", "beta")
	h.withDocker("alpha", "beta")
	h.settings = &fakeSettings{}
	h.start()
	h.eventually("both docker classes healthy", func() bool { return h.dockerHealthy(alphaRepo) && h.dockerHealthy(betaRepo) })
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("alpha's VM runs", func() bool { return len(h.lima.running()) == 1 })
	h.actions.Started(alphaDockerSet, h.lima.running()[0])
	h.actions.IgnoreCapacity(betaDockerSet)
	h.actions.Assign(betaDockerSet, 1)
	h.delivered(betaDockerSet)
	time.Sleep(100 * time.Millisecond)
	if got := h.lima.running(); len(got) != 1 {
		t.Fatalf("VMs running %v with one slot, want one", got)
	}
	h.settings.setVMs(2)
	h.eventually("beta's VM runs beside alpha's", func() bool { return len(h.lima.running()) == 2 })
	if snap := h.sup.Snapshot(); snap.VMSlots != 2 {
		t.Fatalf("vm_slots %d after vms = 2", snap.VMSlots)
	}
}

// A lowered vms stops no VM: with two running and vms lowered to 1, a third
// job starts only once both have ended.
func TestDockerVMsLoweredStopsNone(t *testing.T) {
	h := newHarness(t, 4, 1000, "alpha", "beta") // watchdog ticks read the settings
	h.withDocker("alpha", "beta")
	h.settings = &fakeSettings{vms: 2}
	h.start()
	h.eventually("both docker classes healthy", func() bool { return h.dockerHealthy(alphaRepo) && h.dockerHealthy(betaRepo) })
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("alpha's VM runs", func() bool { return len(h.lima.running()) == 1 })
	h.actions.Started(alphaDockerSet, h.lima.running()[0]) // a running job: no reap ends it
	h.actions.Assign(betaDockerSet, 1)
	h.eventually("two VMs run", func() bool { return len(h.lima.running()) == 2 })
	first := h.lima.running()
	for _, r := range first {
		h.actions.Started(betaDockerSet, r)
	}
	h.settings.setVMs(1)
	h.eventually("vm_slots 1", func() bool { return h.sup.Snapshot().VMSlots == 1 })
	if got := h.lima.running(); len(got) != 2 {
		t.Fatalf("VMs running %v after vms was lowered, want both", got)
	}
	h.actions.IgnoreCapacity(alphaDockerSet)
	h.actions.Assign(alphaDockerSet, 1)
	h.lima.finish(first[0])
	time.Sleep(100 * time.Millisecond)
	if got := h.lima.running(); len(got) != 1 {
		t.Fatalf("VMs running %v with one of two ended and vms = 1, want the other alone", got)
	}
	h.lima.finish(first[1])
	h.eventually("the third VM once both ended", func() bool {
		got := h.lima.running()
		return len(got) == 1 && !slices.Contains(first, got[0])
	})
}

// With a second VM slot a job no longer waits for a build's slot, but a base
// is never cloned while it builds: beside a free slot, alpha offers GitHub
// none, so its job is assigned, and starts, once the new base is in place.
func TestNoCloneWhileItsBaseBuilds(t *testing.T) {
	h := newHarness(t, 4, 1000, "alpha") // a discovery pass every 50 ms
	h.withDocker("alpha")
	h.settings = &fakeSettings{vms: 2}
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	held, release := h.lima.holdOnce("shell shuntman-docker-new-main-alpha")
	defer release()
	h.mirror.setDigest("d2") // the next discovery pass rebuilds the base, and the build waits
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("alpha's rebuild never started")
	}
	h.eventually("no free slot offered during the build", func() bool { return h.actions.Capacity(alphaDockerSet) == "0" })
	clones := func() int { return h.lima.count("clone --tty=false shuntman-docker-base-main-alpha") }
	before, minted := clones(), h.actions.Count("JIT "+alphaDockerSet)
	h.actions.IgnoreCapacity(alphaDockerSet) // a job assigned just before the build began
	h.actions.Assign(alphaDockerSet, 1)
	time.Sleep(300 * time.Millisecond)
	if n := h.actions.Count("JIT " + alphaDockerSet); n != minted {
		t.Fatalf("%d runners minted while the base built, want none: the vet refuses first", n-minted)
	}
	if snap := h.sup.Snapshot(); snap.VMInUse != 1 {
		t.Fatalf("vm_in_use %d during the build, want the build's slot alone", snap.VMInUse)
	}
	if n := clones(); n != before {
		t.Fatalf("alpha's base was cloned %d times while it built", n-before)
	}
	release()
	h.eventually("alpha's VM runs once its base is built", func() bool { return clones() == before+1 && len(h.lima.running()) == 1 })
}

// A build that waits for a launch still booting offers no free slot while it
// waits: with vms = 3, one launch booting and the build holding a slot, the
// project offers only the launch's slot, not the third, free one, and says so
// once the flag is set (the slot's own change was advertised before it).
func TestABuildWaitingForALaunchOffersNoFreeSlot(t *testing.T) {
	h := newHarness(t, 4, 1000, "alpha") // a discovery pass every 50 ms
	h.withDocker("alpha")
	h.settings = &fakeSettings{vms: 3}
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	booting, boot := h.lima.holdOnce("start --tty=false shuntman-docker-job-")
	defer boot()
	h.actions.Assign(alphaDockerSet, 1)
	select {
	case <-booting:
	case <-time.After(10 * time.Second):
		t.Fatal("the launch never booted")
	}
	h.mirror.setDigest("d2") // the next discovery pass rebuilds the base, behind the booting launch
	h.eventually("the build holds a slot beside the launch", func() bool { return h.sup.Snapshot().VMInUse == 2 })
	// What the pool hands its listener, which sends it with the next message request (capacity.go).
	h.sup.mu.Lock()
	pr := h.sup.projects[alphaRepo+dockerKey]
	h.sup.mu.Unlock()
	h.eventually("only the launch's slot offered", func() bool {
		pr.mu.Lock()
		defer pr.mu.Unlock()
		return pr.advertised == 1
	})
}

// A docker job queued while its base builds is no job stuck on a free pool:
// the project offers no free slot meanwhile, so nothing is reported.
func TestABuildingBaseReportsNoStuckJob(t *testing.T) {
	h := newHarness(t, 4, 1000, "alpha")
	h.withDocker("alpha")
	h.settings = &fakeSettings{vms: 2}
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	held, release := h.lima.holdOnce("shell shuntman-docker-new-main-alpha")
	defer release()
	h.mirror.setDigest("d2")
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("alpha's rebuild never started")
	}
	h.gh.setQueued(alphaRepo, github.QueuedJob{RunURL: stuckRun, ID: 1, Name: "sandbox",
		Labels: []string{"alpha-docker"}, Created: h.clock.Now().Add(-time.Hour)})
	time.Sleep(2 * time.Second) // queuedAfter and queuedPoll, several times over at 1000x
	if p, _ := h.dockerHealth(alphaRepo); len(p.Stuck) != 0 {
		t.Fatalf("Stuck = %+v while the base builds, want none", p.Stuck)
	}
}

// A launch that passed the vet before a build began is refused, never cloned
// from a base in the middle of its swap.
func TestALaunchIsRefusedWhileItsBaseBuilds(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.sup.mu.Lock()
	pr := h.sup.projects[alphaRepo+dockerKey]
	h.sup.mu.Unlock()
	pr.base.Lock() // as ensureBase holds it
	errc := make(chan error, 1)
	go func() { errc <- pr.startVM(context.Background(), "alpha-docker-x", "jit", false) }()
	select {
	case err := <-errc:
		if !errors.Is(err, errBuilding) || !errors.Is(err, runner.ErrRefused) {
			t.Fatalf("startVM during a build: %v, want errBuilding as a refusal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startVM waited for the build instead of refusing")
	}
	pr.base.Unlock()
	if n := h.lima.count("clone"); n != 0 {
		t.Fatalf("%d clones during a build", n)
	}
}

// The reconcile compares runners with containers; a docker runner has none,
// and keeps its slot through it. A docker VM alone keeps the Mac awake.
func TestReconcileLeavesDockerRunners(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha") // the watchdog's reconcile every 30 ms
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("a docker VM runs", func() bool { return len(h.lima.running()) == 1 })
	h.eventually("caffeinate running", func() bool { _, _, running := h.caff.state(); return running })
	time.Sleep(300 * time.Millisecond) // ten reconciles
	if n := h.sup.vmSlots.InUse(); n != 1 || len(h.lima.running()) != 1 {
		t.Fatalf("docker slots in use %d, VMs %v: the reconcile released a docker runner", n, h.lima.running())
	}
}

// An idle docker runner beyond the assigned jobs is reaped by deleting its VM,
// not a container.
func TestIdleDockerRunnerIsReapedByDeletingItsVM(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("a docker VM runs", func() bool { return len(h.lima.running()) == 1 })
	r := h.lima.running()[0]
	h.actions.Assign(alphaDockerSet, -1)
	h.eventually("its VM deleted and its slot freed", func() bool {
		return h.lima.count("delete --force "+testJobName(r)) > 0 && h.sup.vmSlots.InUse() == 0
	})
}

// Probe mode serves no docker class, sweeps no VM, and touches no limactl;
// nor does a marker read at a ref other than the default branch.
func TestNoDockerClassInProbeModeOrAtAnotherRef(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg   func(c *Config)
		calls []string // the start-up sweep's, outside probe mode
	}{
		"probe":      {func(c *Config) { c.Probe, c.OnlyRepo = true, alphaRepo }, nil},
		"marker ref": {func(c *Config) { c.MarkerRef = "feature" }, []string{"list --format json"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, 2, 1000, "alpha")
			h.withDocker("alpha")
			tc.cfg(&h.cfg)
			h.start()
			h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
			time.Sleep(100 * time.Millisecond) // two discovery passes
			if _, ok := h.dockerHealth(alphaRepo); ok || h.actions.ScaleSet(alphaDockerSet) != nil {
				t.Fatal("a docker class was served")
			}
			if calls := h.lima.all(); !slices.Equal(calls, tc.calls) {
				t.Fatalf("limactl calls %v, want %v", calls, tc.calls)
			}
		})
	}
}

// Without limactl the docker class is not installed, which is no fault: the
// entry stays healthy and says so, no docker scale set is registered, and the
// container class is served as ever.
func TestDockerClassWithoutLimactl(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.lima.missing = true
	h.start()
	h.eventually("alpha healthy, its docker class not installed", func() bool {
		p, ok := h.dockerHealth(alphaRepo)
		return h.healthy(alphaRepo) && ok && p.NotInstalled && p.Healthy && p.Reason == "" && p.Class == ""
	})
	if h.actions.ScaleSet(alphaDockerSet) != nil {
		t.Fatal("a docker scale set without limactl")
	}
}

// A Linux or WSL2 host without /dev/kvm is not served here, which is no
// fault: healthy and not installed, no docker scale set, no Lima, and one Info
// line however often discovery starts the project again. Deps.VM is nil, as
// newRealPool leaves it without KVM. Mutation: deciding after the nil-VM check
// fails the project ("no VM backend"); logging at every start logs the line
// on every pass.
func TestDockerClassWithoutKVM(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.host = machine.Linux
	h.withDocker("alpha")
	h.lima = nil
	h.start()
	h.eventually("alpha healthy, its docker class not served here", func() bool {
		p, ok := h.dockerHealth(alphaRepo)
		return h.healthy(alphaRepo) && ok && p.NotInstalled && p.NotServed && p.Healthy && p.Reason == "" && p.Class == ""
	})
	h.eventually("four more discovery passes", func() bool {
		h.gh.mu.Lock()
		defer h.gh.mu.Unlock()
		return h.gh.lists >= 5
	})
	logs := h.logs.String()
	var lines []string
	for line := range strings.Lines(logs) {
		if strings.Contains(line, "not served here: /dev/kvm is not available") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "level=INFO") || strings.Contains(logs, "cannot be served") {
		t.Fatalf("want one Info line naming /dev/kvm and no failure, got %q", lines)
	}
	if h.actions.ScaleSet(alphaDockerSet) != nil {
		t.Fatal("a docker scale set without KVM")
	}
}

// With /dev/kvm, a Linux host serves the docker class exactly as a Mac does:
// it builds the base and runs the job in a clone of it. The harness's VM
// backend stands in for a host whose KVM check passed.
func TestDockerClassOnLinuxWithKVM(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.host = machine.Linux
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	if got := h.lima.count("create --tty=false --plain --name=shuntman-docker-new-main-alpha"); got != 1 {
		t.Fatalf("%d base builds, want 1", got)
	}
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("a docker VM runs", func() bool { return len(h.lima.running()) == 1 })
}

// Below the free-disk threshold no runner is registered at all: the vet
// refuses before the mint, the reason says it, and the job stays queued. Once
// the disk is free, the next poll starts the VM.
func TestDockerShortOfDiskRegistersNothing(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.mu.Lock()
	h.freeGiB = 5 // after the base is built: a build checks the disk too
	h.mu.Unlock()
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("unhealthy for the disk", func() bool {
		p, _ := h.dockerHealth(alphaRepo)
		return p.Class == "vm" && strings.HasPrefix(p.Reason, "docker vm: "+vm.ErrDiskShort.Error()+": 5.0 GiB free, needs 15")
	})
	time.Sleep(200 * time.Millisecond) // several listener polls
	if n := h.actions.Count("JIT " + alphaDockerSet); n != 0 {
		t.Fatalf("%d runners minted below the threshold", n)
	}
	if n := h.lima.count("clone"); n != 0 {
		t.Fatalf("%d clones below the threshold", n)
	}
	h.mu.Lock()
	h.freeGiB = 50
	h.mu.Unlock()
	h.eventually("a VM once the disk is free", func() bool { return len(h.lima.running()) == 1 })
	h.eventually("healthy again", func() bool { return h.dockerHealthy(alphaRepo) })
	if snap := h.sup.Snapshot(); snap.VMInUse != 1 {
		t.Fatalf("vm_in_use %d with a VM running", snap.VMInUse)
	}
}

// A base build is a VM too: a rebuild waits while a job's VM runs, and builds
// once the job has ended.
func TestARebuildWaitsForTheRunningJobsVM(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha") // a discovery pass every 50 ms
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	creates := func() int {
		return h.lima.count("create --tty=false --plain --name=shuntman-docker-new-main-alpha")
	}
	before := creates()
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("alpha's VM runs", func() bool { return len(h.lima.running()) == 1 })
	job := h.lima.running()[0]
	h.actions.Started(alphaDockerSet, job)
	h.mirror.setDigest("d2") // the next discovery pass wants a new base
	time.Sleep(300 * time.Millisecond)
	if n := creates(); n != before {
		t.Fatalf("a rebuild started beside a running job's VM (%d builds)", n-before)
	}
	h.actions.Completed(alphaDockerSet, job)
	h.delivered(alphaDockerSet)
	h.lima.finish(job)
	h.eventually("the rebuild runs once the job's VM is gone", func() bool { return creates() == before+1 })
}

// A rebuild that fails keeps the old base, and so the runners, and marks the
// docker class unhealthy with the reason.
func TestFailedDockerRebuildKeepsServing(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha") // a discovery pass every 50 ms
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.lima.set(func(f *fakeLima) { f.fail = "shell shuntman-docker-new-main-alpha -- sudo sh -c cd" })
	h.mirror.setDigest("d2")
	h.eventually("unhealthy for the base", func() bool {
		p, _ := h.dockerHealth(alphaRepo)
		return p.Class == "image" && strings.HasPrefix(p.Reason, "docker base: building the docker base of alpha")
	})
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("its job still runs on the old base", func() bool { return len(h.lima.running()) == 1 })
}

// The base is built from the default branch's archive, and the block's inputs
// are read there, whatever ref the marker came from; an unchanged key builds
// nothing, a changed one builds again.
func TestDockerBaseIsBuiltFromTheDefaultBranch(t *testing.T) {
	lima, mirror := newFakeLima(), &fakeMirror{digest: "d1"}
	s := New(Config{}, Deps{
		Docker: newFakeDocker(), Mirror: mirror, StateDir: t.TempDir(),
		VM: &vm.Backend{Lima: lima, Instance: "main", CPUs: 4, MemoryGiB: 6, DiskGiB: 30, FreeGiB: func() (float64, error) { return 50, nil }},
	})
	s.vmSlots = runner.NewSlots(1)
	pr := &project{s: s, identity: "alpha", log: s.log}
	p := discovery.Project{Identity: "alpha", Repo: alphaRepo, Ref: "feature", DefaultBranch: "main",
		Marker: discovery.Marker{Docker: &discovery.DockerVM{Provision: "ci/vm/provision.sh", Inputs: []string{"ci/vm"}}}}
	m := runnermount.Mount{Version: "2.338.0", Spec: mount.Mount{Type: mount.TypeImage, Source: runnermount.Ref("2.338.0")}}
	extract := "shell shuntman-docker-new-main-alpha -- sudo sh -c " + `mkdir -p "$1" && tar -x -C "$1"` + " sh " + vm.SourceDir
	tree := "shell shuntman-docker-new-main-alpha -- sudo sh -c " + `mkdir -p "$1" && tar -x -C "$1"` + " sh " + vm.TreeDir
	create := "create --tty=false --plain --name=shuntman-docker-new-main-alpha"

	img, err := pr.ensureBase(context.Background(), p, m)
	if err != nil {
		t.Fatal(err)
	}
	if got := lima.input(extract); got != "archive of commit-main" {
		t.Fatalf("the base's source is %q, want the default branch's archive", got)
	}
	if !strings.Contains(lima.input(tree), "TREE") {
		t.Fatalf("the base's runner tree is %q", lima.input(tree))
	}
	if !slices.Equal(mirror.fetched, []string{alphaRepo + "@main"}) {
		t.Fatalf("fetched %v, want the default branch alone", mirror.fetched)
	}
	if !strings.HasPrefix(img.Ref, testBaseName("alpha")+"@") {
		t.Fatalf("image %q", img.Ref)
	}

	if _, err := pr.ensureBase(context.Background(), p, m); err != nil || lima.count(create) != 1 {
		t.Fatalf("an unchanged key: %v, %d builds", err, lima.count(create))
	}
	key, _ := os.ReadFile(s.baseKeyPath("alpha"))

	mirror.setDigest("d2")
	lima.fail = "stop shuntman-docker-new-main-alpha"
	if _, err := pr.ensureBase(context.Background(), p, m); err == nil || !strings.HasPrefix(err.Error(), "docker base: ") {
		t.Fatalf("a failed build: %v", err)
	}
	if after, _ := os.ReadFile(s.baseKeyPath("alpha")); string(after) != string(key) {
		t.Fatal("a failed build replaced the stored key")
	}
	lima.fail = ""
	if _, err := pr.ensureBase(context.Background(), p, m); err != nil || lima.count(create) != 3 {
		t.Fatalf("a changed key: %v, %d builds, want 3", err, lima.count(create))
	}
	// A matching key with its base gone (deleted by hand, ~/.lima wiped) builds again.
	lima.mu.Lock()
	delete(lima.made, testBaseName("alpha"))
	lima.mu.Unlock()
	if _, err := pr.ensureBase(context.Background(), p, m); err != nil || lima.count(create) != 4 {
		t.Fatalf("a missing base under a matching key: %v, %d builds, want 4", err, lima.count(create))
	}
}

// Every part of the base's key changes it: the inputs digest, the provision
// path, limactl's version, the runner tree's image and the VM's size.
func TestEveryPartOfTheBaseKeyCounts(t *testing.T) {
	newPr := func(lima *fakeLima, cpus int) (*project, *fakeMirror) {
		mirror := &fakeMirror{digest: "d1"}
		s := New(Config{}, Deps{Docker: newFakeDocker(), Mirror: mirror, StateDir: t.TempDir(),
			VM: &vm.Backend{Lima: lima, Instance: "main", CPUs: cpus, MemoryGiB: 6, DiskGiB: 30}})
		return &project{s: s, identity: "alpha", log: s.log}, mirror
	}
	proj := func(provision string) discovery.Project {
		return discovery.Project{Identity: "alpha", Repo: alphaRepo, Ref: "main", DefaultBranch: "main",
			Marker: discovery.Marker{Docker: &discovery.DockerVM{Provision: provision, Inputs: []string{"ci/vm"}}}}
	}
	mnt := func(v string) runnermount.Mount {
		return runnermount.Mount{Version: v, Spec: mount.Mount{Type: mount.TypeImage, Source: runnermount.Ref(v)}}
	}
	key := func(pr *project, p discovery.Project, m runnermount.Mount) string {
		t.Helper()
		k, _, err := pr.baseKey(context.Background(), p, m)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	pr, mirror := newPr(newFakeLima(), 4)
	want := key(pr, proj("ci/vm/provision.sh"), mnt("2.338.0"))
	mirror.setDigest("d2")
	changed := map[string]string{"inputs": key(pr, proj("ci/vm/provision.sh"), mnt("2.338.0"))}
	mirror.setDigest("d1")
	changed["provision"] = key(pr, proj("ci/vm/other.sh"), mnt("2.338.0"))
	changed["runner tree"] = key(pr, proj("ci/vm/provision.sh"), mnt("2.339.0"))
	lima := newFakeLima()
	lima.version = "2.4.0"
	pr2, _ := newPr(lima, 4)
	changed["limactl"] = key(pr2, proj("ci/vm/provision.sh"), mnt("2.338.0"))
	pr3, _ := newPr(newFakeLima(), 2)
	changed["VM size"] = key(pr3, proj("ci/vm/provision.sh"), mnt("2.338.0"))
	for part, k := range changed {
		if k == want {
			t.Errorf("a change of the %s left the key as it was", part)
		}
	}
	if again := key(pr, proj("ci/vm/provision.sh"), mnt("2.338.0")); again != want {
		t.Fatal("the same inputs gave another key")
	}
}

// A job clone that cannot be deleted keeps its slot and stops every docker
// runner: no second VM boots beside one that may still run.
func TestAnUndeletableCloneStopsTheDockerClass(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.lima.set(func(f *fakeLima) { f.fail = "delete --force " + testJobPrefix })
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("a VM runs", func() bool { return len(h.lima.running()) == 1 })
	job := h.lima.running()[0]
	h.actions.Started(alphaDockerSet, job)
	h.actions.Completed(alphaDockerSet, job)
	h.delivered(alphaDockerSet)
	h.lima.finish(job)
	h.eventually("unhealthy for the leaked VM", func() bool {
		p, _ := h.dockerHealth(alphaRepo)
		return p.Class == "vm" && strings.Contains(p.Reason, vm.ErrDeleteFailed.Error())
	})
	if snap := h.sup.Snapshot(); snap.VMInUse != 1 {
		t.Fatalf("vm_in_use %d after a failed delete, want the slot kept", snap.VMInUse)
	}
	if !h.logged("deleting a docker VM failed") {
		t.Fatal("the VM backend's own warning is not in the pool's log: Deps.VM.Log is not wired")
	}
	h.actions.Assign(alphaDockerSet, 1)
	time.Sleep(300 * time.Millisecond)
	if n := h.lima.count("clone"); n != 1 {
		t.Fatalf("%d clones: a second VM booted beside one that may run", n)
	}
}

// An unreadable `limactl list` is no reason to rebuild the base: the pass
// fails, the old base keeps serving, and the next pass looks again.
func TestAnUnreadableListRebuildsNothing(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	built := h.lima.count("create")
	h.lima.set(func(f *fakeLima) { f.fail = "list" })
	h.eventually("the refresh fails", func() bool { p, _ := h.dockerHealth(alphaRepo); return p.Class == "image" })
	time.Sleep(300 * time.Millisecond)
	if n := h.lima.count("create"); n != built {
		t.Fatalf("%d builds after an unreadable list, want %d", n, built)
	}
}

// A drain that cannot delete a docker VM keeps its slot and stops the class:
// the VM may still run.
func TestADrainsFailedDeleteKeepsTheSlot(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("a VM runs", func() bool { return len(h.lima.running()) == 1 })
	h.actions.Started(alphaDockerSet, h.lima.running()[0])
	h.delivered(alphaDockerSet)
	h.lima.set(func(f *fakeLima) { f.fail = "delete --force " + testJobPrefix })
	h.gh.edit(func() { h.gh.repos[alphaRepo].private = false })
	time.Sleep(120 * time.Millisecond) // the cached answer is stale
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("the leak recorded", func() bool { return h.sup.vmLeakErr() != nil })
	time.Sleep(100 * time.Millisecond)
	if snap := h.sup.Snapshot(); snap.VMInUse != 1 {
		t.Fatalf("vm_in_use %d after a drain's failed delete, want the slot kept", snap.VMInUse)
	}
}

// A runner's own error (text the job wrote) never becomes the class's reason.
func TestARunnersErrorIsNotTheReason(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("a VM runs", func() bool { return len(h.lima.running()) == 1 })
	job := h.lima.running()[0]
	h.actions.Started(alphaDockerSet, job)
	h.actions.Completed(alphaDockerSet, job)
	h.delivered(alphaDockerSet)
	h.lima.mu.Lock()
	ch := h.lima.jobs[testJobName(job)]
	delete(h.lima.jobs, testJobName(job))
	h.lima.mu.Unlock()
	ch <- errors.New("JOB-WROTE-THIS")
	time.Sleep(200 * time.Millisecond)
	if p, _ := h.dockerHealth(alphaRepo); strings.Contains(p.Reason, "JOB-WROTE-THIS") {
		t.Fatalf("the runner's error reached the reason: %q", p.Reason)
	}
}

// The names a main-instance pool gives its docker VMs (vm.Backend.JobName and BaseName).
const testJobPrefix = "shuntman-docker-job-main-"

func testJobName(runner string) string    { return testJobPrefix + runner }
func testBaseName(identity string) string { return "shuntman-docker-base-main-" + identity }

// A job clone the start-up sweep cannot delete may still run: the class
// reports it, builds no base and so registers no runner.
func TestAFailedSweepStopsTheDockerClass(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	left := testJobName("shuntman-left")
	h.lima.set(func(f *fakeLima) {
		f.list = `{"name":"` + left + `"}` + "\n"
		f.fail = "delete --force " + left
	})
	h.start()
	h.eventually("unhealthy for the leftover VM", func() bool {
		p, ok := h.dockerHealth(alphaRepo)
		return ok && strings.Contains(p.Reason, vm.ErrDeleteFailed.Error())
	})
	time.Sleep(300 * time.Millisecond)
	if h.actions.ScaleSet(alphaDockerSet) != nil {
		t.Fatal("a docker scale set registered beside a VM that may run")
	}
	if n := h.lima.count("clone") + h.lima.count("create"); n != 0 {
		t.Fatalf("%d VMs made beside one that may run", n)
	}
}

// A short-disk reason goes once the disk recovers, with no job queued.
func TestAShortDiskReasonClearsWithoutAJob(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.mu.Lock()
	h.freeGiB = 5
	h.mu.Unlock()
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("unhealthy for the disk", func() bool { p, _ := h.dockerHealth(alphaRepo); return p.Class == "vm" })
	h.actions.Revoke(alphaDockerSet, 1)
	h.mu.Lock()
	h.freeGiB = 50
	h.mu.Unlock()
	h.eventually("healthy with no job queued", func() bool { return h.dockerHealthy(alphaRepo) })
}

// A failed boot whose clone cannot be deleted stops the docker class too: the
// scaler frees the slot, so only the vet keeps a second VM from booting.
func TestAFailedBootWithAnUndeletableCloneStopsTheDockerClass(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	h.lima.set(func(f *fakeLima) { f.fail = "start --tty=false " + testJobPrefix })
	h.lima.set(func(f *fakeLima) { f.failAlso = "delete --force " + testJobPrefix })
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("unhealthy for the leaked VM", func() bool {
		p, _ := h.dockerHealth(alphaRepo)
		return p.Class == "vm" && strings.Contains(p.Reason, vm.ErrDeleteFailed.Error())
	})
	time.Sleep(300 * time.Millisecond)
	if n := h.lima.count("clone"); n != 1 {
		t.Fatalf("%d clones beside a clone that may still run", n)
	}
}

// ---- the coreslot gate ----

// coreslotOf is the docker class's coreslot health, failing the test when
// the entry has none.
func (h *harness) coreslotOf(repo string) admit.Health {
	h.t.Helper()
	p, ok := h.dockerHealth(repo)
	if !ok || p.Coreslot == nil {
		h.t.Fatalf("no coreslot health on %s's docker entry: %+v", repo, p)
	}
	return *p.Coreslot
}

// withCoreslot makes Deps.Coreslot a script whose `status --json` prints
// status, which the returned set replaces; its requests stay the fake's.
func (h *harness) withCoreslot(status string) (set func(string)) {
	dir := h.t.TempDir()
	set = func(st string) {
		if err := os.WriteFile(dir+"/new", []byte(st), 0o644); err != nil {
			h.t.Error(err)
		}
		if err := os.Rename(dir+"/new", dir+"/status.json"); err != nil {
			h.t.Error(err)
		}
	}
	set(status)
	h.coreslotPath = dir + "/coreslot"
	if err := os.WriteFile(h.coreslotPath, []byte("#!/bin/sh\n[ \"$1\" = status ] && cat "+dir+"/status.json\n"), 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.coreslot.AutoAdmit = false
	return set
}

const roomy = `{"mem":{"admits_mib":100000},"tickets":[]}`

// gatedHarness serves alpha with the docker class and a coreslot that admits
// nothing by itself.
func gatedHarness(t *testing.T, vms int) *harness {
	h := newHarness(t, 2, 10, "alpha")
	h.withDocker("alpha")
	h.settings = &fakeSettings{vms: vms}
	h.withCoreslot(roomy)
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	return h
}

// containerGated serves alpha's container class with a coreslot that admits
// nothing by itself; set replaces its status.
func containerGated(t *testing.T, factor time.Duration) (h *harness, set func(string)) {
	h = newHarness(t, 2, factor, "alpha")
	set = h.withCoreslot(roomy)
	h.start()
	h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
	return h, set
}

// A docker job's VM is cloned and booted at once and parks; its request is
// the docker class's, for the VM's memory less what the parked VM holds
// (a 6 GiB VM: 4864M), with no timeout. The admission wakes it.
func TestDockerVMParksUntilAdmitted(t *testing.T) {
	h := gatedHarness(t, 1)
	h.actions.Assign(alphaDockerSet, 1)
	req := h.coreslot.next(t)
	head, tail := []string{"run", "--restart=no", "--label", "alpha:docker-vm", "--mem", "4864M", "--age"}, []string{"--", "/opt/example/bin/shuntman", "hold"}
	if len(req.args) != 11 || !slices.Equal(req.args[:7], head) || !slices.Equal(req.args[8:], tail) {
		t.Fatalf("request %q", req.args)
	}
	h.eventually("the VM runs, parked", func() bool { return len(h.lima.running()) == 1 })
	job := testJobName(h.lima.running()[0])
	if in := h.lima.input("shell " + job + " -- sudo -u runner -H /opt/shuntman/entrypoint.sh"); !strings.HasSuffix(in, "\npark\n") {
		t.Fatalf("stdin %q, want the park line", in)
	}
	if c := h.coreslotOf(alphaRepo); c.State != "parked" || c.Parked != 1 || h.lima.count("shell "+job+" -- sudo -u runner -H /opt/shuntman/park.sh --wake") != 0 {
		t.Fatalf("coreslot health %+v, calls %v", c, h.lima.all())
	}
	req.admit(admit.Grant{Hold: "h-1"})
	h.eventually("the VM woken", func() bool {
		return h.lima.count("shell "+job+" -- sudo -u runner -H /opt/shuntman/park.sh --wake") == 1
	})
	if c := h.coreslotOf(alphaRepo); c.State != "held" || c.Held != 1 {
		t.Fatalf("coreslot health %+v once admitted", c)
	}
}

// A job's request carries its age at GitHub. Mutation: the age counted from
// the Bind's own time is about 0.
func TestAssignedJobCarriesItsQueueTime(t *testing.T) {
	h, _ := containerGated(t, 10)
	h.actions.Now = func() time.Time { return h.clock.Now().Add(-90 * time.Second) }
	h.actions.Assign(alphaSet, 1)
	args := h.coreslot.next(t).args
	i := slices.Index(args, "--age")
	if i < 0 || slices.Contains(args, "--timeout") {
		t.Fatalf("request %q", args)
	}
	if age, _ := strconv.Atoi(args[i+1]); age < 90_000 || age > 120_000 {
		t.Fatalf("--age %s, want about 90000", args[i+1])
	}
}

// The container class with coreslot parks its runner, labelled, and the
// admission wakes it; the job keeps its hold until the container exits.
func TestAdmissionWakesTheRunner(t *testing.T) {
	h, _ := containerGated(t, 10)
	h.actions.Assign(alphaSet, 1)
	req := h.coreslot.next(t)
	img := h.imageOf("alpha")
	h.eventually("a parked runner", func() bool { return len(h.docker.runners(img)) == 1 })
	r := h.docker.runners(img)[0]
	if h.docker.labelsOf(r)[runner.LabelPark] != "1" || len(h.docker.execed()) != 0 || !slices.Contains(req.args, "alpha:container") {
		t.Fatalf("labels %v, execs %v, request %q", h.docker.labelsOf(r), h.docker.execed(), req.args)
	}
	req.admit(admit.Grant{Hold: "h-1"})
	h.eventually("the runner woken", func() bool { return slices.Equal(h.docker.execed(), []string{r + " /opt/shuntman/park.sh --wake"}) })
	h.actions.Started(alphaSet, r)
	h.actions.Completed(alphaSet, r)
	h.delivered(alphaSet)
	if _, closed := req.counts(); closed != 0 {
		t.Fatalf("the hold closed %d times before the container exited", closed)
	}
	h.docker.exit(r)
	h.eventually("the hold closed at the exit", func() bool { _, closed := req.counts(); return closed == 1 })
}

// 70 wakes the runner without the budget; 64 latches the gate and wakes it.
func TestFailOpenWakesParkedRunners(t *testing.T) {
	h, _ := containerGated(t, 10)
	h.actions.Assign(alphaSet, 1)
	h.coreslot.next(t).end(70)
	h.eventually("woken, unbudgeted", func() bool {
		p, _ := h.health(alphaRepo)
		return len(h.docker.execed()) == 1 && p.Coreslot.Unbudgeted == 1
	})
	h.actions.Assign(alphaSet, 1)
	h.coreslot.next(t).end(64)
	h.eventually("woken, latched", func() bool {
		p, _ := h.health(alphaRepo)
		return len(h.docker.execed()) == 2 && p.Coreslot.State == "unbudgeted"
	})
}

// The pool stopping wakes the parked runner and withdraws its request; the
// running one keeps its hold until it exits.
func TestStopWakesAndReleases(t *testing.T) {
	h, _ := containerGated(t, 10)
	h.actions.Assign(alphaSet, 2)
	running, parked := h.coreslot.next(t), h.coreslot.next(t)
	running.admit(admit.Grant{Hold: "h-1"})
	h.eventually("one woken", func() bool { return len(h.docker.execed()) == 1 })
	r := strings.Fields(h.docker.execed()[0])[0]
	h.actions.Started(alphaSet, r)
	h.delivered(alphaSet)

	h.cancel()
	h.eventually("the parked one woken, its request withdrawn", func() bool {
		w, _ := parked.counts()
		return w == 1 && len(h.docker.execed()) == 2
	})
	if _, closed := running.counts(); closed != 0 {
		t.Fatalf("the running runner's hold closed %d times", closed)
	}
	h.actions.ClearBusy()
	h.docker.exitAll()
	h.eventually("the hold closed", func() bool { _, closed := running.counts(); return closed == 1 })
	if err := h.wait(defaultWait); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// A restart wakes a survivor launched parked, once, and leaves one that was
// not. Mutation: waking every survivor makes two execs.
func TestRestartWakesOnlyParkedSurvivors(t *testing.T) {
	h := newHarness(t, 2, 10, "alpha")
	parked := labelled(survivorA, "alpha")
	parked[runner.LabelPark] = "1"
	h.docker.add(survivorA, parked)
	h.docker.add(survivorB, labelled(survivorB, "alpha"))
	h.start()
	h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
	if e := h.docker.execed(); !slices.Equal(e, []string{survivorA + " /opt/shuntman/park.sh --wake"}) {
		t.Fatalf("execs %v, want the parked survivor's alone", e)
	}
}

// With coreslot the free slots are no more than its admits_mib holds jobs.
func TestFreeWithCoreslot(t *testing.T) {
	h, set := containerGated(t, 10)
	set(fmt.Sprintf(`{"mem":{"admits_mib":%d}}`, h.sup.memoryPerJob()>>20+1))
	h.eventually("one job's room", func() bool { return h.sup.Snapshot().Free == 1 })
	set(`{"mem":{"admits_mib":0}}`)
	h.eventually("no room", func() bool { return h.sup.Snapshot().Free == 0 })
}

// A failed read keeps the last value for 60 s, then the standalone free
// slots; the gate stays budgeted. Mutation: a failed read that latches it.
func TestAdmitsReadFailureDoesNotLatch(t *testing.T) {
	h, set := containerGated(t, 100)
	set(`{"mem":{"admits_mib":0}}`)
	h.eventually("no room", func() bool { return h.sup.Snapshot().Free == 0 })
	set(`{"mem":null}`)
	time.Sleep(300 * time.Millisecond) // 30 s of the pool's
	if f := h.sup.Snapshot().Free; f != 0 {
		t.Fatalf("free %d within 60 s of the last read, want 0", f)
	}
	h.eventually("standalone", func() bool { return h.sup.Snapshot().Free == 2 })
	if p, _ := h.health(alphaRepo); p.Coreslot.State == "unbudgeted" {
		t.Fatalf("latched: %+v", *p.Coreslot)
	}
}

// Without coreslot the container class has no gate: no request, no park, no
// warning, no coreslot health.
func TestStandaloneHasNoContainerGate(t *testing.T) {
	h := newHarness(t, 2, 10, "alpha")
	h.start()
	h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
	h.actions.Assign(alphaSet, 1)
	img := h.imageOf("alpha")
	h.eventually("a container runner", func() bool { return len(h.docker.runners(img)) == 1 })
	r := h.docker.runners(img)[0]
	p, _ := h.health(alphaRepo)
	if h.coreslot.requests() != 0 || h.docker.labelsOf(r)[runner.LabelPark] != "" || h.logged("coreslot") || p.Coreslot != nil {
		t.Fatalf("requests %d, labels %v, coreslot health %v", h.coreslot.requests(), h.docker.labelsOf(r), p.Coreslot)
	}
}

// A Mac without coreslot launches the docker class's VM within the message's
// handling, with no request, and the health says why.
func TestNoCoreslotLaunchesAtOnce(t *testing.T) {
	h := newHarness(t, 2, 10, "alpha")
	h.withDocker("alpha")
	h.start()
	h.eventually("alpha's docker class healthy", func() bool { return h.dockerHealthy(alphaRepo) })
	if c := h.coreslotOf(alphaRepo); c.State != "unbudgeted" || c.Reason != admit.ReasonNotInstalled {
		t.Fatalf("coreslot health %+v without coreslot", c)
	}
	h.actions.Assign(alphaDockerSet, 1)
	h.eventually("the VM runs", func() bool { return len(h.lima.running()) == 1 })
	job := testJobName(h.lima.running()[0])
	if in := h.lima.input("shell " + job + " -- sudo -u runner -H /opt/shuntman/entrypoint.sh"); strings.Contains(in, "park") || h.coreslot.requests() != 0 {
		t.Fatalf("stdin %q, %d requests without coreslot", in, h.coreslot.requests())
	}
}
