package hostpool

import "github.com/orimovo/runner-warden/internal/core"

// repairReporter is a host that sets itself up and repairs itself.
type repairReporter interface{ Repairs() []core.Repair }

// Repairs is every host's self-setup steps, in config order.
func (p *Pool) Repairs() []core.Repair {
	var out []core.Repair
	for _, n := range p.order {
		if r, ok := p.hosts[n].(repairReporter); ok {
			out = append(out, r.Repairs()...)
		}
	}
	return out
}
