// Runs app.js on a page with something folded that a link leads to. Called by script_test.go with the path of app.js and with its words.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const words = JSON.parse(process.argv[3]);

const element = (tag, more = {}) => ({
	open: false, scrolled: 0,
	matches: (selector) => selector === tag,
	querySelectorAll: () => [],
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
		documentElement: { dataset: {} }, currentScript: { dataset: words }, addEventListener: listen,
		getElementById: (id) => elements[id] ?? null, querySelectorAll: () => [], querySelector: () => elements.end ?? null,
	};
	vm.runInNewContext(fs.readFileSync(process.argv[2], "utf8"), {
		document, location, window: { addEventListener: listen }, matchMedia: () => ({ matches: false, addEventListener() {} }),
		htmx: { trigger: (place, name) => place.events.push(name) },
		localStorage: { getItem: () => null }, Intl, Date, NodeFilter: { SHOW_TEXT: 4 },
	});
	listeners.DOMContentLoaded[1](); // the first one is about the theme
	lead.send = (name, event) => (listeners[name] ?? []).forEach((listener) => listener({ target: { closest: () => null }, ...event }));
	lead.toggle = (target) => listeners.toggle.forEach((listener) => listener({ target }));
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

// What is loaded when it unfolds, and goes when it is folded, so that nothing asks for news of what nobody sees.
const place = { childNodes: ["a link"], events: [], replaceChildren(...nodes) { this.childNodes = nodes; } };
const output = element("details", { querySelectorAll: (selector) => (selector === "[data-unfolds]" ? [place] : []) });
lead.toggle(output);
assert.strictEqual(place.events.length, 0, "folded, and never unfolded");
for (let times = 1; times <= 2; times++) {
	output.open = true;
	lead.toggle(output);
	assert.strictEqual(place.events.filter((name) => name === "unfold").length, times, "it is loaded each time");
	place.childNodes = ["the output, which asks for news"];
	output.open = false;
	lead.toggle(output);
	assert.strictEqual(place.childNodes.join(), "a link", "it is gone");
	assert.strictEqual(place.events.at(-1), "htmx:abort", "an answer on its way does not come any more");
}

// The end of the page stays in view. What the key Tab leads to behind it comes to stand above it, and nothing else moves the page.
const end = { inside: null, contains(target) { return target === this.inside; }, getBoundingClientRect: () => ({ top: 700 }) };
const tab = { key: "Tab", ctrlKey: false, metaKey: false };
lead("", { end });
for (const [why, before, bottom, scrolled, inside] of [
	["the key Tab", [["keydown", tab]], 720, 1],
	["just above the end", [["keydown", tab]], 700, 0],
	["above the window, on the way back", [["keydown", tab]], 20, 1],
	["a link of the end itself", [["keydown", tab]], 720, 0, true],
	["a click into a field", [["pointerdown", {}]], 720, 0],
	["a click after a Tab that led nowhere", [["keydown", tab], ["pointerdown", {}]], 720, 0],
	["back in the window, without any key", [], 720, 0],
	["back in the window, which Tab has left", [["keydown", tab], ["blur", {}]], 720, 0],
	["back in the window, much later", [["keydown", tab], ["keyup", tab]], 720, 0],
	["back from another tab of the browser", [["keydown", { ...tab, ctrlKey: true }]], 720, 0],
	["another key", [["keydown", tab], ["keydown", { key: "a" }]], 720, 0],
]) {
	const field = element("input", { getBoundingClientRect: () => ({ top: bottom - 40, bottom }) });
	end.inside = inside ? field : null;
	before.forEach(([name, event]) => lead.send(name, event));
	lead.send("focusin", { target: field });
	assert.strictEqual(field.scrolled, scrolled, why);
	lead.send("focusin", { target: field });
	assert.strictEqual(field.scrolled, scrolled, `${why}, and the window comes back`);
}
lead("", {});
lead.send("keydown", tab);
lead.send("focusin", { target: element("input") }); // a page without it
