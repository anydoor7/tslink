package registry

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/duration"
)

// RoutePool is an owner-declared range of gateway ports that agents may lease
// as temporary routes. A lease can never widen what the pool allows: access
// rules, reachable targets and public exposure come only from here.
type RoutePool struct {
	Name string `json:"name"`
	// Generation increases on every change and is never reused, even when a
	// pool is removed and recreated under the same name.
	Generation         uint64              `json:"generation"`
	Ports              GatewayPorts        `json:"ports"`
	Targets            []string            `json:"targets"`
	Callers            []callerpolicy.Rule `json:"callers,omitempty"`
	Lessees            []string            `json:"lessees,omitempty"`
	MaxLeases          int                 `json:"max_leases"`
	MaxLeasesPerLessee int                 `json:"max_leases_per_lessee"`
	MaxTTL             string              `json:"max_ttl"`
	DefaultTTL         string              `json:"default_ttl"`
}

var (
	localPoolTarget  = regexp.MustCompile(`^local:([0-9]{1,5})(?:-([0-9]{1,5}))?$`)
	remotePoolTarget = regexp.MustCompile(`^remote:(tag:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?):([0-9]{1,5})(?:-([0-9]{1,5}))?$`)
)

func poolError(format string, args ...any) error {
	return CodedError{Code: CodeInvalidPolicy, Message: fmt.Sprintf(format, args...)}
}

func validatePools(g *GatewayConfig) error {
	if len(g.Pools) > callerpolicy.MaxPools {
		return poolError("at most %d route pools are allowed", callerpolicy.MaxPools)
	}
	names := map[string]bool{}
	ranges := []GatewayPorts{g.Ports}
	for _, pool := range g.Pools {
		if err := validatePool(pool); err != nil {
			return err
		}
		if names[pool.Name] {
			return poolError("duplicate route pool %q", pool.Name)
		}
		names[pool.Name] = true
		for _, other := range ranges {
			if pool.Ports.From <= other.To && other.From <= pool.Ports.To {
				return poolError("route pool %q ports overlap the gateway range or another pool", pool.Name)
			}
		}
		ranges = append(ranges, pool.Ports)
	}
	return nil
}

func validatePool(pool RoutePool) error {
	if !nameRegexp.MatchString(pool.Name) || len(pool.Name) > 63 {
		return poolError("invalid route pool name %q", pool.Name)
	}
	if pool.Generation == 0 {
		return poolError("route pool %q: generation must be positive", pool.Name)
	}
	p := pool.Ports
	if p.From < 1 || p.To > 65535 || p.From > p.To || p.To-p.From+1 > callerpolicy.MaxPoolPorts {
		return poolError("route pool %q: ports must be a range within 1-65535 of at most %d ports", pool.Name, callerpolicy.MaxPoolPorts)
	}
	for port := p.From; port <= p.To; port++ {
		if GatewayBadPort(port) {
			return poolError("route pool %q: port %d is blocked by browsers or reserved", pool.Name, port)
		}
	}
	if len(pool.Targets) == 0 || len(pool.Targets) > callerpolicy.MaxPoolTargets {
		return poolError("route pool %q: needs 1-%d targets", pool.Name, callerpolicy.MaxPoolTargets)
	}
	seen := map[string]bool{}
	for _, target := range pool.Targets {
		if err := validatePoolTarget(target); err != nil || seen[target] {
			return poolError("route pool %q: target %q must be local:<port>[-<port>] or remote:tag:<name>:<port>[-<port>], once each", pool.Name, target)
		}
		seen[target] = true
	}
	if err := callerpolicy.ValidateRules(pool.Callers); err != nil {
		return poolError("route pool %q: %v", pool.Name, err)
	}
	if len(pool.Lessees) > callerpolicy.MaxPoolLessees {
		return poolError("route pool %q: at most %d lessees", pool.Name, callerpolicy.MaxPoolLessees)
	}
	lessees := map[string]bool{}
	for _, lessee := range pool.Lessees {
		if err := callerpolicy.ValidateTagPrincipal(lessee); err != nil || lessees[lessee] {
			return poolError("route pool %q: lessee %q must be a tag principal, once each", pool.Name, lessee)
		}
		lessees[lessee] = true
	}
	size := p.To - p.From + 1
	if pool.MaxLeases < 1 || pool.MaxLeases > size {
		return poolError("route pool %q: max_leases must be between 1 and the pool size", pool.Name)
	}
	if pool.MaxLeasesPerLessee < 1 || pool.MaxLeasesPerLessee > pool.MaxLeases {
		return poolError("route pool %q: max_leases_per_lessee must be between 1 and max_leases", pool.Name)
	}
	maxTTL, err := duration.ParseRelative(pool.MaxTTL)
	if err != nil || maxTTL > callerpolicy.MaxLeaseTTL {
		return poolError("route pool %q: max_ttl must be a positive duration within the lease ceiling", pool.Name)
	}
	defaultTTL, err := duration.ParseRelative(pool.DefaultTTL)
	if err != nil || defaultTTL > maxTTL {
		return poolError("route pool %q: default_ttl must be a positive duration not above max_ttl", pool.Name)
	}
	return nil
}

func validatePoolTarget(target string) error {
	var from, to string
	if m := localPoolTarget.FindStringSubmatch(target); m != nil {
		from, to = m[1], m[2]
	} else if m := remotePoolTarget.FindStringSubmatch(target); m != nil {
		if len(m[1]) > maxTagLength {
			return fmt.Errorf("tag too long")
		}
		// A remote target always names its ports, so a lease can never
		// reach an arbitrary port on a host carrying the tag.
		from, to = m[2], m[3]
	} else {
		return fmt.Errorf("unrecognized target")
	}
	a, _ := strconv.Atoi(from)
	b := a
	if to != "" {
		b, _ = strconv.Atoi(to)
	}
	if a < 1 || b > 65535 || a > b || strings.HasPrefix(from, "0") || strings.HasPrefix(to, "0") {
		return fmt.Errorf("bad port range")
	}
	return nil
}
