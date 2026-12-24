package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A program that asks for port 0 gets one from a range of the kernel, also if it belongs to a
// site: programs that connect to others need that, see GuardPorts. If the target of a proxy on
// this server has a port of that range, a site can collect ports until it has that one while
// the application is being started again, and gets the requests of the other site. So the
// panel accepts no such target any more. Sites that have one go on, and their port is reserved:
// the kernel then only gives it to a program that asks for this very number.
const (
	portRange     = "/proc/sys/net/ipv4/ip_local_port_range" // also for IPv6
	reservedPorts = "/proc/sys/net/ipv4/ip_local_reserved_ports"

	// reserveEvery is how often ReserveTargets looks: "sysctl --system", which any package
	// can run, brings back the value of the owner if there is one.
	reserveEvery = 5 * time.Minute
)

// targetLookup is how long the names of targets may take to be looked up. Replaced by tests.
var targetLookup = time.Second

// localRange returns the first and the last port that the kernel chooses by itself, or zeros if
// it does not tell.
func (a *Agent) localRange() (first, last int, err error) {
	data, err := os.ReadFile(a.at(portRange))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Sscan(string(data), &first, &last); err != nil {
		return 0, 0, fmt.Errorf("%s: %w", portRange, err)
	}
	return first, last, nil
}

// leadsHere reports whether a host is this server. A name is looked up. If nobody knows where it
// leads, it does not count, and neither does what its owner changes later.
func (a *Agent) leadsHere(ctx context.Context, host string) (bool, error) {
	addresses := []netip.Addr{}
	if ip, err := netip.ParseAddr(host); err == nil {
		addresses = append(addresses, ip)
	} else if host == "localhost" {
		return true, nil
	} else {
		ctx, cancel := context.WithTimeout(ctx, targetLookup)
		defer cancel()
		if addresses, err = a.lookup(ctx, host); err != nil {
			slog.Info("cannot look up the target of a proxy", "name", host, "error", err)
			return false, nil
		}
	}
	own, err := a.interfaces()
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(addresses, func(ip netip.Addr) bool {
		ip = ip.Unmap()
		// Nobody has the unspecified one: it leads to the server itself.
		return ip.IsLoopback() || ip.IsUnspecified() || slices.Contains(own, ip)
	}), nil
}

// loosePort returns the port of a target if it is on this server and one that the kernel gives
// to anybody, and otherwise 0.
func (a *Agent) loosePort(ctx context.Context, target ident.ProxyTarget) (port, first, last int, err error) {
	if first, last, err = a.localRange(); err != nil {
		return 0, 0, 0, err
	}
	_, address, _ := strings.Cut(target.String(), "://")
	i := strings.LastIndex(address, ":")
	if port, err = strconv.Atoi(address[i+1:]); err != nil {
		return 0, 0, 0, err
	}
	if port < first || port > last { // most of them, for which nothing has to be looked up
		return 0, first, last, nil
	}
	here, err := a.leadsHere(ctx, strings.Trim(address[:i], "[]"))
	if err != nil || !here {
		return 0, first, last, err
	}
	return port, first, last, nil
}

// betterPort says which ports a local application can have.
func betterPort(first, last int) string {
	if first > 1024 {
		return fmt.Sprintf("a port below %d", first)
	}
	return fmt.Sprintf("a port outside of %d to %d", first, last)
}

// checkTarget implements api.OpSiteCheckTarget.
func (a *Agent) checkTarget(ctx context.Context, req api.SiteTarget, _ rpc.Progress) (api.TargetVerdict, error) {
	port, first, last, err := a.loosePort(ctx, req.Target)
	if err != nil || port == 0 {
		return api.TargetVerdict{}, err
	}
	return api.TargetVerdict{Refusal: fmt.Sprintf("port %d of this server is one of those that the system also gives to programs which ask for any (%d to %d), those of other sites included. "+
		"While the application is not running, one of them could take its place and get all requests, passwords included. Let the application use %s", port, first, last, betterPort(first, last))}, nil
}

