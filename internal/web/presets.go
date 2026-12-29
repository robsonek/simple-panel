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
	Key, Name string
	About     template.HTML // what somebody should know who uses it
	of        string        // api.PHPSpec.Preset
	schedule  string        // one of cronPresets
	overlap   bool
	command   func(publicDir string) string
}

var cronJobPresets = []cronJobPreset{
	{
		Key: "laravel-scheduler", Name: "Laravel scheduler", of: api.PresetLaravel, schedule: "* * * * *", overlap: true,
		About:   "The scheduler of Laravel looks every minute for the tasks of the project that are due. A task that must not run twice at the same time says so in the project, with <code>withoutOverlapping()</code>.",
		command: func(dir string) string { return "php " + artisan(dir) + " schedule:run" },
	},
	{
		Key: "wordpress-cron", Name: "WordPress cron", of: api.PresetWordPress, schedule: "*/5 * * * *",
		About:   "WordPress does what is due only when somebody opens a page. To have only this job do it, and in time, put the line <code>define('DISABLE_WP_CRON', true);</code> into <code>wp-config.php</code>, above the comment that says to stop editing.",
		command: func(dir string) string { return "php " + path.Join(dir, "wp-cron.php") },
	},
}

func (p cronJobPreset) form(site store.Site) cronForm {
	return cronForm{Filled: p.Name, Preset: p.schedule, Command: p.command(site.Spec.PublicDir.String()), Enabled: true, Overlap: p.overlap}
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
	Key     string
	Button  texts.Text // what fills the form with it; the documentation names it
	Filled  texts.Text // that the form is filled with it
	About   texts.Text // what somebody should know who uses it
	of      string     // api.PHPSpec.Preset
	program string     // what it is called
	several bool       // a site can use more than one of them
	command func(publicDir string) string
}

var programPresets = []programPreset{
	{
		Key: "horizon", of: api.PresetLaravel, program: "horizon", Button: texts.Of("sites_programs.fill_horizon"),
		Filled: texts.Of("sites_programs.filled_horizon"), About: texts.Of("sites_programs.about_horizon"),
		command: func(dir string) string { return "php " + artisan(dir) + " horizon" },
	},
	{
		Key: "queue", of: api.PresetLaravel, program: "queue", several: true, Button: texts.Of("sites_programs.fill_queue"),
		Filled: texts.Of("sites_programs.filled_queue"), About: texts.Of("sites_programs.about_queue"),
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
	form.Filled, form.Name, form.Command = p.Filled, name, p.command(site.Spec.PublicDir.String())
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
