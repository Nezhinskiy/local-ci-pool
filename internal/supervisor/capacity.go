package supervisor

import (
	"context"
	"errors"
	"time"

	"github.com/Nezhinskiy/local-ci-pool/internal/admit"
	"github.com/Nezhinskiy/local-ci-pool/internal/runner"
)

// Each project's listener advertises a capacity to GitHub with every message
// request (the scale set's maximum runners), and GitHub assigns the scale set
// no more jobs than that. The slots are shared by every project, so a fixed
// capacity of all the slots let GitHub assign each project jobs the Mac had
// no slot for; an assigned job no runner acquires within 5 minutes is
// completed as canceled and reissued. The capacity is therefore the slots the
// project could use now: the free slots, plus its own runners and survivors,
// whose jobs are already assigned to it. It is advertised again whenever a
// slot is taken or given back, and is 0 while the project drains. A listener
// reads it when it sends its next message request, so a change reaches GitHub
// within one long poll (about 50 s).

// requestCapacity asks capacities to advertise every capacity again. It never
// blocks, so the slots' OnChange may call it under a Scaler's lock.
func (s *Supervisor) requestCapacity() {
	select {
	case s.capacity <- struct{}{}:
	default:
	}
}

// admitsEvery is how often readAdmits reads coreslot; admitsFresh how long a
// value read counts.
const admitsEvery, admitsFresh = 15 * time.Second, 60 * time.Second

// readAdmits reads coreslot's mem.admits_mib every admitsEvery until life
// ends, and asks capacities to look again. A coreslot too old for it latches
// every gate and drops the value; any other failed read keeps the last value,
// which counts until it is admitsFresh old.
func (s *Supervisor) readAdmits(life context.Context) {
	for {
		mib, err := admit.AdmitsMiB(life, s.deps.Coreslot)
		s.mu.Lock()
		switch {
		case err == nil:
			s.admitsMiB, s.admitsAt = mib, s.deps.Clock.Now()
		case errors.Is(err, admit.ErrTooOld):
			s.admitsAt = time.Time{}
		}
		prs := s.projectList()
		s.mu.Unlock()
		for _, pr := range prs {
			pr.mu.Lock()
			g := pr.gate
			pr.mu.Unlock()
			if g != nil && errors.Is(err, admit.ErrTooOld) {
				g.TooOld(err)
			}
		}
		s.requestCapacity()
		select {
		case <-life.Done():
			return
		case <-s.deps.Clock.After(admitsEvery):
		}
	}
}

// free is the container slots a job could take now: the free slots, and no
// more than coreslot's admits_mib holds a container's share of while it is
// fresh. Without one it is the free slots, as on a Mac without coreslot.
func (s *Supervisor) free(slots *runner.Slots) int {
	n, per := slots.Free(), s.memoryPerJob()>>20
	s.mu.Lock()
	mib, at := s.admitsMiB, s.admitsAt
	s.mu.Unlock()
	if !at.IsZero() && s.deps.Clock.Now().Sub(at) < admitsFresh && per > 0 {
		n = min(n, int(mib/per))
	}
	return n
}

// Wake receives once the free container slots (free) have crossed 0, either
// way, so the heartbeat tells the other Macs soon (heartbeat.Config.Wake).
func (s *Supervisor) Wake() <-chan struct{} { return s.wake }

// capacities advertises every project's capacity on each request, until life
// ends. Every slot taken or given back requests it, so it also sees the free
// slots cross 0.
func (s *Supervisor) capacities(life context.Context) {
	s.mu.Lock()
	slots := s.slots
	s.mu.Unlock()
	free := s.free(slots) > 0
	for {
		select {
		case <-life.Done():
			return
		case <-s.capacity:
		}
		if now := s.free(slots) > 0; now != free {
			free = now
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
		s.mu.Lock()
		prs := s.projectList()
		s.mu.Unlock()
		for _, pr := range prs {
			pr.advertise()
		}
	}
}

// capacity is the slots pr could use now: the free slots of its class, within
// the cap on jobs, plus its runners and survivors, at most every slot. A
// docker project whose base builds can use no free slot: no clone of it
// starts until the build ends. A project a Mac earlier in its machine order
// holds back can use none (spill.go). It takes the supervisor's and the
// scaler's locks: never call it under pr.mu.
func (pr *project) capacity() int {
	if pr.spillHeld.Load() {
		return 0
	}
	own := 0
	if !pr.docker {
		own = pr.s.survivorsOf(pr.identity)
	}
	if sc := pr.getScaler(); sc != nil {
		own += len(sc.Held())
	}
	if pr.building.Load() {
		return min(own, pr.slots.Cap())
	}
	return min(pr.slots.Free()+own, pr.slots.Cap())
}

// advertise gives pr's listener its capacity, 0 while it drains.
func (pr *project) advertise() {
	c := pr.capacity()
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.listener == nil {
		return
	}
	if pr.draining {
		c = 0
	}
	if c != pr.advertised {
		pr.log.Debug("advertising the scale set's capacity", "max_runners", c)
		pr.advertised = c
	}
	pr.listener.SetMaxRunners(c)
}
