package engine

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/Blackfire-AI/brigada/internal/caps"
)

// CapacitySnapshot is the foreman's capacity view (§4.5, §12.2): a
// read-only copy of what the dispatcher would see right now. Agents
// carries one entry per advertised agent — its effective cap and the
// layer that sets it, the jobs running on it, its quota state and its
// cost weight and tier. Layers carries one entry per cap layer — every runner,
// every account, every capped model, every active plan of the project,
// and global — with the layer's cap, its use and its queue depth. No
// percent-of-window quota figure is part of it: nothing reads one
// (§12.2).
type CapacitySnapshot struct {
	Agents []CapacityAgent `json:"agents"`
	Layers []CapacityLayer `json:"layers"`
	// Headroom lists the accounts reserved for a foreman (§8.2), one
	// per project and account; empty when no project has one or the
	// rule is off.
	Headroom []CapacityHeadroom `json:"headroom,omitempty"`
	// Pins lists every queued job pinned to one agent (jobs.require_agent)
	// whether or not a cap holds it, scoped to the project like the plan
	// layer: a pin on an agent that can never take the job (issue #195)
	// is an unmet placement with no cap-hold stamp, so it cannot be read
	// off the layers' queue depths. Empty when no queued job is pinned.
	Pins []CapacityPin `json:"pins,omitempty"`
	// Pauses lists the dispatch pauses that stand (§8.3), as the status
	// carries them (LivePause): scope, start, origin, the jobs still
	// draining and the queued jobs each holds, scoped to the project
	// like the plan layer. A paused scope's queued jobs are counted
	// there, never in a layer's queue depth.
	Pauses []LivePause `json:"pauses,omitempty"`
}

// The states a pin's snapshot entry carries: whether the pinned agent can
// take the job. A pin is capped at 0 when the cap layer that shuts the
// job's kind out of the agent is exactly 0 — the model cap does not
// count for a foreman job (§8.1).
const (
	PinReady        = quotaReady
	PinCooling      = quotaCooling
	PinBroken       = quotaBroken
	PinCappedAtZero = "capped_at_0"
)

// CapacityPin is one queued job pinned to an agent as capacity reports
// it (§12.2, issue #195). HeldLayer and HeldKey are the job's cap-hold
// stamp, empty when no cap holds it. State says whether the pin can
// place: ready, cooling (with CoolingUntil, the store's UTC text),
// broken, or capped_at_0.
type CapacityPin struct {
	JobID        int64  `json:"job_id"`
	Kind         string `json:"kind"`
	TaskID       int64  `json:"task_id,omitempty"`
	AgentID      int64  `json:"agent_id"`
	Harness      string `json:"harness"`
	Model        string `json:"model"`
	HeldLayer    string `json:"held_layer,omitempty"`
	HeldKey      string `json:"held_key,omitempty"`
	State        string `json:"state"`
	CoolingModel string `json:"cooling_model,omitempty"`
	CoolingUntil string `json:"cooling_until,omitempty"`
}

// CapacityHeadroom is one reserved account as capacity reports it
// (§8.2): the foreman's account of a project and the cap task workers
// see on it — one lower than the account's cap, never below 0. An
// uncapped account has no slot to reserve and is not listed.
type CapacityHeadroom struct {
	ProjectID int64  `json:"project_id"`
	Account   string `json:"account"`
	Cap       *int   `json:"cap"`
}

