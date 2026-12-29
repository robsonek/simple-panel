// Runs app.js on a page with a part that is loaded afterwards. Called by script_test.go with the path of app.js and with its words.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const words = JSON.parse(process.argv[3]);

class Target {
	listeners = {};
	addEventListener(name, listener) {
		(this.listeners[name] ??= []).push(listener);
	}
	emit(name, detail) {
		for (const listener of this.listeners[name] ?? []) {
			listener({ type: name, target: this, detail, preventDefault() {} });
		}
	}
}

const open = () => {
	const document = Object.assign(new Target(), {
		documentElement: { dataset: {} }, currentScript: { dataset: words }, querySelectorAll: () => [], querySelector: () => null, getElementById: () => null,
	});
	const context = { window: new Target(), document, localStorage: { getItem: () => null, setItem() {} }, matchMedia: () => new Target(), Date, Number, setTimeout, setInterval, console };
	vm.runInNewContext(fs.readFileSync(process.argv[2], "utf8"), context);
	const loading = { hidden: false }, failed = { hidden: true };
	const part = { querySelectorAll: (selector) => ({ "[data-loading]": [loading], "[data-not-loaded]": [failed] })[selector] ?? [] };
	return { document, part, loading, failed };
};

for (const [event, xhr] of [["htmx:responseError", { status: 502 }], ["htmx:sendError", { status: 0 }], ["htmx:timeout", { status: 0 }]]) {
	const page = open();
	page.document.emit(event, { xhr, elt: page.part });
	assert(page.loading.hidden && !page.failed.hidden, `${event}: the page goes on saying that it asks`);
	page.document.emit(event, { xhr, elt: {} }); // something without parts of its own
}
const page = open();
page.document.emit("htmx:beforeRequest", { elt: page.part });
assert(!page.loading.hidden && page.failed.hidden, "it says that it did not work before it has tried");
