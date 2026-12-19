package group

import (
	"fmt"
	"slices"
	"time"
)

// Policy limits automatic restarts for each ID in a sliding window.
type Policy struct {
	Limit   int
	Initial time.Duration
	Max     time.Duration
	Window  time.Duration
}

func (p Policy) delay(attempt int) time.Duration {
	d := p.Initial
	if d <= 0 {
		d = 100 * time.Millisecond
	}
	capDelay := p.Max
	if capDelay <= 0 {
		capDelay = 30 * time.Second
	}
	for i := 1; i < attempt; i++ {
		if d > capDelay/2 {
			return capDelay
		}
		d *= 2
	}
	return min(d, capDelay)
}

type retry struct {
	id    string
	spec  Spec
	timer *time.Timer
}

// The timer only sends an identity token. Run validates it against pending,
// so even a timer already firing when its server is removed is harmless.
func (g *Group) schedule(id string, spec Spec, cause error) error {
	p := *g.Restart
	if p.Window <= 0 {
		p.Window = time.Minute
	}
	if p.Limit == 0 {
		p.Limit = 5
	}
	now := time.Now()
	recent := slices.DeleteFunc(g.failures[id], func(at time.Time) bool { return now.Sub(at) >= p.Window })
	if len(recent) >= p.Limit {
		delete(g.failures, id)
		return fmt.Errorf("%s exhausted restart budget: %w", id, cause)
	}
	g.failures[id] = append(recent, now)
	ticket := &retry{id: id, spec: spec}
	g.pending[id] = ticket
	ticket.timer = time.AfterFunc(p.delay(len(recent)+1), func() {
		select {
		case g.retries <- ticket:
		case <-g.done:
		}
	})
	return nil
}

func (g *Group) forget(id string) {
	if ticket := g.pending[id]; ticket != nil {
		ticket.timer.Stop()
		delete(g.pending, id)
	}
	delete(g.failures, id)
}