// CapacityAgent is one advertised agent as capacity reports it
// (§12.2).
type CapacityAgent struct {
	ID       int64  `json:"id"`
	RunnerID int64  `json:"runner_id"`
	Harness  string `json:"harness"`
	Model    string `json:"model"`
	Tier     string `json:"tier"`
	// Effort is the agent's configured reasoning effort from its runner's
	// --agent effort=, or "default" when none is set.
	Effort  string `json:"effort"`
	Account string `json:"account"`
	// QuotaScope is the pool whose limit cools the agent; empty when it
	// shares its quota with its account only.
	QuotaScope string `json:"quota_scope,omitempty"`
	// Cap is the effective cap — the smallest of the runner, account
	// and model caps on the agent's path — and CapLayer names the
	// layer that sets it (the caps package's layer names, or "none").
	// A nil Cap means no layer caps the agent; a Cap of 0 means capped
	// at nothing, which is different from not capped (§8.1).
	Cap      *int   `json:"cap"`
	CapLayer string `json:"cap_layer"`
	// Running counts the jobs on the agent — leased or running, the
	// ones that recorded it. A queued job holds no agent and never
	// counts (§12.2).
	Running int `json:"running"`
	// Quota is the agent's quota state (§8): ready, cooling — with
	// CoolingUntil, the store's UTC text — or broken. Broken wins over
	// cooling: a broken agent takes nothing whatever its cooling says.
	Quota        string `json:"quota"`
	CoolingModel string `json:"cooling_model,omitempty"`
	CoolingUntil string `json:"cooling_until,omitempty"`
	// Cost is the agent's cost weight (§8.1): the configured weight of
	// its (harness, model) pair, else the tier's default weight (light 1,
	// standard 2, heavy 3).
	Cost int `json:"cost"`
	// Tools is a claude worker agent's shell scope as its runner
	// advertised it (§5.2): Claude Code patterns joined by "+", or
	// "none". Empty for a harness brigada does not scope.
	Tools string `json:"tools,omitempty"`
	// Permission is the agent's resolved permission= as its runner
	// advertised it (§5.2). It is the agent's scope when Tools is empty.
	Permission string `json:"permission,omitempty"`
}

// CapacityLayer is one cap layer's row as capacity reports it (§12.2):
// exactly one of RunnerID, Account, Model and PlanID names the
// instance, and all stay zero — empty — for the global layer.
type CapacityLayer struct {
	Layer string `json:"layer"` // the caps package's layer names: runner, account, model, plan, global
	// RunnerID names a runner layer's instance, Account an account's,
	// Model a capped model's and PlanID an active plan's.
	RunnerID int64  `json:"runner_id,omitempty"`
	Account  string `json:"account,omitempty"`
	Model    string `json:"model,omitempty"`
	PlanID   int64  `json:"plan_id,omitempty"`
	// Cap is the instance's cap; nil means the layer is not capped. A
	// runner entry carries the folded cap — the smaller of the
	// config's and the one the runner advertised (§8.1).
	Cap *int `json:"cap"`
	// Use counts the live jobs through the instance; Queue counts the
	// queued jobs the instance holds (§12.2).
	Use   int `json:"use"`
	Queue int `json:"queue"`
}

// The quota states an agent's snapshot entry carries (§8), and the
// cap-layer name that says no layer caps the agent at all.
const (
	quotaReady   = "ready"
	quotaCooling = "cooling"
	quotaBroken  = "broken"

	capLayerNone = "none"
)

// Capacity reads the capacity snapshot (§12.2) in one read-only
// transaction: a copy of what the dispatcher would see, never a state
// change. projectID limits the plan layer to that project's active
// plans — the foreman's own project is what its token scopes it to
// (§12.1) — while 0 lists every active plan, for a caller that is not
// one project's foreman.
func (e *Engine) Capacity(ctx context.Context, projectID int64) (CapacitySnapshot, error) {
	var snap CapacitySnapshot
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		var err error
		snap, err = capacityTx(tx, e.cfg, projectID, e.cfg.Now())
		return err
	})
	if err != nil {
		return CapacitySnapshot{}, fmt.Errorf("read capacity: %w", err)
	}
	return snap, nil
}

// capacityAgent is one agents row as the snapshot reads it.
type capacityAgent struct {
	id, runner      int64
	harness, model  string
	account, health string
	quotaScope      string
	coolingModel    string
	coolingUntil    string
	tools           string
	permission      string
	effort          string
}

