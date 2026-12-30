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
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A program that asks for port 0 gets one from a range of the kernel, also if it belongs to a
// site: programs that connect to others need that, see GuardSites. If the target of a proxy on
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

// How long the name of one target may take to be looked up, and those of all sites together.
// Replaced by tests.
var (
	targetLookup = time.Second
	allLookups   = time.Minute
)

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

// leadsHere reports whether a host is this server, by any of the ways in which nginx may find it: /etc/hosts counts as well.
// If nobody knows where a name leads, it does not count, and neither does what its owner changes later. The log says that not
// everybody has answered.
func (a *Agent) leadsHere(ctx context.Context, host string) (bool, error) {
	addresses, known := a.whereTargetIs(ctx, host)
	own, err := a.interfaces()
	if err != nil {
		return false, err
	}
	here := slices.ContainsFunc(addresses, serverPlace{own: own}.isHere)
	if a.newlyUncertain(host, !known && !here) {
		_, hosts := a.inHosts(host)
		slog.Warn("it is not certain where the target of a proxy leads: /etc/hosts or a name server of nginx has not answered, or has no address. "+
			"If it is this server, nothing warns about its port", "name", host, "found", addresses, "hosts", hosts)
	}
	return here, nil
}

// newlyUncertain remembers whether it is uncertain where a name leads, and reports whether that is so and was not before: the
// loop asks every five minutes.
func (a *Agent) newlyUncertain(name string, uncertain bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !uncertain {
		delete(a.uncertain, name)
		return false
	}
	if a.uncertain[name] {
		return false
	}
	if len(a.uncertain) >= 1000 { // whoever asks can have any name
		clear(a.uncertain)
	}
	a.uncertain[name] = true
	return true
}

// hostPort returns the two parts of a target.
func hostPort(target ident.ProxyTarget) (host string, port int, err error) {
	_, address, _ := strings.Cut(target.String(), "://")
	i := strings.LastIndex(address, ":")
	port, err = strconv.Atoi(address[i+1:])
	return strings.Trim(address[:i], "[]"), port, err
}

// loosePort returns the port of a target if it is on this server and one that the kernel gives
// to anybody, and otherwise 0.
func (a *Agent) loosePort(ctx context.Context, target ident.ProxyTarget) (port, first, last int, err error) {
	if first, last, err = a.localRange(); err != nil {
		return 0, 0, 0, err
	}
	host, port, err := hostPort(target)
	if err != nil {
		return 0, 0, 0, err
	}
	if port < first || port > last { // most of them, for which nothing has to be looked up
		return 0, first, last, nil
	}
	here, err := a.leadsHere(ctx, host)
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
	host, _, err := hostPort(req.Target)
	if err != nil {
		return api.TargetVerdict{}, err
	}
	if address, err := netip.ParseAddr(host); err == nil && address.Unmap() == ident.AzurePlatform {
		return api.TargetVerdict{Refusal: fmt.Sprintf("at %s, Azure tells this server what to do, and all visitors would get there", address)}, nil
	} else if err == nil && slices.Contains(ident.Metadata, address.Unmap()) {
		return api.TargetVerdict{Refusal: fmt.Sprintf("at %s, a cloud hands out the secrets of the server, and all visitors would get them", address)}, nil
	}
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

// looseTarget warns about the target of a site that would be refused now, because somebody has changed the range of ports
// since, or returns "".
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

// ReserveTargets keeps the ports of the targets that looseTarget warns about reserved, and those of
// services that a site must not take the place of, until ctx ends.
func (a *Agent) ReserveTargets(ctx context.Context) {
	for {
		if err := a.reserveOwn(ctx); err != nil && ctx.Err() == nil {
			slog.Error("cannot reserve the ports of the services of this server", "error", err)
		}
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

// reserveOwn reserves the ports of the SSH server, the panel, the websites and MariaDB, and those
// that somebody has opened on the page of the firewall, as far as the kernel would give them to
// anybody. That is rare: SSH is there only if somebody has moved it to such a port. A site that
// collects ports could get it while the server is being started again, which then ends for good.
func (a *Agent) reserveOwn(ctx context.Context) error {
	first, last, err := a.localRange()
	if err != nil || last == 0 {
		return err
	}
	ports := []int{3306} // of MariaDB
	fixed, err := a.fixedPorts(ctx)
	errs := []error{err}
	for _, f := range fixed {
		port, err := strconv.Atoi(f.Port)
		ports, errs = append(ports, port), append(errs, err)
	}
	if ok, err := a.exists(ufwProgram); err != nil {
		errs = append(errs, err)
	} else if ok {
		rules, err := a.ufwRules(ctx)
		errs = append(errs, err)
		for _, r := range rules.All {
			if r.Rule != nil && strings.HasPrefix(r.Comment, firewallTag) {
				port, err := strconv.Atoi(r.Rule.Port.String())
				ports, errs = append(ports, port), append(errs, err)
			}
		}
	}
	for _, port := range ports {
		if first <= port && port <= last {
			errs = append(errs, a.reserve(port))
		}
	}
	return errors.Join(errs...)
}

// reserveTargets adds the ports to what the kernel has reserved. It never takes one away, neither
// one of the owner nor one that no site needs any more: a reserved port is only one that nobody
// gets by accident, and all of this is gone after a restart.
//
// It looks up the names of all sites, which can take as long as allLookups, so nobody may call it
// with changeLock.
func (a *Agent) reserveTargets(ctx context.Context) error {
	var targets, names []ident.ProxyTarget
	var mu sync.Mutex
	var errs []error
	failed := func(err error) {
		if err != nil {
			mu.Lock()
			defer mu.Unlock()
			errs = append(errs, err)
		}
	}
	err := a.eachSpec(func(spec api.SiteSpec) {
		if spec.Proxy == nil {
			return
		}
		host, _, _ := hostPort(*spec.Proxy) // reserveTarget returns the error
		if _, err := netip.ParseAddr(host); err == nil || host == "localhost" {
			targets = append(targets, *spec.Proxy)
		} else {
			names = append(names, *spec.Proxy)
		}
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil // the server is not set up yet
	}
	// One site that nobody can tell about is no reason to leave the others without it.
	failed(err)
	for _, target := range targets { // these wait for no name
		failed(a.reserveTarget(ctx, target))
	}

	ctx, cancel := context.WithTimeout(ctx, allLookups)
	defer cancel()
	slots := make(chan struct{}, parallelChecks)
	var running sync.WaitGroup
	for _, target := range names {
		running.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if ctx.Err() == nil {
				failed(a.reserveTarget(ctx, target))
			}
		})
	}
	running.Wait()
	if ctx.Err() != nil {
		failed(fmt.Errorf("not all names of targets could be looked up: %w", ctx.Err()))
	}
	return errors.Join(errs...)
}

// reserveTarget reserves the port of one target, if it is one that looseTarget warns about.
func (a *Agent) reserveTarget(ctx context.Context, target ident.ProxyTarget) error {
	port, _, _, err := a.loosePort(ctx, target)
	if err != nil || port == 0 {
		return err
	}
	return a.reserve(port)
}

// reserve is called by a change of a site and by the loop, maybe at the same moment.
func (a *Agent) reserve(port int) error {
	a.reserving.Lock()
	defer a.reserving.Unlock()
	data, err := os.ReadFile(a.at(reservedPorts))
	if err != nil || reserves(string(data), port) {
		return err
	}
	list := strings.TrimPrefix(strings.TrimSpace(string(data))+","+strconv.Itoa(port), ",")
	return os.WriteFile(a.at(reservedPorts), []byte(list+"\n"), 0o644)
}
