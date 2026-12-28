// Runs app.js on a page with something folded that a link leads to. Called by script_test.go with the path of app.js.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const element = (tag, more = {}) => ({
	open: false, scrolled: 0,
	matches: (selector) => selector === tag,
	querySelector(selector) {
		assert.strictEqual(selector, ":scope > details");
		return this.fold ?? null;
	},
	scrollIntoView() { this.scrolled++; },
	...more,
});

const lead = (hash, elements) => {
	const listeners = {};
	const listen = (name, listener) => (listeners[name] ??= []).push(listener);
	const location = { hash };
	const document = {
		documentElement: { dataset: {} }, addEventListener: listen,
		getElementById: (id) => elements[id] ?? null, querySelectorAll: () => [], querySelector: () => null,
	};
	vm.runInNewContext(fs.readFileSync(process.argv[2], "utf8"), {
		document, location, window: { addEventListener: listen }, matchMedia: () => ({ matches: false, addEventListener() {} }),
		localStorage: { getItem: () => null }, Intl, Date, NodeFilter: { SHOW_TEXT: 4 },
	});
	listeners.DOMContentLoaded[1](); // the first one is about the theme
	return (next, onLink) => {
		if (onLink) {
			listeners.click.forEach((listener) => listener({ target: { closest: (selector) => (selector === 'a[href^="#"]' ? { getAttribute: () => next } : null) } }));
		}
		if (location.hash !== next) { // otherwise the browser says nothing
			location.hash = next;
			listeners.hashchange.forEach((listener) => listener());
		}
	};
};

const itself = element("details");
const row = element("li", { fold: element("details") });
const plain = element("h2");
const page = { itself, row, plain };
lead("#itself", page);
assert(itself.open && itself.scrolled === 1, "a link to what is folded");
const go = lead("#row", page);
assert(row.fold.open && row.scrolled === 1, "a link to its row");
go("#plain");
assert.strictEqual(plain.scrolled, 0, "the browser goes to all others by itself");
row.fold.open = false;
for (const nothing of ["", "#nothing", "#%"]) {
	go(nothing);
}
assert(!row.fold.open, "a link to something else");
go("#row");
assert(row.fold.open, "a link on the same page");
row.fold.open = false;
go("#row", true);
assert(row.fold.open, "the same link once more, after somebody has folded it");
