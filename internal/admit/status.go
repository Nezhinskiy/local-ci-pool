package admit

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os/exec"
	"time"
)

// statusTimeout bounds one `coreslot status --json` or `coreslot cancel`. A
// variable so tests can shorten it.
var statusTimeout = 5 * time.Second

// ErrTooOld is a status whose mem object has no admits_mib: a coreslot older
// than the pool needs. It latches every gate.
var ErrTooOld = errors.New("coreslot is too old: its status has no mem.admits_mib")

// Ticket is one entry of coreslot's queue: State is waiting, stalled or dead.
type Ticket struct{ ID, Label, State string }

type status struct {
	Mem *struct {
		AdmitsMiB *int64 `json:"admits_mib"`
	} `json:"mem"`
	Tickets []Ticket `json:"tickets"`
}

// readStatus runs `coreslot status --json` in the pool's environment, within
// statusTimeout.
func readStatus(ctx context.Context, coreslot string) (status, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, coreslot, "status", "--json").Output()
	var st status
	if err == nil {
		err = json.Unmarshal(out, &st)
	}
	return st, err
}

// AdmitsMiB is the need a new request would be admitted with now:
// mem.admits_mib. A mem object without it is ErrTooOld; a null mem, like a
// failed read, is any other error.
func AdmitsMiB(ctx context.Context, coreslot string) (int64, error) {
	st, err := readStatus(ctx, coreslot)
	switch {
	case err != nil:
		return 0, err
	case st.Mem == nil:
		return 0, errors.New("coreslot's status has no mem")
	case st.Mem.AdmitsMiB == nil:
		return 0, ErrTooOld
	}
	return *st.Mem.AdmitsMiB, nil
}

// Tickets is coreslot's queue.
func Tickets(ctx context.Context, coreslot string) ([]Ticket, error) {
	st, err := readStatus(ctx, coreslot)
	return st.Tickets, err
}

// sweep cancels, once each, the waiting tickets of the gate's label. Each
// cancelled request of a previous pool ends 75, which wakes nothing here.
func (g *Gate) sweep(ctx context.Context) {
	tickets, err := Tickets(ctx, g.cfg.Coreslot)
	if err != nil {
		g.log.Warn("reading coreslot's queue for a previous pool's requests", slog.String("error", err.Error()))
		return
	}
	for _, t := range tickets {
		if t.Label != g.cfg.Label || t.State != "waiting" {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, statusTimeout)
		err := exec.CommandContext(cctx, g.cfg.Coreslot, "cancel", t.ID).Run()
		cancel()
		g.log.Info("cancelled a previous pool's coreslot request", slog.String("ticket", t.ID), slog.Any("error", err))
	}
}
