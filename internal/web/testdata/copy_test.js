// Runs app.js with its two kinds of buttons that copy something: a list, and a text as it is.
// Called by script_test.go with the path of app.js and with its words.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const words = JSON.parse(process.argv[3]);

const listeners = {};
const listen = (name, listener) => (listeners[name] ??= []).push(listener);
const commands = "first 'line'\n\nthird \\n line";
const sources = {
	codes: { textContent: "\n    aaaa\n    bbbb\n", querySelectorAll: () => [{ textContent: "aaaa" }, { textContent: "bbbb" }] },
	commands: { textContent: commands, querySelectorAll: () => [] },
};
const document = {
	documentElement: { dataset: {} }, currentScript: { dataset: words }, addEventListener: listen,
	getElementById: (id) => sources[id] ?? null, querySelectorAll: () => [], querySelector: () => null,
};
let copied = null;
let refused = false;
const navigator = { clipboard: { writeText: async (text) => {
	if (refused) {
		throw new Error("not allowed");
	}
	copied = text;
} } };
vm.runInNewContext(fs.readFileSync(process.argv[2], "utf8"), {
	window: { addEventListener: listen }, document, navigator, localStorage: { getItem: () => null },
	matchMedia: () => ({ matches: false, addEventListener() {} }), Date, Number, String, setTimeout, setInterval, console, Intl,
});

const click = async (name) => {
	const button = { dataset: { copy: name }, textContent: "Copy" };
	const target = { closest: (selector) => (selector === "button" ? button : null) };
	await Promise.all(listeners.click.map((listener) => listener({ target })));
	return button.textContent;
};
(async () => {
	assert.strictEqual(await click("codes"), "Copied");
	assert.strictEqual(copied, "aaaa\nbbbb");
	assert.strictEqual(await click("commands"), "Copied");
	assert.strictEqual(copied, commands, "commands have to stay as they are");
	refused = true;
	assert.strictEqual(await click("commands"), "Copying failed, select the text instead");
})().catch((error) => {
	console.error(error);
	process.exit(1);
});
