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
	lead.focus = (target) => listeners.focusin.forEach((listener) => listener({ target }));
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

// The end of the page stays in view. What gets the focus of the keyboard behind it comes to stand above it, and nothing else moves.
const end = { inside: null, contains(target) { return target === this.inside; }, getBoundingClientRect: () => ({ top: 700 }) };
lead("", { end });
for (const [bottom, visibly, inside, scrolled, why] of [
	[720, true, false, 1, "behind the end"], [700, true, false, 0, "just above it"], [720, false, false, 0, "a click"], [720, true, true, 0, "a link of the end itself"],
]) {
	const field = element("input", { matches: (selector) => selector === ":focus-visible" && visibly, getBoundingClientRect: () => ({ bottom }) });
	end.inside = inside ? field : null;
	lead.focus(field);
	assert.strictEqual(field.scrolled, scrolled, why);
}
lead("", {});
lead.focus(element("input", { matches: () => true })); // a page without it
