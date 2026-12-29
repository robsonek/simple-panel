// Runs app.js on a form in which the usual things are folded. Called by script_test.go with the path of app.js and with its words.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const words = JSON.parse(process.argv[3]);

const input = (value, more = {}) => ({ value, defaultValue: value, matches: () => false, ...more });
const radio = (checked) => input("static", { type: "radio", checked, defaultChecked: checked });
const select = (...options) => ({ matches: () => false, options: options.map((chosen) => ({ selected: chosen, defaultSelected: chosen })) });
const fold = (...fields) => ({
	open: false, differs: false,
	matches(selector) { return selector === "details" || selector === "[data-differs]" && this.differs; },
	querySelector: () => null,
	querySelectorAll: (selector) => (selector === "input, select, textarea" ? fields : []),
});

const listeners = {};
const listen = (name, listener) => (listeners[name] ??= []).push(listener);
const folds = [];
const document = {
	documentElement: { dataset: {} }, currentScript: { dataset: words }, addEventListener: listen, getElementById: () => null, querySelector: () => null,
	querySelectorAll: (selector) => (selector === "details[data-as-loaded]" ? folds : []),
};
vm.runInNewContext(fs.readFileSync(process.argv[2], "utf8"), {
	document, location: { hash: "" }, window: { addEventListener: listen }, matchMedia: () => ({ matches: false, addEventListener() {} }),
	localStorage: { getItem: () => null }, Intl, Date, NodeFilter: { SHOW_TEXT: 4 },
});
const target = { matches: () => false, closest: () => null, querySelectorAll: () => [], open: false };
const happens = (name) => listeners[name].forEach((listener) => listener({ target }));

for (const name of ["DOMContentLoaded", "pageshow", "input", "change", "toggle"]) {
	const names = input(""), dir = input("public"), hidden = input("current/public", { matches: () => true }), php = select(false, true);
	const others = fold(names), files = fold(php, dir, hidden);
	folds.splice(0, Infinity, others, files);
	hidden.value = "x";
	happens(name);
	assert(!others.open && !files.open, `${name}: everything is as usual, or does not count for this kind`);
	names.value = "b.example";
	happens(name);
	assert(others.open && !files.open, `${name}: only the other names are not as usual`);
	dir.value = "";
	happens(name);
	assert(files.open, `${name}: another directory`);
	files.open = false;
	happens(name);
	assert(files.open, `${name}: somebody has folded it again`);
	dir.value = "public";
	files.open = false;
	happens(name);
	assert(!files.open, `${name}: it is as usual again, and somebody has folded it`);
	php.options[0].selected = true;
	php.options[1].selected = false;
	happens(name);
	assert(files.open, `${name}: another version of PHP`);

	const was = radio(true), other = radio(false), kinds = fold(was, other);
	folds.push(kinds);
	happens(name);
	assert(!kinds.open, `${name}: the kind of the site`);
	[was.checked, other.checked] = [false, true]; // the value of neither changes
	happens(name);
	assert(kinds.open, `${name}: another kind`);
	[was.checked, other.checked] = [true, false];
	kinds.open = false;
	happens(name);
	assert(!kinds.open, `${name}: the same kind again`);
	kinds.differs = true;
	happens(name);
	assert(kinds.open, `${name}: a form that came back with another kind than the line says`);
}
