package web

import (
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// A server of databases that runs and gives no answer. The agent asks each of them every minute and says which were silent twice. That
// only counts if systemd has it as running, or another warning says more, and if it has not been started since.

const databaseSilent = "database-silent"

// mariadbLog shows what MariaDB itself has said. Mails have the same command, see commands in package notify.
const mariadbLog = "sudo journalctl --unit=mariadb --lines=50"

var databaseServices = map[string]api.DatabaseKind{api.ServiceMariaDB: api.MariaDB, api.ServicePostgreSQL: api.PostgreSQL}

// silenceOf returns what the agent says about a server of databases that runs and does not answer, or nil. skipped is why that says
// nothing right now, or "".
func (h *health) silenceOf(service api.ServiceState) (silent *api.SilentServer, skipped string) {
	at := slices.IndexFunc(h.Server.Silent, func(one api.SilentServer) bool {
		return one.Kind == databaseServices[service.Name] && (service.Site == nil || slices.Contains(one.Sites, *service.Site))
	})
	switch {
	case service.State != api.ServiceRuns:
		return nil, "It does not run."
	case at < 0:
		return nil, ""
	case service.Site != nil && h.isWorkedOn(*service.Site):
		return nil, "The site is being changed right now."
	case !service.Since.Before(h.Server.Silent[at].Since.Truncate(time.Second)): // systemd says whole seconds
		return nil, "It was started only just now."
	}
	return &h.Server.Silent[at], ""
}

// aboutSilence warns of these servers. With only, it is for the report about this site, which has nothing about others: there, MariaDB
// is a matter of the databases that the site has in it.
func (h *health) aboutSilence(only *store.Site) {
	if h.Server == nil || h.Services == nil {
		return // which is among what could not be checked
	}
	of := ""
	if only != nil {
		of = only.Spec.Name().String()
	}
	if h.Server.SilentUnknown {
		h.cannotCheckAt(of, texts.Of("unchecked.database_answers"), inAgentLog, databaseSilent)
	}
	if h.Server.SilentLooking { // after each update of the panel, so this is no reason for an exit code
		h.skip(of, "whether the databases answer", "The agent has only just started.", databaseSilent)
	}
	// A server that is not running is silent as well, so this also says whose databases are on one that is down.
	hasSilent := func(site ident.Domain) bool {
		return slices.ContainsFunc(h.Server.Silent, func(one api.SilentServer) bool { return one.Kind == api.MariaDB && slices.Contains(one.Sites, site) })
	}
	for _, service := range h.Services.Services {
		if _, ok := databaseServices[service.Name]; !ok {
			continue
		}
		if only != nil && (service.Site != nil && *service.Site != only.Spec.Domain || service.Site == nil && !hasSilent(only.Spec.Domain)) {
			continue
		}
		name := serviceName(h.calledRef(service.ServiceRef))
		w := warning{Key: databaseSilent, Site: of, Names: []string{service.Name}, Kind: "danger", Path: "/server", Title: texts.Of("warnings.database_silent", "service", name)}
		if service.Site != nil {
			w.Site = h.called(*service.Site).String()
		}
		silent, skipped := h.silenceOf(service)
		without, _ := withoutService(service.Name)
		switch {
		case skipped != "":
			h.skip(w.Site, "whether "+serviceTitle(h.calledRef(service.ServiceRef))+" answers", skipped, databaseSilent)
			continue
		case silent == nil:
			continue
		case service.Site != nil && h.site(*service.Site) == nil: // only the server has this site, so no page has a button
			w.Text = texts.Sentences(without, texts.Of("server.not_listed"))
		case service.Site != nil:
			w.Text = texts.Sentences(without, texts.Of("warnings.silent_postgresql"))
		default:
			w.Text, w.Command = texts.Sentences(without, texts.Of("warnings.silent_mariadb")), mariadbLog
			if only != nil {
				w.Title = inReport("The databases of " + of + " in MariaDB do not answer")
			}
		}
		h.warn(w)
	}
}

// isSilent reports whether there is such a warning about a service, so that its row says the same.
func (h *health) isSilent(service api.ServiceState) bool {
	site := ""
	if service.Site != nil {
		site = h.called(*service.Site).String()
	}
	return slices.ContainsFunc(h.Warnings, func(w warning) bool {
		return w.Key == databaseSilent && w.Site == site && w.Names[0] == service.Name
	})
}