// capacityTx builds the capacity snapshot (§12.2) inside the caller's
// transaction. The layers' use counts come from the caps model's own
// usage view (§8.1); their queue depths come from the cap-hold stamps
// the lease gate leaves on queued jobs (§8.1).
func capacityTx(tx *sql.Tx, cfg Config, projectID int64, now time.Time) (CapacitySnapshot, error) {
	usage, err := capsUsageTx(tx)
	if err != nil {
		return CapacitySnapshot{}, err
	}

	// The runner rows: each runner gets a layer entry with the folded
	// cap, and each agent's effective cap starts from its runner's.
	runnerCaps := map[int64]*int{}
	rows, err := tx.Query("SELECT id, max_parallel FROM runners ORDER BY id")
	if err != nil {
		return CapacitySnapshot{}, fmt.Errorf("list runners: %w", err)
	}
	for rows.Next() {
		var id int64
		var advertised int
		if err := rows.Scan(&id, &advertised); err != nil {
			rows.Close()
			return CapacitySnapshot{}, fmt.Errorf("list runners: %w", err)
		}
		runnerCaps[id] = cfg.Caps.RunnerCap(advertised)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return CapacitySnapshot{}, fmt.Errorf("list runners: %w", err)
	}
	rows.Close()

	agents := []capacityAgent{}
	rows, err = tx.Query(`SELECT id, runner_id, harness, model, account, quota_scope, health, cooling_model, COALESCE(cooling_until, ''), tools, permission, effort
		FROM agents ORDER BY id`)
	if err != nil {
		return CapacitySnapshot{}, fmt.Errorf("list agents: %w", err)
	}
	for rows.Next() {
		var a capacityAgent
		if err := rows.Scan(&a.id, &a.runner, &a.harness, &a.model, &a.account, &a.quotaScope, &a.health, &a.coolingModel, &a.coolingUntil, &a.tools, &a.permission, &a.effort); err != nil {
			rows.Close()
			return CapacitySnapshot{}, fmt.Errorf("list agents: %w", err)
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return CapacitySnapshot{}, fmt.Errorf("list agents: %w", err)
	}
	rows.Close()

	// The live jobs each agent carries: leased or running, the ones
	// that recorded an agent when they took their lease.
	running := map[int64]int{}
	rows, err = tx.Query(`SELECT agent_id, COUNT(*) FROM jobs
		WHERE status IN ('leased', 'running') AND agent_id IS NOT NULL GROUP BY agent_id`)
	if err != nil {
		return CapacitySnapshot{}, fmt.Errorf("count jobs per agent: %w", err)
	}
	for rows.Next() {
		var agent, n int64
		if err := rows.Scan(&agent, &n); err != nil {
			rows.Close()
			return CapacitySnapshot{}, fmt.Errorf("count jobs per agent: %w", err)
		}
		running[agent] = int(n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return CapacitySnapshot{}, fmt.Errorf("count jobs per agent: %w", err)
	}
	rows.Close()

	// The queued jobs a layer holds (§8.1), attributed to their layer
	// instances by the cap_held_key stamp the lease gate wrote when the
	// hold happened (§12.2) — the polling runner's id, the account label,
	// the model name or the plan id. The stamp is exact: the snapshot
	// never guesses the instance from the harness, so a hold credits the
	// runner, account or model that actually had no room. A plan hold
	// stamped before the key column existed falls back to the plan its
	// task names; a hold with no instance to name — global — counts at
	// the global layer alone. A queued job of a paused scope waits for
	// the resume, not for a slot (§8.3): the pause counts it, whatever
	// hold it was stamped with, and no layer's queue does.
	type hold struct {
		layer, key string
		plan       int64 // the task's plan: the fallback for a plan hold without a key
	}
	held, err := tx.Query(`SELECT COALESCE(j.cap_held_layer, ''), COALESCE(j.cap_held_key, ''), COALESCE(t.plan_id, 0)
		FROM jobs j LEFT JOIN tasks t ON t.id = j.task_id
		WHERE j.status = 'queued' AND j.cap_held_layer IS NOT NULL AND NOT ` + heldByPauseSQL("j") + ` ORDER BY j.id`)
	if err != nil {
		return CapacitySnapshot{}, fmt.Errorf("list held jobs: %w", err)
	}
	var holds []hold
	for held.Next() {
		var h hold
		if err := held.Scan(&h.layer, &h.key, &h.plan); err != nil {
			held.Close()
			return CapacitySnapshot{}, fmt.Errorf("list held jobs: %w", err)
		}
		holds = append(holds, h)
	}
	if err := held.Err(); err != nil {
		held.Close()
		return CapacitySnapshot{}, fmt.Errorf("list held jobs: %w", err)
	}
	held.Close()
	queueRunner := map[int64]int{}
	queueAccount := map[string]int{}
	queueModel := map[string]int{}
	queuePlan := map[int64]int{}
	queueGlobal := 0
	for _, h := range holds {
		switch h.layer {
		case caps.LayerRunner:
			id, err := strconv.ParseInt(h.key, 10, 64)
			if err != nil {
				continue // a hold without its instance names nobody
			}
			queueRunner[id]++
		case caps.LayerAccount:
			queueAccount[h.key]++
		case caps.LayerModel:
			queueModel[h.key]++
		case caps.LayerPlan:
			plan, err := strconv.ParseInt(h.key, 10, 64)
			if err != nil {
				plan = h.plan
			}
			if plan != 0 {
				queuePlan[plan]++
			}
		case caps.LayerGlobal:
			queueGlobal++
		}
	}

	snap := CapacitySnapshot{Agents: []CapacityAgent{}, Layers: []CapacityLayer{}}
	nowStr := fmtTime(now)

	// Agents, in id order: the effective cap and its layer, then the
	// quota state and the cost weight.
	for _, a := range agents {
		cap, layer := effectiveCap(cfg.Caps, runnerCaps[a.runner], a.account, a.model)
		quota, coolingUntil := quotaState(a.health, a.coolingUntil, nowStr)
		coolingModel := a.coolingModel
		if quota != quotaCooling {
			coolingModel = ""
		}
		effort := a.effort
		if effort == "" {
			effort = "default"
		}
		snap.Agents = append(snap.Agents, CapacityAgent{
			Effort:       effort,
			ID:           a.id,
			RunnerID:     a.runner,
			Harness:      a.harness,
			Model:        a.model,
			Tier:         cfg.Caps.TierOf(a.harness, a.model),
			Account:      a.account,
			QuotaScope:   a.quotaScope,
			Cap:          cap,
			CapLayer:     layer,
			Running:      running[a.id],
			Quota:        quota,
			CoolingModel: coolingModel,
			CoolingUntil: coolingUntil,
			Cost:         cfg.Caps.CostOf(a.harness, a.model),
			Tools:        a.tools,
			Permission:   a.permission,
		})
	}

	// The runner layer: one entry per registered runner, in id order.
	runnerIDs := make([]int64, 0, len(runnerCaps))
	for id := range runnerCaps {
		runnerIDs = append(runnerIDs, id)
	}
	sort.Slice(runnerIDs, func(i, j int) bool { return runnerIDs[i] < runnerIDs[j] })
	for _, id := range runnerIDs {
		snap.Layers = append(snap.Layers, CapacityLayer{
			Layer: caps.LayerRunner, RunnerID: id,
			Cap: runnerCaps[id], Use: usage.Runner[id], Queue: queueRunner[id],
		})
	}

	// The account layer: one entry per account in play — every account
	// an agent advertises, plus every account the config caps, so a
	// configured cap on an idle account still shows.
	accountSet := map[string]bool{}
	for _, a := range agents {
		accountSet[a.account] = true
	}
	for account := range cfg.Caps.Account {
		accountSet[account] = true
	}
	accounts := make([]string, 0, len(accountSet))
	for account := range accountSet {
		accounts = append(accounts, account)
	}
	sort.Strings(accounts)
	for _, account := range accounts {
		snap.Layers = append(snap.Layers, CapacityLayer{
			Layer: caps.LayerAccount, Account: account,
			Cap: accountCap(cfg.Caps, account), Use: usage.Account[account], Queue: queueAccount[account],
		})
	}

	// The model layer: one entry per capped model (§12.2), sorted so
	// the snapshot's order stays deterministic whatever the config's
	// map order was.
	models := make([]string, 0, len(cfg.Caps.Model))
	for model := range cfg.Caps.Model {
		models = append(models, model)
	}
	sort.Strings(models)
	for _, model := range models {
		snap.Layers = append(snap.Layers, CapacityLayer{
			Layer: caps.LayerModel, Model: model,
			Cap: modelCap(cfg.Caps, model), Use: usage.Model[model], Queue: queueModel[model],
		})
	}

	// The plan layer: one entry per active plan of the project — 0
	// means every project's. A draft or finished plan holds no tasks
	// and earns no entry; neither does a plan parked at needs_foreman
	// (§6.2), which queues no work while it waits for the foreman's
	// answer.
	planQuery := "SELECT id FROM plans WHERE state = 'active'"
	var args []any
	if projectID != 0 {
		planQuery += " AND project_id = ?"
		args = append(args, projectID)
	}
	planQuery += " ORDER BY id"
	rows, err = tx.Query(planQuery, args...)
	if err != nil {
		return CapacitySnapshot{}, fmt.Errorf("list active plans: %w", err)
	}
	var planIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return CapacitySnapshot{}, fmt.Errorf("list active plans: %w", err)
		}
		planIDs = append(planIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return CapacitySnapshot{}, fmt.Errorf("list active plans: %w", err)
	}
	rows.Close()
	for _, id := range planIDs {
		snap.Layers = append(snap.Layers, CapacityLayer{
			Layer: caps.LayerPlan, PlanID: id,
			Cap: cfg.Caps.Plan, Use: usage.Plan[id], Queue: queuePlan[id],
		})
	}

	// The global layer, last like in Room's report order (§8.1).
	snap.Layers = append(snap.Layers, CapacityLayer{
		Layer: caps.LayerGlobal,
		Cap:   cfg.Caps.Global, Use: usage.Global, Queue: queueGlobal,
	})

	// The reserved accounts (§8.2): per project, the foreman's accounts
	// and the cap task workers see on each.
	if !cfg.Caps.NoHeadroom {
		hq := "SELECT id FROM projects WHERE archived_at IS NULL AND foreman_harness <> ''"
		var hargs []any
		if projectID != 0 {
			hq += " AND id = ?"
			hargs = append(hargs, projectID)
		}
		rows, err = tx.Query(hq+" ORDER BY id", hargs...)
		if err != nil {
			return CapacitySnapshot{}, fmt.Errorf("list foreman projects: %w", err)
		}
		var projects []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return CapacitySnapshot{}, fmt.Errorf("list foreman projects: %w", err)
			}
			projects = append(projects, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return CapacitySnapshot{}, fmt.Errorf("list foreman projects: %w", err)
		}
		rows.Close()
		for _, id := range projects {
			accounts, err := foremanAccountsTx(tx, id)
			if err != nil {
				return CapacitySnapshot{}, err
			}
			for _, account := range accounts {
				v, ok := cfg.Caps.Account[account]
				if !ok {
					continue // an uncapped account has no slot to reserve
				}
				eff := caps.HeadroomCap(v)
				snap.Headroom = append(snap.Headroom, CapacityHeadroom{ProjectID: id, Account: account, Cap: &eff})
			}
		}
	}

	// The pinned queued jobs, held or not, scoped like the plan layer. A
	// pin whose agent row cannot be found is skipped: the foreign key
	// nulls a deleted agent's pins, so this is only a defensive guard.
	pinQuery := `SELECT j.id, j.kind, COALESCE(j.task_id, 0), j.require_agent,
			COALESCE(j.cap_held_layer, ''), COALESCE(j.cap_held_key, ''), COALESCE(j.project_id, 0)
		FROM jobs j WHERE j.status = 'queued' AND j.require_agent IS NOT NULL`
	var pargs []any
	if projectID != 0 {
		pinQuery += " AND j.project_id = ?"
		pargs = append(pargs, projectID)
	}
	rows, err = tx.Query(pinQuery+" ORDER BY j.id", pargs...)
	if err != nil {
		return CapacitySnapshot{}, fmt.Errorf("list pinned jobs: %w", err)
	}
	type pinnedJob struct {
		pin     CapacityPin
		project int64
	}
	var pinned []pinnedJob
	for rows.Next() {
		var pj pinnedJob
		if err := rows.Scan(&pj.pin.JobID, &pj.pin.Kind, &pj.pin.TaskID, &pj.pin.AgentID, &pj.pin.HeldLayer, &pj.pin.HeldKey, &pj.project); err != nil {
			rows.Close()
			return CapacitySnapshot{}, fmt.Errorf("list pinned jobs: %w", err)
		}
		pinned = append(pinned, pj)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return CapacitySnapshot{}, fmt.Errorf("list pinned jobs: %w", err)
	}
	rows.Close()
	byID := make(map[int64]capacityAgent, len(agents))
	for _, a := range agents {
		byID[a.id] = a
	}
	// The foreman accounts per project, resolved once each as the headroom
	// loop above does: a pin on a headroom-zeroed agent reads capped_at_0,
	// matching the sweep's park reason. A foreman-kind pin is unaffected.
	foremanByProject := map[int64]map[string]bool{}
	for _, pj := range pinned {
		p := pj.pin
		a, ok := byID[p.AgentID]
		if !ok {
			continue
		}
		p.Harness, p.Model = a.harness, a.model
		quota, until := quotaState(a.health, a.coolingUntil, nowStr)
		foreman, ok := foremanByProject[pj.project]
		if !ok {
			foreman, err = foremanAccountSetTx(tx, cfg.Caps, pj.project)
			if err != nil {
				return CapacitySnapshot{}, err
			}
			foremanByProject[pj.project] = foreman
		}
		switch {
		case zeroCapLayer(cfg.Caps, foreman, Kind(p.Kind), a.account, a.model) != "":
			p.State = PinCappedAtZero
		case quota == quotaBroken:
			p.State = PinBroken
		case quota == quotaCooling:
			p.State, p.CoolingModel, p.CoolingUntil = PinCooling, a.coolingModel, until
		default:
			p.State = PinReady
		}
		snap.Pins = append(snap.Pins, p)
	}

	// The pauses that stand (§8.3), scoped like the status: the engine's
	// and the project's own, with the jobs each still drains.
	if snap.Pauses, err = livePausesViewTx(tx, projectID); err != nil {
		return CapacitySnapshot{}, err
	}
	return snap, nil
}

