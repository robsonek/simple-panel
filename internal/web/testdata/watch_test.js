// Runs app.js in a browser that has very little, on a page that asks again and again how something is.
// Called by script_test.go with the path of app.js and with its words.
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

let now = 1000;
class Clock extends Date {
	static now() { return now; }
}

const document = new Target();
const main = { shown: [], prepend(element) { this.shown.unshift(element); } };
Object.assign(document, {
	documentElement: { dataset: {} }, currentScript: { dataset: words },
	querySelectorAll: () => [], querySelector: () => null,
	getElementById: (id) => (id === "main" ? main : null),
	createElement: () => ({ setAttribute() {} }),
});
const window = new Target();
vm.runInNewContext(script, {
	window, document, localStorage: { getItem: () => null, setItem() {} }, matchMedia: () => new Target(), Date: Clock, Number, setTimeout, setInterval, console,
});

const watch = { dataset: { watch: "" } }, other = { dataset: {} };
const asks = (elt) => !document.emit("htmx:beforeRequest", { elt }).defaultPrevented;
const answered = (elt, redirect) => !document.emit("htmx:beforeOnLoad", { elt, xhr: { getResponseHeader: (name) => (name === "HX-Redirect" ? redirect : null) } }).defaultPrevented;

assert(asks(watch) && answered(watch, null), "a new page asks, and takes the answer");
now += 29 * 60 * 1000;
assert(asks(watch), "it still asks after a while");
now += 2 * 60 * 1000;
assert(!asks(watch), "a forgotten page goes on asking");
assert(asks(other), "a click is no matter of that");
document.emit("pointermove");
assert(asks(watch), "it asks again once somebody is back");

assert(!answered(watch, "/login"), "the login takes the place of the page");
assert.equal(main.shown.length, 1, "nobody is told");
assert.match(main.shown[0].textContent, /signed out.*Reload/);
assert(!asks(watch), "it goes on asking without a session");
answered(watch, "/login");
assert.equal(main.shown.length, 1, "still one message");
assert(answered(other, "/login"), "whoever clicks gets to the login");
