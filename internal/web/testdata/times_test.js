// Runs app.js in a browser that has very little and is in Warsaw, on a page with times. Called
// by script_test.go with the path of app.js and with its words.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const script = fs.readFileSync(process.argv[2], "utf8");
const words = JSON.parse(process.argv[3]);

// page shows elements and returns them. An element is { tag, text, attributes }.
const page = (zone, ...elements) => {
	process.env.TZ = zone;
	const listeners = {};
	const closest = (element, selector) => selector.split(", ").some((s) => s === element.tag || (s === "[data-times=server]" && element.server));
	for (const element of elements) {
		element.dataset ??= {};
		element.closest = (selector) => (selector === ".card" ? { querySelector: () => element.log ?? null } : closest(element, selector) ? element : null);
		if (["time", "option"].includes(element.tag) || element.dataset.zone !== undefined) {
			element.textContent = element.text;
			continue;
		}
		element.node = {
			data: element.text, parentElement: element,
			replaceWith(...parts) { element.parts = parts; },
		};
	}
	const has = {
		"[data-zone]": (e) => e.dataset.zone !== undefined,
		"time[datetime]:not([title])": (e) => e.tag === "time" && !e.title,
		"option[data-time]:not([title])": (e) => e.tag === "option" && !e.title,
	};
	const main = { querySelectorAll: (selector) => elements.filter(has[selector]) };
	const document = {
		documentElement: { dataset: {} }, currentScript: { dataset: words },
		addEventListener(name, listener) { (listeners[name] ??= []).push(listener); },
		querySelectorAll: () => [], querySelector: () => null, getElementById: (id) => (id === "main" ? main : null),
		createElement: (tag) => ({ tag }),
		createTreeWalker() {
			const nodes = elements.filter((e) => e.node && !e.parts).map((e) => e.node);
			let i = -1;
			return { nextNode: () => ++i < nodes.length, get currentNode() { return nodes[i]; } };
		},
	};
	vm.runInNewContext(script, { location: { hash: "" },
		document, window: { addEventListener() {} }, localStorage: { getItem: () => null }, NodeFilter: { SHOW_TEXT: 4 },
		matchMedia: () => ({ addEventListener() {} }), setTimeout, setInterval, console,
	});
	listeners.DOMContentLoaded.forEach((listener) => listener());
	listeners["htmx:afterSwap"].forEach((listener) => listener()); // changes nothing any more
	return elements;
};
const shown = (element) => element.parts.map((part) => (typeof part === "string" ? part : `<${part.textContent}|${part.title}|${part.dateTime}>`)).join("");

const [time, exact, clock, zone, cron, message, two, retry, option, code, schedule, plain] = page("Europe/Warsaw",
	{ tag: "time", dateTime: "2026-12-31T23:30:05Z", text: "31 Dec 2026, 23:30 UTC" },
	{ tag: "time", dateTime: "2026-12-31T23:30:05Z", text: "31 Dec 2026, 23:30:05 UTC", dataset: { seconds: "" } },
	{ tag: "time", dateTime: "2026-12-31T23:30:05Z", text: "23:30:05", dataset: { clock: "" } },
	{ tag: "span", text: "UTC", dataset: { zone: "" } },
	{ tag: "time", dateTime: "2026-12-31T23:30:05Z", text: "31 Dec 2026, 23:30 UTC", server: true },
	{ tag: "p", text: "The next one is possible at 5 Sep 2026, 08:05 UTC. Wait." },
	{ tag: "p", text: "1 Jan 2027, 00:00 UTC and 2 Jan 2027, 00:00 UTC" },
	{ tag: "p", text: "retry after 2026-12-24 10:00:01 UTC." },
	{ tag: "option", dataset: { time: "2026-12-24T10:00:07Z" }, text: "24 Dec 2026, 10:00:07 UTC, on this server, ID 0123abcd" },
	{ tag: "pre", text: "24 Dec 2026, 10:00 UTC" },
	{ tag: "p", text: "Next run 24 Dec 2026, 10:00 UTC", server: true },
	{ tag: "p", text: "Expires on 24 Dec 2026" });
