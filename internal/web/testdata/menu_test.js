// Runs app.js with the two menus of the header: that of a narrow window, and that of the user.
// Called by script_test.go with the path of app.js.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const listeners = {};
const listen = (name, listener) => (listeners[name] ??= []).push(listener);
const emit = (name, event) => (listeners[name] ?? []).forEach((listener) => listener(event));

// An element knows what is in it and which of the asked selectors it is within.
const element = (closest, more = {}) => {
	const e = {
		attributes: {}, dataset: {}, focused: 0,
		contains: (other) => other === e || (e.children ?? []).includes(other),
		closest: (selector) => closest[selector]?.() ?? null,
		getAttribute: (name) => e.attributes[name] ?? null,
		setAttribute(name, value) { e.attributes[name] = value; },
		focus() { e.focused++; },
		...more,
	};
	return e;
};
const button = element({ button: () => button, ".menu-button": () => button });
button.attributes["aria-expanded"] = "false";
const link = element({});
const menu = element({}, { children: [link] });
const summary = element({});
const theme = element({ button: () => theme });
theme.dataset.themeSwitch = "";
const user = element({}, { open: false, children: [summary, theme] });
const elsewhere = element({});
const folded = element({}, { tagName: "DETAILS", open: false });
const toFolded = element({ 'a[href^="#"]': () => toFolded });
toFolded.attributes.href = "#allow";

const document = {
	documentElement: { dataset: {} },
	addEventListener: listen,
	getElementById: (id) => ({ "main-menu": menu, allow: folded })[id] ?? null,
	querySelectorAll: (selector) => (selector === ".user-menu[open]" && user.open ? [user] : selector === "[data-theme-switch]" ? [theme] : []),
	querySelector(selector) {
		if (selector === ".menu-button") {
			return button;
		}
		if (selector.startsWith(".user-menu[open] > summary")) {
			return user.open ? summary : button.attributes["aria-expanded"] === "true" ? button : null;
		}
		return null;
	},
};
const system = { matches: true, addEventListener: (_, listener) => { system.changed = listener; } }; // dark
const store = new Map([["theme", "system"]]); // as an earlier version has written it
const localStorage = {
	getItem: (key) => store.get(key) ?? null, setItem: (key, value) => store.set(key, value), removeItem: (key) => store.delete(key),
};
vm.runInNewContext(fs.readFileSync(process.argv[2], "utf8"), {
	window: { addEventListener: listen }, document, localStorage, matchMedia: () => system, Date, Number, String, setTimeout, setInterval, console, Intl,
});

const click = (on) => emit("click", { target: on });
const expanded = () => button.attributes["aria-expanded"];

// A link to something that is folded unfolds it, and nothing else does.
click(elsewhere);
assert.strictEqual(folded.open, false);
click(toFolded);
assert.strictEqual(folded.open, true);

assert.strictEqual(document.documentElement.dataset.script, "on", "the menu could not be opened if it were hidden without the script");
click(button);
assert.strictEqual(expanded(), "true");
click(link);
assert.strictEqual(expanded(), "true", "a click within the menu closes it");
click(button);
assert.strictEqual(expanded(), "false");
click(button);
click(elsewhere);
assert.strictEqual(expanded(), "false", "a click elsewhere leaves the menu open");

user.open = true;
click(theme);
assert.ok(user.open, "the choice of a theme closes the menu, so nobody can compare them");
click(button);
assert.ok(!user.open, "both menus are open");
assert.strictEqual(expanded(), "true");
emit("keydown", { key: "a" });
assert.strictEqual(expanded(), "true");
emit("keydown", { key: "Escape" });
assert.strictEqual(expanded(), "false");
assert.strictEqual(button.focused, 1, "the keyboard has lost its place");
user.open = true;
emit("keydown", { key: "Escape" });
assert.ok(!user.open);
assert.strictEqual(summary.focused, 1);

// One entry changes the theme, and says to which one.
const shows = (name, other, why) => {
	assert.strictEqual(document.documentElement.dataset.bsTheme, name, why);
	assert.strictEqual(theme.textContent, `${other} theme`, why);
};
store.clear();
system.changed();
shows("dark", "Light", "that of the system");
click(theme);
shows("light", "Dark", "chosen");
system.changed();
shows("light", "Dark", "a choice stays when the system changes");
click(theme);
shows("dark", "Light", "back");
assert.ok(!store.has("theme"), "whoever goes back to the theme of the system does not follow it");
system.matches = false;
system.changed();
shows("light", "Dark", "the system has changed");
