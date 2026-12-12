package cloudlink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/core"
)

// Host is what the agent may ask of the daemon: the same operations the
// local control API offers. The isolated terminal runs separately.
type Host interface {
	Status(ctx context.Context) (any, error)
	CleanupPlan(ctx context.Context) ([]core.CleanupHost, error)
	Cleanup(ctx context.Context, items, del []string) ([]core.CleanupHost, error)
	MacCleanup(ctx context.Context, host string) (any, error)
	Drain(on bool) error
	KillRunner(ctx context.Context, name string) error
	ConfigSync(ctx context.Context) (any, error)
	GitHubLogin(ctx context.Context, prompt func(userCode string, expiresIn int) error) (string, error)
	Update(ctx context.Context, version string) (any, error)
}

// Tiers, from least to most dangerous. They match cleanup's classes.
const (
	TierRead    = "read"
	TierAuto    = core.CleanAuto
	TierReview  = core.CleanReview
	TierConfirm = core.CleanConfirm
)

var tierRank = map[string]int{TierRead: 0, TierAuto: 1, TierReview: 2, TierConfirm: 3}

// allowed says whether the host's cap (cloud.actions) lets a tier run:
// read-only allows reading, safe everything but the confirm tier, all
// everything.
func allowed(capability, tier string) bool {
	switch capability {
	case config.CloudReadOnly:
		return tier == TierRead
	case config.CloudAll:
		return true
	default: // safe
		return tierRank[tier] < tierRank[TierConfirm]
	}
}

// errRefused marks a command the host would not run; nothing changed.
var errRefused = errors.New("refused")

func refuse(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errRefused, fmt.Sprintf(format, a...))
}

// Action names.
const (
	ActReport        = "report" // send a report now
	ActTerminal      = "terminal.run"
	ActCleanupPlan   = "cleanup.plan" // dry run, every host
	ActCleanup       = "cleanup"      // run named cleanup items
	ActMacCleanup    = "mac.cleanup"  // the Mac's automatic pass now
	ActConfigSync    = "config.sync"  // check the linked config file now
	ActConfigPropose = "config.propose"
	ActGitHubLogin   = "github.login" // link this host via GitHub device flow
	ActDrain         = "drain"        // drain or undrain
	ActKillRunner    = "runner.kill"
	ActUpdate        = "update"
	ActSchedule      = "update.schedule"
)

type cleanupArgs struct {
	Items  []string `json:"items"`            // "host/id", from the plan
	Delete []string `json:"delete,omitempty"` // confirm items: the typed names
}