assert.equal(`${time.textContent}|${time.title}`, "1 Jan 2027, 00:30 CET|31 Dec 2026, 23:30 UTC");
assert.equal(`${exact.textContent}|${exact.title}`, "1 Jan 2027, 00:30:05 CET|31 Dec 2026, 23:30:05 UTC");
assert.equal(`${clock.textContent}|${clock.title}`, "00:30:05|31 Dec 2026, 23:30:05 UTC");
assert.match(zone.textContent, /^CES?T$/);
assert.equal(cron.textContent, "31 Dec 2026, 23:30 UTC", "cron jobs keep the zone of the server");
assert.equal(shown(message), "The next one is possible at <5 Sep 2026, 10:05 CEST|5 Sep 2026, 08:05 UTC|2026-09-05T08:05:00.000Z>. Wait.");
assert.equal(shown(two), "<1 Jan 2027, 01:00 CET|1 Jan 2027, 00:00 UTC|2027-01-01T00:00:00.000Z> and <2 Jan 2027, 01:00 CET|2 Jan 2027, 00:00 UTC|2027-01-02T00:00:00.000Z>");
assert.equal(shown(retry), "retry after <24 Dec 2026, 11:00 CET|2026-12-24 10:00:01 UTC|2026-12-24T10:00:01.000Z>.");
assert.equal(`${option.textContent}|${option.title}`, "24 Dec 2026, 11:00:07 CET, on this server, ID 0123abcd|24 Dec 2026, 10:00:07 UTC, on this server, ID 0123abcd");
for (const element of [code, schedule, plain]) {
	assert(!element.parts && element.node.data === element.text, element.text);
}

// The zone of a log is that of its own date, whenever somebody reads it.
for (const [date, name, hour] of [["2026-07-01", "CEST", "12"], ["2026-12-01", "CET", "11"]]) {
	const log = { tag: "time", dateTime: `${date}T10:00:00Z`, text: "10:00:00", dataset: { clock: "" } };
	const [heading] = page("Europe/Warsaw", { tag: "span", text: "UTC", dataset: { zone: "" }, log }, log);
	assert.equal(`${heading.textContent} ${log.textContent}`, `${name} ${hour}:00:00`);
}

const [inUTC] = page("UTC", { tag: "time", dateTime: "2026-12-31T23:30:05Z", text: "31 Dec 2026, 23:30 UTC" });
assert.equal(`${inUTC.textContent}|${inUTC.title}`, "31 Dec 2026, 23:30 UTC|undefined");

// Another language has months and a form of its own. What the agent says stays English, and is found nevertheless.
Object.assign(words, { months: "sty lut mar kwi maj cze lip sie wrz paź lis gru", time: "%d. %m %y, %c UTC" });
const [polish, polishClock, polishOption, english] = page("Europe/Warsaw",
	{ tag: "time", dateTime: "2026-10-31T10:00:05Z", text: "31. paź 2026, 10:00 UTC" },
	{ tag: "time", dateTime: "2026-12-31T23:30:05Z", text: "23:30:05", dataset: { clock: "" } },
	{ tag: "option", dataset: { time: "2026-12-31T23:30:05Z" }, text: "31. gru 2026, 23:30:05 UTC, na tym serwerze" },
	{ tag: "p", text: "It ended at 5 Dec 2026, 08:05 UTC." });
assert.equal(`${polish.textContent}|${polish.title}`, "31. paź 2026, 11:00 CET|31. paź 2026, 10:00 UTC");
assert.equal(`${polishClock.textContent}|${polishClock.title}`, "00:30:05|31. gru 2026, 23:30:05 UTC");
assert.equal(polishOption.textContent, "1. sty 2027, 00:30:05 CET, na tym serwerze");
assert.equal(shown(english), "It ended at <5. gru 2026, 09:05 CET|5 Dec 2026, 08:05 UTC|2026-12-05T08:05:00.000Z>.");
