package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/cloudflare"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// nginx needs the ranges of Cloudflare twice: for whom to believe who the visitor
// is, and to tell who comes past it. Both files are written together.
const (
	cloudflareRanges = nginxDir + "/cloudflare-ranges.conf" // within geo
	cloudflareTrust  = nginxDir + "/cloudflare-trust.conf"  // within the server of a site

	// cloudflareList is the list that was fetched last.
	cloudflareList = stateDir + "/cloudflare.json"

	// cloudflareMarker is, like nginxMarker, no domain.
	cloudflareMarker = "cloudflare"

	refreshEvery      = 24 * time.Hour
	refreshAfterError = time.Hour
	refreshAfterSetup = 5 * time.Minute // while nginx is not there yet
	downloadTimeout   = 30 * time.Second
	maxDownload       = 32 << 10 // bytes; the lists have a few hundred

	// fetchedNote is in a list that is another one than that of the program.
	fetchedNote = "# From https://www.cloudflare.com/ips/"
)

// errNotSetUp: the setup has not got to nginx yet.
var errNotSetUp = errors.New("the server is not set up yet")

// cloudflareFiles depend on nothing but the ranges. Wherever the usual ones come from, the files are
// the same, or they would seem to be out of date once the usual list was fetched.
func cloudflareFiles(ranges cloudflare.Ranges) []file {
	note := "# As of the version of simple-panel."
	if !slices.Equal(ranges, cloudflare.BuiltIn()) {
		note = fetchedNote
	}
	inGeo, trust := note+"\n", note+"\n"
	for _, r := range ranges {
		inGeo += r.String() + " 1;\n"
		trust += "set_real_ip_from " + r.String() + ";\n"
	}
	return []file{
		{path: cloudflareRanges, data: []byte(inGeo), mode: 0o644},
		{path: cloudflareTrust, data: []byte(trust + "real_ip_header CF-Connecting-IP;\n"), mode: 0o644},
	}
}

// cloudflare returns the ranges that were fetched last, or else those that came
// with the program.
func (a *Agent) cloudflare() (ranges cloudflare.Ranges) {
	if ok, err := a.readJSON(cloudflareList, &ranges); err == nil && ok && len(ranges) > 0 {
		return ranges
	}
	// Before there was that file, only nginx had the list. What somebody has written into it is
	// not the list.
	if same, err := a.untouched(cloudflareFiles(cloudflare.BuiltIn())[0]); err != nil || !same {
		return cloudflare.BuiltIn()
	}
	data, err := os.ReadFile(a.at(cloudflareRanges))
	if err != nil || !strings.HasPrefix(string(data), fetchedNote+"\n") {
		return cloudflare.BuiltIn()
	}
	var v4, v6 []string
	for line := range strings.Lines(string(data)) {
		r, ok := strings.CutSuffix(strings.TrimSpace(line), " 1;")
		switch {
		case !ok:
		case strings.Contains(r, ":"):
			v6 = append(v6, r)
		default:
			v4 = append(v4, r)
		}
	}
	ranges, err = cloudflare.Parse(strings.Join(v4, "\n"), strings.Join(v6, "\n"))
	if err != nil {
		return cloudflare.BuiltIn()
	}
	return ranges
}

// refreshCloudflare fetches the present list and has nginx use it, if there is
// nothing wrong with it. Otherwise everything stays as it is.
func (a *Agent) refreshCloudflare(ctx context.Context) (added, removed []netip.Prefix, err error) {
	if ok, err := a.exists(nginxConf); err != nil {
		return nil, nil, err
	} else if !ok {
		return nil, nil, errNotSetUp
	}
	var lists [2]string
	for i, url := range []string{"https://www.cloudflare.com/ips-v4/", "https://www.cloudflare.com/ips-v6/"} {
		if lists[i], err = a.download(ctx, url); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", url, err)
		}
	}
	ranges, err := cloudflare.Parse(lists[0], lists[1])
	if err != nil {
		return nil, nil, err
	}
	release, err := a.acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	before := a.cloudflare()
	added = slices.DeleteFunc(slices.Clone(ranges), func(r netip.Prefix) bool { return slices.Contains(before, r) })
	removed = slices.DeleteFunc(slices.Clone(before), func(r netip.Prefix) bool { return slices.Contains(ranges, r) })
	if len(removed) > len(before)/2 {
		return nil, nil, fmt.Errorf("the new list lacks %d of the present %d ranges", len(removed), len(before))
	}
	kind, err := a.unfinished(cloudflareMarker)
	if err != nil {
		return nil, nil, err
	}
	data, err := json.Marshal(ranges)
	if err != nil {
		return nil, nil, err
	}
	list := file{path: cloudflareList, data: data, mode: 0o600}
	if len(added)+len(removed) == 0 && kind == "" {
		// It can still be missing, or be damaged. Then it must not wait for news.
		if wrong, err := a.check(list); err != nil || wrong == "" {
			return nil, nil, err
		}
		return nil, nil, a.writeFile(list)
	}
	// Gently: somebody can have added other addresses to the files of nginx.
	if err := a.changeNginx(gently(ctx), cloudflareMarker, append(cloudflareFiles(ranges), list)...); err != nil {
		return nil, nil, err
	}
	return added, removed, nil
}

// download returns what a URL answers. It does not follow redirects.
func download(ctx context.Context, url string) (string, error) {
	client := &http.Client{
		Timeout:       downloadTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New("the answer is " + res.Status)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxDownload+1))
	if err == nil && len(data) > maxDownload {
		err = errors.New("the answer is too long")
	}
	return string(data), err
}

// KeepCloudflare refreshes the ranges of Cloudflare once a day, until ctx ends.
func (a *Agent) KeepCloudflare(ctx context.Context) {
	said := ""
	for wait := firstCheck; ; {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		added, removed, err := a.refreshCloudflare(ctx)
		message := ""
		wait = refreshEvery
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, errNotSetUp):
			wait = refreshAfterSetup
		case err != nil:
			message, wait = err.Error(), refreshAfterError
		case len(added)+len(removed) > 0:
			slog.Info("the address ranges of Cloudflare have changed", "added", fmt.Sprint(added), "removed", fmt.Sprint(removed))
		}
		if message != said && message != "" {
			slog.Warn("the address ranges of Cloudflare could not be refreshed, the present ones stay", "error", message)
		}
		said = message
	}
}

// cloudflareNames implements api.OpSiteCloudflare.
func (a *Agent) cloudflareNames(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.CloudflareNames, error) {
	var result api.CloudflareNames
	missing := rpc.Conflict("there is no site " + ref.Domain.String())
	if len(ref.Domain.String()) > api.MaxSiteDomain {
		return result, missing
	}
	spec, err := a.loadSpec(specPath(ref.Domain))
	if err != nil {
		return result, err
	}
	if spec == nil {
		return result, missing
	}
	ranges := a.cloudflare()
	names := siteNames(*spec)
	found := make([][]netip.Addr, len(names))
	failed := make([]bool, len(names))
	slots := make(chan struct{}, parallelChecks)
	var running sync.WaitGroup
	for i, name := range names {
		running.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			addresses, err := a.lookup(ctx, name)
			found[i], failed[i] = addresses, err != nil
		})
	}
	running.Wait()
	for i, name := range names {
		other := slices.DeleteFunc(slices.Clone(found[i]), ranges.Contains)
		switch {
		case failed[i]:
			result.Unknown = append(result.Unknown, name)
		case len(other) > 0 || len(found[i]) == 0:
			result.Elsewhere = append(result.Elsewhere, api.NameAddresses{Name: name, Addresses: other})
		}
	}
	return result, nil
}