// run checks a verified command against the cap and runs it.
func (a *Agent) run(ctx context.Context, c Command, progress func(Progress) error) (any, error) {
	capability := a.capability()
	need := func(tier string) error {
		if !allowed(capability, tier) {
			return refuse("this host allows %q actions from Cloud (cloud.actions); %s needs the %s tier", capability, c.Action, tier)
		}
		return nil
	}
	args := func(v any) error {
		if len(c.Args) == 0 {
			return nil
		}
		dec := json.NewDecoder(strings.NewReader(c.Args))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			return refuse("bad arguments: %v", err)
		}
		return nil
	}
	switch c.Action {
	case ActReport:
		a.kick()
		return nil, nil
	case ActTerminal:
		if !a.terminalEnabled(capability) {
			return nil, refuse("terminal.run requires Linux, cloud.terminal and cloud.actions = all")
		}
		var in struct {
			Command string `json:"command"`
		}
		// Do not echo parser diagnostics or input in logs.
		if !json.Valid([]byte(c.Args)) || args(&in) != nil || len(in.Command) > 2048 ||
			strings.TrimSpace(in.Command) == "" || strings.ContainsRune(in.Command, 0) {
			return nil, refuse("expected a non-empty terminal command of at most 2048 bytes")
		}
		return a.runTerminal(ctx, in.Command)
	case ActCleanupPlan:
		plan, err := a.host().CleanupPlan(ctx)
		if err == nil {
			a.setPlan(plan)
			a.kick() // the dashboard is waiting for it
		}
		return plan, err
	case ActCleanup:
		var in cleanupArgs
		if err := args(&in); err != nil {
			return nil, err
		}
		if len(in.Items) == 0 {
			return nil, refuse("no items named")
		}
		// Every item must be in this host's own, fresh plan: its class
		// there, not the dashboard's word, decides the tier.
		plan, err := a.host().CleanupPlan(ctx)
		if err != nil {
			return nil, err
		}
		a.setPlan(plan)
		tier, err := itemsTier(plan, in.Items, in.Delete)
		if err != nil {
			return nil, err
		}
		if err := need(tier); err != nil {
			return nil, err
		}
		return a.cleanupSteps(ctx, c.ID, plan, in.Items, in.Delete, func(p Progress) {
			// Cleanup progress is best effort. Each update includes earlier steps.
			if err := progress(p); err != nil {
				a.Log.Debug("cloud: progress not sent", "id", p.CommandID, "error", err.Error())
			}
		})
	case ActMacCleanup:
		var in struct {
			Host string `json:"host,omitempty"`
		}
		if err := args(&in); err != nil {
			return nil, err
		}
		if err := need(TierAuto); err != nil {
			return nil, err
		}
		return a.host().MacCleanup(ctx, in.Host)
	case ActConfigSync:
		if err := need(TierAuto); err != nil {
			return nil, err
		}
		return a.host().ConfigSync(ctx)
	case ActConfigPropose:
		if err := need(TierReview); err != nil {
			return nil, err
		}
		if a.Propose == nil {
			return nil, refuse("config source unavailable")
		}
		var in configsync.Proposal
		if len(c.Args) > 4096 || !json.Valid([]byte(c.Args)) || args(&in) != nil || in.Source == "" || in.Commit == "" || len(in.Changes) == 0 {
			return nil, refuse("invalid config changes")
		}
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		pr, err := a.Propose(ctx, in)
		if err != nil {
			return nil, err
		}
		return map[string]any{"number": pr.Number, "url": pr.URL}, nil
	case ActGitHubLogin:
		if err := need(TierReview); err != nil {
			return nil, err
		}
		if c.Args != "" && strings.TrimSpace(c.Args) != "{}" {
			return nil, refuse("github.login takes no arguments")
		}
		login, err := a.host().GitHubLogin(ctx, func(userCode string, expiresIn int) error {
			return progress(Progress{CommandID: c.ID, UserCode: userCode, ExpiresIn: expiresIn})
		})
		if err != nil {
			return nil, err
		}
		return map[string]string{"login": login}, nil
	case ActDrain:
		var in struct {
			On bool `json:"on"`
		}
		if err := args(&in); err != nil {
			return nil, err
		}
		if err := need(TierReview); err != nil {
			return nil, err
		}
		return nil, a.host().Drain(in.On)
	case ActKillRunner:
		var in struct {
			Runner string `json:"runner"`
		}
		if err := args(&in); err != nil {
			return nil, err
		}
		if in.Runner == "" {
			return nil, refuse("no runner named")
		}
		if err := need(TierReview); err != nil {
			return nil, err
		}
		return nil, a.host().KillRunner(ctx, in.Runner)
	case ActSchedule:
		if err := need(TierReview); err != nil {
			return nil, err
		}
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		if err := args(&in); err != nil {
			return nil, err
		}
		if !json.Valid([]byte(c.Args)) || in.Enabled == nil || a.SetAutoUpdate == nil {
			return nil, refuse("daily update setting unavailable or missing")
		}
		if err := a.SetAutoUpdate(ctx, *in.Enabled); err != nil {
			a.kick() // A partially applied change needs a fresh report too.
			return nil, err
		}
		return nil, nil
	case ActUpdate:
		var in struct {
			Version string `json:"version"`
		}
		if err := args(&in); err != nil {
			return nil, err
		}
		if in.Version == "" {
			return nil, refuse("no version named")
		}
		if err := need(TierReview); err != nil {
			return nil, err
		}
		return a.host().Update(ctx, in.Version)
	default:
		return nil, refuse("unknown action %q", c.Action)
	}
}

// itemsTier finds each "host/id" in the plan and returns the highest class
// among them. A confirm item also needs its exact name in del.
func itemsTier(plan []core.CleanupHost, items, del []string) (string, error) {
	named := map[string]bool{}
	for _, n := range del {
		named[n] = true
	}
	tier := TierAuto
	for _, it := range items {
		host, id, ok := strings.Cut(it, "/")
		if !ok {
			return "", refuse("item %q: want host/id", it)
		}
		found := false
		for _, h := range plan {
			if h.Host != host {
				continue
			}
			for _, pi := range h.Items {
				if pi.ID != id {
					continue
				}
				found = true
				if tierRank[pi.Class] > tierRank[tier] {
					tier = pi.Class
				}
				if pi.Class == core.CleanConfirm && !named[pi.Name] {
					return "", refuse("%s cannot be undone: its name %q must be typed", it, pi.Name)
				}
			}
		}
		if !found {
			return "", refuse("%s is not in this host's cleanup plan", it)
		}
	}
	return tier, nil
}

