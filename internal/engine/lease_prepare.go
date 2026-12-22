package engine

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/Blackfire-AI/brigada/internal/caps"
)

// leasePass is one lease poll's transaction: its fixed gate inputs, the
// queue in dispatch order, and the state shared by the candidates of this
// call alone. The caller owns the transaction; no phase commits it.
type leasePass struct {
	e         *Engine
	tx        *sql.Tx
	owner     int64
	harnesses []string
	labels    []string
	now       time.Time
	nowStr    string
	epoch     int64

	queued  []*jobRow
	ordered []*jobRow

	usage      caps.Usage
	advertised int
	// reserved keeps, for this call alone, the layer instances a
	// foreman turn this runner could take is held at.
	reserved capReservation

	pausedEngine   bool
	pausedProjects map[int64]bool
	ownerRetro     *bool // whether owner advertises retro, read once when a retro's job asks
}

// prepareTx applies the dispatch hold and reads the queue and the gate's
// fixed inputs in their lease order.
func (p *leasePass) prepareTx() (bool, error) {
	e, tx, now := p.e, p.tx, p.now
	// After a recover nothing is leased until one lease-expiry window has
	// passed (§6.4); the jobs wait queued, the sweep above has already
	// requeued the leases the lost store held.
	if held, err := e.dispatchHeldTx(tx, now); err != nil {
		return false, err
	} else if held {
		return true, nil
	}
	epoch, err := epochTx(tx)
	if err != nil {
		return false, err
	}
	p.epoch = epoch
	if err := p.readQueueTx(); err != nil {
		return false, err
	}
	if err := p.readGateTx(); err != nil {
		return false, err
	}
	return false, nil
}

// readQueueTx reads every candidate before another statement runs on the
// transaction, closing the rows before the gate reads begin.
func (p *leasePass) readQueueTx() error {
	// A job queued for later (§3, §4.2) is invisible to leasing until its
	// not-before time arrives; the sweep's TTL and the wake's live-job
	// check still see it queued, so it keeps its place in line.
	rows, err := p.tx.Query(`SELECT `+jobColumns+` FROM jobs
		WHERE status = 'queued' AND (not_before IS NULL OR not_before <= ?) ORDER BY id`, fmtTime(p.now))
	if err != nil {
		return fmt.Errorf("list queued jobs: %w", err)
	}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return fmt.Errorf("list queued jobs: %w", err)
		}
		p.queued = append(p.queued, j)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list queued jobs: %w", err)
	}
	rows.Close()
	return nil
}

// readGateTx reads the fixed capacity and pause inputs and puts foreman
// turns ahead of the task jobs without changing either group's id order.
func (p *leasePass) readGateTx() error {
	tx := p.tx
	// The gate's two fixed inputs (§8.1): the live jobs counted per
	// layer, built once — a lease below adds to it, so a later decision
	// in this same call sees the slot it took — and the cap this runner
	// advertised, folded with the config's by caps.RunnerCap.
	usage, err := capsUsageTx(tx)
	if err != nil {
		return err
	}
	p.usage = usage
	if err := tx.QueryRow("SELECT COALESCE((SELECT max_parallel FROM runners WHERE id = ?), 0)", p.owner).Scan(&p.advertised); err != nil {
		return fmt.Errorf("read runner %d: %w", p.owner, err)
	}

	// The foreman is never starved (§8.1): a pending foreman turn
	// outranks every queued task job, so the poll walks the queue with
	// turns first — oldest first within each group, the order the query
	// already read. Task jobs among themselves keep their oldest-first
	// order, and a queue with no turn in it is walked exactly as
	// before.
	p.ordered = make([]*jobRow, 0, len(p.queued))
	for _, j := range p.queued {
		if j.Kind == KindForeman {
			p.ordered = append(p.ordered, j)
		}
	}
	for _, j := range p.queued {
		if j.Kind != KindForeman {
			p.ordered = append(p.ordered, j)
		}
	}

	// The dispatch pause (§8.3): a job is paused when its project or the
	// engine is, and the lease hands out nothing of a paused scope — the
	// walk skips it whole, so the jobs wait queued and a runner polling is
	// offered the rest.
	pausedEngine, pausedProjects, err := livePausesTx(tx)
	if err != nil {
		return err
	}
	p.pausedEngine, p.pausedProjects = pausedEngine, pausedProjects
	p.nowStr = fmtTime(p.now)
	return nil
}
