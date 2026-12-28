package web

import (
	"fmt"
	"html/template"
	"path"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What sites with some software need besides PHP: cron jobs, and programs that run all the time. Each is only
// a link that fills the form for a new one, which somebody then looks at, changes and confirms like any other.
// Nothing else depends on the kind of a site.

// fillField names one of them in the address of a tab.
const fillField = "fill"

// cronJobPreset is a cron job.
type cronJobPreset struct {
	Key      string
	Button   texts.Text // what fills the form with it; the documentation names it
	Filled   texts.Text // what the form says then
	About    texts.Text // what somebody should know who uses it
	of       string     // api.PHPSpec.Preset
	schedule string     // one of cronPresets
	overlap  bool
	command  func(publicDir string) string
}

var cronJobPresets = []cronJobPreset{
	{
		Key: "laravel-scheduler", of: api.PresetLaravel, schedule: "* * * * *", overlap: true,
		Button: texts.Of("sites_cron.fill_laravel"), Filled: texts.Of("sites_cron.filled_laravel"), About: texts.Of("sites_cron.about_laravel"),
		command: func(dir string) string { return "php " + artisan(dir) + " schedule:run" },
	},
	{
		Key: "wordpress-cron", of: api.PresetWordPress, schedule: "*/5 * * * *",
		Button: texts.Of("sites_cron.fill_wordpress"), Filled: texts.Of("sites_cron.filled_wordpress"), About: texts.Of("sites_cron.about_wordpress"),
		command: func(dir string) string { return "php " + path.Join(dir, "wp-cron.php") },
	},
}

func (p cronJobPreset) form(site store.Site) cronForm {
	return cronForm{Filled: &p, Preset: p.schedule, Command: p.command(site.Spec.PublicDir.String()), Enabled: true, Overlap: p.overlap}
}

// cronJobPresetsOf returns the presets that a site can use.
func cronJobPresetsOf(site store.Site) (presets []cronJobPreset) {
	for _, p := range cronJobPresets {
		if site.Spec.PHP != nil && site.Spec.PHP.Preset == p.of {
			presets = append(presets, p)
		}
	}
	return presets
}

// programPreset is a program that runs all the time.
type programPreset struct {
	Key, Name string
	Button    string        // what fills the form with it; the documentation names it
	About     template.HTML // what somebody should know who uses it
	of        string        // api.PHPSpec.Preset
	program   string        // what it is called
	several   bool          // a site can use more than one of them
	command   func(publicDir string) string
}

var programPresets = []programPreset{
	{
		Key: "horizon", Name: "Horizon", Button: "Fill the form for Horizon", of: api.PresetLaravel, program: "horizon",
		About:   "Horizon does the jobs of the queue with as many workers as the project says, and has a page that shows them. It needs the package <code>laravel/horizon</code> in the project and the queue in Redis.",
		command: func(dir string) string { return "php " + artisan(dir) + " horizon" },
	},
	{
		Key: "queue", Name: "a queue worker", Button: "Fill the form for a queue worker", of: api.PresetLaravel, program: "queue", several: true,
		About:   "The queue worker does the jobs of the queue one after the other, wherever the queue is kept. To have two done at the same time, add a second one. With Horizon you need none.",
		command: func(dir string) string { return "php " + artisan(dir) + " queue:work --max-time=3600" },
	},
}

// artisan is next to the public directory of a project, for example in current.
func artisan(publicDir string) string { return path.Join(path.Dir(publicDir), "artisan") }

// form fills the form with it. taken are the names that programs of the site have. ok is false if the site
// has it already and can use only one.
func (p programPreset) form(site store.Site, taken func(name string) bool) (form programForm, ok bool) {
	name := p.program
	for n := 2; taken(name); n++ {
		if !p.several {
			return programForm{}, false
		}
		name = fmt.Sprintf("%s-%d", p.program, n)
	}
	form = newProgramForm()
	form.Filled, form.Name, form.Command = p.Name, name, p.command(site.Spec.PublicDir.String())
	return form, true
}

// programPresetsOf returns the presets that a site can use.
func programPresetsOf(site store.Site, taken func(name string) bool) (presets []programPreset) {
	for _, p := range programPresets {
		if site.Spec.PHP != nil && site.Spec.PHP.Preset == p.of {
			if _, ok := p.form(site, taken); ok {
				presets = append(presets, p)
			}
		}
	}
	return presets
}