// stepLines caps how many command lines one step keeps.
const stepLines = 300

// progressEvery is how often new command lines are sent while a step runs.
var progressEvery = time.Second

// cleanupSteps runs picked items one at a time, in the plan's order, and
// sends progress before each, at the end, and every progressEvery while
// a step logs commands. A failed item doesn't stop the rest; the first
// error is returned with every host's outcome.
func (a *Agent) cleanupSteps(ctx context.Context, id string, plan []core.CleanupHost, items, del []string, progress func(Progress)) ([]core.CleanupHost, error) {
	type step struct {
		key, label string
		bytes      int64
	}
	var steps []step
	for _, h := range plan {
		for _, it := range h.Items {
			key := h.Host + "/" + it.ID
			if slices.Contains(items, key) {
				steps = append(steps, step{key, it.Label, it.Bytes})
			}
		}
	}
	var mu sync.Mutex // guards p and dirty
	p := Progress{CommandID: id, Total: len(steps)}
	for _, s := range steps {
		p.TotalBytes += max(s.bytes, 0)
	}
	dirty, more := false, 0
	var sendMu sync.Mutex // one send at a time, in order
	send := func() {
		sendMu.Lock()
		defer sendMu.Unlock()
		mu.Lock()
		snap := p
		snap.Lines = slices.Clone(p.Lines)
		snap.Steps = slices.Clone(p.Steps)
		dirty = false
		mu.Unlock()
		progress(snap)
	}
	ctx = core.WithCmdLog(ctx, func(l string) {
		mu.Lock()
		defer mu.Unlock()
		if len(p.Lines) < stepLines {
			p.Lines = append(p.Lines, l)
		} else {
			more++
		}
		dirty = true
	})
	stop := make(chan struct{})
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		t := time.NewTicker(progressEvery)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				mu.Lock()
				d := dirty
				mu.Unlock()
				if d {
					send()
				}
			}
		}
	}()
	var out []core.CleanupHost
	var first error
	for _, s := range steps {
		if ctx.Err() != nil {
			break
		}
		mu.Lock()
		p.Current, p.Label, p.Lines, more = s.key, s.label, nil, 0
		mu.Unlock()
		send()
		hosts, err := a.host().Cleanup(ctx, []string{s.key}, del)
		st := ProgressStep{Item: s.key, Label: s.label}
		for _, h := range hosts {
			st.Freed += h.Freed
			st.Kept = append(st.Kept, h.Kept...)
			if h.Error != "" {
				st.Error = h.Error
			}
			out = mergeHost(out, h)
		}
		if err != nil {
			st.Error = err.Error()
			if first == nil {
				first = err
			}
		}
		mu.Lock()
		st.Lines = p.Lines
		if more > 0 {
			st.Lines = append(st.Lines, fmt.Sprintf("… and %d more", more))
		}
		p.Lines = nil
		p.Done++
		p.Bytes += max(s.bytes, 0)
		p.Freed += st.Freed
		p.Steps = append(p.Steps, st)
		mu.Unlock()
	}
	close(stop)
	<-flushed
	mu.Lock()
	p.Current, p.Label = "", ""
	mu.Unlock()
	send()
	if first == nil && ctx.Err() != nil {
		first = ctx.Err()
	}
	return out, first
}

// mergeHost folds one step's outcome into the outcome so far.
func mergeHost(out []core.CleanupHost, h core.CleanupHost) []core.CleanupHost {
	for i := range out {
		o := &out[i]
		if o.Host != h.Host {
			continue
		}
		o.Freed += h.Freed
		o.Done = append(o.Done, h.Done...)
		o.Kept = append(o.Kept, h.Kept...)
		o.Free, o.Size = h.Free, h.Size
		if h.Note != "" {
			o.Note = h.Note
		}
		if h.Error != "" {
			o.Error = strings.TrimPrefix(o.Error+"; "+h.Error, "; ")
		}
		return out
	}
	return append(out, h)
}

// replan sizes every host again after a cleanup and reports it now: the
// plan made before the cleanup still lists what it removed, and would stay
// on the dashboard until the next scheduled plan.
func (a *Agent) replan(ctx context.Context) {
	plan, err := a.host().CleanupPlan(ctx)
	if err != nil {
		a.Log.Debug("cloud: cleanup plan after cleanup failed", "error", err.Error())
		return
	}
	a.setPlan(plan)
	a.kick()
}
