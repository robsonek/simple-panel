// Runs app.js on a page with a log that refreshes itself, and looks at what it says about that. Called by script_test.go with
// the path of app.js and with its words.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const script = fs.readFileSync(process.argv[2], "utf8");
const words = JSON.parse(process.argv[3]);

class Target {
	listeners = {};
	addEventListener(name, listener) {
		(this.listeners[name] ??= []).push(listener);
	}
	emit(name, detail = {}) {
		const event = { type: name, target: this, detail, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
		for (const listener of this.listeners[name] ?? []) {
			listener(event);
		}
		return event;
	}
}

const open = () => {
	let now = 1000, refresh = null, asked = 0;
	class Clock extends Date {
		static now() { return now; }
	}
	const log = Object.assign(new Target(), { scrollHeight: 500, scrollTop: 0, clientHeight: 100, contains: () => false, querySelector: () => null });
	const auto = Object.assign(new Target(), { checked: false });
	const state = { textContent: "" };
	const document = Object.assign(new Target(), {
		documentElement: { dataset: {} }, currentScript: { dataset: words }, hidden: false,
		querySelectorAll: () => [], querySelector: () => null, getElementById: (id) => ({ log, "log-auto": auto, "log-state": state })[id] ?? null,
	});
	vm.runInNewContext(script, {
		window: new Target(), document, location: { hash: "" }, localStorage: { getItem: () => null, setItem() {} }, matchMedia: () => new Target(), Date: Clock, Number, Intl,
		getSelection: () => ({ isCollapsed: true }), htmx: { trigger() { asked++; } }, setTimeout, setInterval: (run) => { refresh = run; }, console,
	});
	document.emit("DOMContentLoaded");
	return { log, auto, state, refresh: () => refresh(), later: (ms) => { now += ms; }, asked: () => asked };
};
const answer = (redirect) => ({ xhr: { getResponseHeader: () => redirect } });

const page = open();
page.refresh();
assert(page.auto.checked && page.asked() === 1 && page.state.textContent === "", "it does not refresh");
page.log.scrollTop = 0;
page.refresh();
assert(page.asked() === 1 && page.auto.checked, "it goes on while somebody reads");
assert.match(page.state.textContent, /^Paused while you read/);
page.log.scrollTop = 500;
page.later(31 * 60 * 1000);
page.refresh();
assert(page.asked() === 1 && !page.auto.checked, "a forgotten page goes on asking");
assert.match(page.state.textContent, /^Stopped, because nobody has used this page/);

const out = open();
assert(out.log.emit("htmx:beforeOnLoad", answer("/login")).defaultPrevented && !out.auto.checked, "the login takes the place of the log");
assert.match(out.state.textContent, /^Stopped, because you were signed out/);

const failed = open();
failed.log.emit("htmx:afterRequest", { successful: false });
assert(!failed.auto.checked);
assert.match(failed.state.textContent, /^Stopped, because the log could not be loaded/);
