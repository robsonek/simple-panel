// Runs app.js in two tabs of a browser that has very little, and refuses a request of one of
// them as nginx does when the password of the gate was changed. Called by gate_test.go with the
// path of app.js and with its words.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const script = fs.readFileSync(process.argv[2], "utf8");
const words = JSON.parse(process.argv[3]);
const store = new Map();
const tabs = [];

class Target {
	listeners = {};
	addEventListener(name, listener) {
		(this.listeners[name] ??= []).push(listener);
	}
	emit(name, detail = {}) {
		const event = { type: name, target: this, detail, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, ...detail.event };
		for (const listener of this.listeners[name] ?? []) {
			listener(event);
		}
		return event;
	}
}

const open = () => {
	const window = new Target();
	const document = new Target();
	const main = { shown: [], prepend(element) { this.shown.unshift(element); } };
	Object.assign(document, {
		documentElement: { dataset: {} }, currentScript: { dataset: words }, main,
		querySelectorAll: () => [], querySelector: () => null,
		getElementById: (id) => (id === "main" ? main : null),
		createElement: () => ({ setAttribute() {} }),
	});
	const localStorage = {
		getItem: (key) => store.get(key) ?? null,
		setItem(key, value) {
			const changed = store.get(key) !== String(value);
			store.set(key, String(value));
			for (const tab of tabs) {
				if (changed && tab.window !== window) { // never in the tab that has changed it
					tab.window.emit("storage", { event: { key } });
				}
			}
		},
	};
	const context = { window, document, localStorage, matchMedia: () => new Target(), Date, Number, setTimeout, setInterval, console };
	vm.runInNewContext(script, context);
	const tab = { window, document };
	tabs.push(tab);
	return tab;
};

// asks tells whether htmx may send a request for the page.
const asks = (tab) => !tab.document.emit("htmx:beforeRequest").defaultPrevented;
const answer = (tab, status) => tab.document.emit("htmx:responseError", { xhr: { status } });

const wait = () => new Promise((resolve) => setTimeout(resolve, 5));

(async () => {
	const first = open(), second = open();
	assert(asks(first) && asks(second), "a new page asks");
	answer(first, 500);
	assert(asks(first), "another error is no reason to stop");

	await wait();
	answer(first, 401);
	assert(!asks(first), "the page goes on asking");
	assert(!asks(second), "a page in another tab goes on asking");
	for (const tab of [first, second]) {
		assert.equal(tab.document.main.shown.length, 1, "one message");
		assert.match(tab.document.main.shown[0].textContent, /Reload/);
	}
	answer(first, 401); // was on its way
	assert.equal(first.document.main.shown.length, 1, "still one message");

	await wait();
	assert(asks(open()), "a page that was loaded since asks again");
	assert(!asks(second), "but not the old ones");

	// A tab that the browser had frozen has not heard of it.
	const frozen = open();
	frozen.window.listeners.storage = [];
	const other = open();
	await wait();
	answer(other, 401);
	assert(!asks(frozen), "a tab that was frozen goes on asking");
})().catch((error) => {
	console.error(error.message);
	process.exit(1);
});