// refuseTarget returns why a spec cannot have its target. One that the site has already stays:
// it works, and looseTarget says what is wrong with it.
func (a *Agent) refuseTarget(ctx context.Context, spec api.SiteSpec, present *api.SiteSpec) error {
	if spec.Proxy == nil || present != nil && present.Proxy != nil && *present.Proxy == *spec.Proxy {
		return nil
	}
	verdict, err := a.checkTarget(ctx, api.SiteTarget{Target: *spec.Proxy}, nil)
	if err == nil && verdict.Refusal != "" {
		err = rpc.Conflict("the target of the proxy was refused: " + verdict.Refusal)
	}
	return err
}

// looseTarget warns about the target of a site from before those were refused, or returns "".
func (a *Agent) looseTarget(ctx context.Context, spec api.SiteSpec) (string, error) {
	if spec.Proxy == nil {
		return "", nil
	}
	port, first, last, err := a.loosePort(ctx, *spec.Proxy)
	if err != nil || port == 0 {
		return "", err
	}
	when := "While the application is not running"
	if data, err := os.ReadFile(a.at(reservedPorts)); err == nil && reserves(string(data), port) {
		when = "The panel has reserved it, but that ends with a restart of the server, until the panel has started, and when the panel is removed. If the application is not running then"
	}
	return fmt.Sprintf("The site forwards its requests to port %d of this server, one of those that the system also gives to programs which ask for any (%d to %d), those of other sites included. "+
		"%s, one of them could take its place and get all requests, passwords included. Let the application use %s, and enter that in the settings of the site.", port, first, last, when, betterPort(first, last)), nil
}

// reserves reports whether a list such as "8080,40000-40010" has a port.
func reserves(list string, port int) bool {
	return slices.ContainsFunc(strings.Split(strings.TrimSpace(list), ","), func(part string) bool {
		from, to, isRange := strings.Cut(part, "-")
		first, err := strconv.Atoi(from)
		last := first
		if err == nil && isRange {
			last, err = strconv.Atoi(to)
		}
		return err == nil && first <= port && port <= last
	})
}

// ReserveTargets keeps the ports of the targets that looseTarget warns about reserved, until ctx
// ends.
func (a *Agent) ReserveTargets(ctx context.Context) {
	for {
		if err := a.reserveTargets(ctx); err != nil && ctx.Err() == nil {
			slog.Error("cannot reserve the ports that proxies lead to", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(reserveEvery):
		}
	}
}

// reserveTargets adds the ports to what the kernel has reserved. It never takes one away, neither
// one of the owner nor one that no site needs any more: a reserved port is only one that nobody
// gets by accident, and all of this is gone after a restart.
func (a *Agent) reserveTargets(ctx context.Context) error {
	var ports []int
	var errs []error
	err := a.eachSpec(func(spec api.SiteSpec) {
		if spec.Proxy == nil {
			return
		}
		port, _, _, err := a.loosePort(ctx, *spec.Proxy)
		if errs = append(errs, err); port != 0 {
			ports = append(ports, port)
		}
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil // the server is not set up yet
	}
	// One site that nobody can tell about is no reason to leave the others without it.
	return errors.Join(append(errs, err, a.reserve(ports))...)
}

func (a *Agent) reserve(ports []int) error {
	if len(ports) == 0 {
		return nil
	}
	data, err := os.ReadFile(a.at(reservedPorts))
	if err != nil {
		return err
	}
	list := strings.TrimSpace(string(data))
	present := list
	for _, port := range ports {
		if !reserves(list, port) {
			list = strings.TrimPrefix(list+","+strconv.Itoa(port), ",")
		}
	}
	if list == present {
		return nil
	}
	return os.WriteFile(a.at(reservedPorts), []byte(list+"\n"), 0o644)
}
