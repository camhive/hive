// Package pulse says whether the parts of the hive that keep it recording
// still move (#283, ADR-0018, amendment 2026-12-27). Each marks its steps; a
// part without one for Limit stands still. The answer waits for none of them:
// hive-updater restarts a hive by it.
package pulse

import (
	"slices"
	"sync"
	"time"
)

const (
	// Limit is how long a part may take for one step. The longest of a hive
	// that works is an engine that must be killed and started again, about a
	// minute.
	Limit = 5 * time.Minute
	// BusyLimit is Limit while a long task runs, and how long a task is an excuse:
	// it may be what hangs, or keep the hive busy for a day.
	BusyLimit = 30 * time.Minute
)

// Pulse is the hive's parts and its long tasks.
type Pulse struct {
	mu    sync.Mutex // held for a moment, never during a step or a task
	parts []*Part
	tasks []*task
}

// Part is one part that has to keep moving.
type Part struct {
	p    *Pulse
	name string
	last time.Time
}

type task struct {
	name  string
	began time.Time
}

// State is the hive's answer.
type State struct {
	Stalled string                   // the part that has stood still for longest; "" when all move
	For     time.Duration            // since its last step
	Busy    []string                 // the long tasks that have not run for longer than BusyLimit
	Ages    map[string]time.Duration // since the last step of each part
}

// New makes a Pulse without parts: it never stands still.
func New() *Pulse { return &Pulse{} }

// Part adds a part, whose first step is now.
func (p *Pulse) Part(name string) *Part {
	part := &Part{p: p, name: name, last: time.Now()}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.parts = append(p.parts, part)
	return part
}

// Step says that the part moves. Nothing happens on nil.
func (t *Part) Step() {
	if t == nil {
		return
	}
	t.p.mu.Lock()
	defer t.p.mu.Unlock()
	t.last = time.Now()
}

// Task says that a long task runs, until the function it returns is called.
func (p *Pulse) Task(name string) (end func()) {
	t := &task{name, time.Now()}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tasks = append(p.tasks, t)
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.tasks = slices.DeleteFunc(p.tasks, func(o *task) bool { return o == t })
	}
}

// State says how the hive is now.
func (p *Pulse) State() State {
	p.mu.Lock()
	defer p.mu.Unlock()
	var s State
	limit := Limit
	for _, t := range p.tasks {
		if time.Since(t.began) > BusyLimit {
			continue
		}
		s.Busy = append(s.Busy, t.name)
		limit = BusyLimit
	}
	slices.Sort(s.Busy)
	s.Busy = slices.Compact(s.Busy)
	s.Ages = make(map[string]time.Duration, len(p.parts))
	for _, t := range p.parts {
		d := time.Since(t.last)
		s.Ages[t.name] = d
		if d > limit && d > s.For {
			s.Stalled, s.For = t.name, d
		}
	}
	return s
}