// quotaState reads an agent's quota state (§8): broken wins over
// cooling — a broken agent takes nothing whatever its cooling says —
// and a cooling deadline at or before now has lapsed, so the agent is
// ready. The timestamps are the store's fixed-width UTC text, so the
// comparison is lexicographic.
func quotaState(health, coolingUntil, nowStr string) (quota, until string) {
	if health == quotaBroken {
		return quotaBroken, ""
	}
	if coolingUntil > nowStr {
		return quotaCooling, coolingUntil
	}
	return quotaReady, ""
}

// effectiveCap is the smallest cap on an agent's path — its runner's
// folded cap, its account's and its model's (§8.1) — and the layer
// that sets it, "none" when no layer caps the agent. Ties keep the
// outermost layer, the runner before the account before the model,
// the order Room reports layers in. A nil cap with "none" means
// uncapped; a cap of 0 means capped at nothing (§8.1).
func effectiveCap(limits caps.Limits, runnerCap *int, account, model string) (*int, string) {
	best, layer := runnerCap, caps.LayerRunner
	consider := func(v int, l string) {
		if best == nil || v < *best {
			best, layer = &v, l
		}
	}
	if v, ok := limits.Account[account]; ok {
		consider(v, caps.LayerAccount)
	}
	if v, ok := limits.Model[model]; ok {
		consider(v, caps.LayerModel)
	}
	if best == nil {
		return nil, capLayerNone
	}
	return best, layer
}

// accountCap is the configured cap of one account layer, nil when the
// config does not cap it at all.
func accountCap(limits caps.Limits, account string) *int {
	if v, ok := limits.Account[account]; ok {
		return &v
	}
	return nil
}

// modelCap is the configured cap of one model layer, nil when the
// config does not cap it (the only models that earn a layer entry).
func modelCap(limits caps.Limits, model string) *int {
	if v, ok := limits.Model[model]; ok {
		return &v
	}
	return nil
}
