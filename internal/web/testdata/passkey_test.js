// Runs app.js with a form that signs in with a passkey, and one that makes one.
// Called by script_test.go with the path of app.js and with its words.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const script = fs.readFileSync(process.argv[2], "utf8");
const words = JSON.parse(process.argv[3]);
const buffer = (...bytes) => Uint8Array.from(bytes).buffer;

let now = 1_000_000;
class Clock extends Date {
	static now() { return now; }
}
// Of a page, this test only has the reasons in it.
class Parser {
	parseFromString(text) {
		const [reason, notice] = text.split("NOTICE ");
		const of = (content) => ({ textContent: ` ${content}\n` });
		return {
			querySelectorAll: (selector) => (selector === "[data-reason]" && reason ? [of(reason)] : []),
			querySelector: (selector) => (selector === "[data-notice]" && notice ? of(notice) : null),
		};
	}
}

// A browser with one form. credentials is undefined in one that has no passkeys.
const open = ({ kind, options, credentials, fetch }) => {
	const listeners = {};
	const listen = (name, listener) => (listeners[name] ??= []).push(listener);
	const problem = { hidden: true, textContent: "" };
	const form = { elements: { passkey: { value: "" } }, sent: 0, querySelector: () => problem, submit() { this.sent++; } };
	const button = { dataset: { passkey: kind, options }, disabled: false, form };
	const shown = { hidden: true }, instead = { hidden: false };
	const lists = { "[data-passkeys]": [shown], "[data-no-passkeys]": [instead] };
	const document = {
		documentElement: { dataset: {} }, currentScript: { dataset: words }, addEventListener: listen, getElementById: () => null, querySelector: () => null,
		querySelectorAll: (selector) => lists[selector] ?? (selector.includes("button[data-passkey]") ? [button] : []),
	};
	const window = { addEventListener: listen, PublicKeyCredential: credentials && class {} };
	vm.runInNewContext(script, { location: { hash: "" },
		window, document, navigator: { credentials }, fetch, localStorage: { getItem: () => null }, matchMedia: () => ({ matches: false, addEventListener() {} }),
		AbortSignal, URL, URLSearchParams, FormData: class { constructor(of) { return of.fields; } },
		atob, btoa, DOMParser: Parser, Date: Clock, Number, String, setTimeout, setInterval, console, Intl,
	});
	for (const listener of listeners.DOMContentLoaded) {
		listener({});
	}
	const click = () => Promise.all(listeners.click.map((listener) => listener({ target: { closest: (selector) => (selector === "button[data-passkey]" ? button : null) } })));
	const back = () => listeners.pageshow.forEach((listener) => listener({}));
	const submit = () => listeners.submit.forEach((listener) => listener({ target: form, defaultPrevented: true }));
	return { problem, form, button, shown, instead, click, back, submit };
};
const refuse = (name, message) => Object.assign(new Error(message), { name });
const json = (body) => ({ ok: true, headers: { get: () => "application/json" }, json: async () => JSON.parse(body) });

(async () => {
	// Without passkeys in the browser, nothing about them is shown.
	const old = open({ kind: "login" });
	assert(old.shown.hidden && !old.instead.hidden, "an old browser shows the button");

	// Signing in. All 256 values of a byte have to arrive as they are.
	const all = Array.from({ length: 256 }, (_, i) => i);
	const text = Buffer.from(all).toString("base64url");
	let asked = null;
	const requests = [];
	const login = open({
		kind: "login",
		fetch: async (path, request) => {
			requests.push([path, request.method]);
			return json(JSON.stringify({ publicKey: { challenge: text, rpId: "panel.example.com", allowCredentials: [{ type: "public-key", id: "-_8" }] } }));
		},
		credentials: { get: async (options) => {
			asked = options.publicKey;
			return { type: "public-key", rawId: buffer(...all), response: { clientDataJSON: buffer(1), authenticatorData: buffer(2), signature: buffer(251, 255), userHandle: null } };
		} },
	});
	assert(!login.shown.hidden && login.instead.hidden, "the button stays hidden");
	await login.click();
	assert.deepStrictEqual(requests, [["/login/passkey/begin", "POST"]]);
	assert.deepStrictEqual([...asked.challenge], all);
	assert.deepStrictEqual([...asked.allowCredentials[0].id], [251, 255]);
	assert.deepStrictEqual(JSON.parse(login.form.elements.passkey.value), {
		id: text, rawId: text, type: "public-key", response: { clientDataJSON: "AQ", authenticatorData: "Ag", signature: "-_8" },
	});
	assert(login.form.sent === 1 && login.button.disabled && login.problem.hidden, "the form is not sent once");
	await login.click();
	assert.strictEqual(login.form.sent, 1, "a second click sends it again");

	// Making one.
	const options = JSON.stringify({ publicKey: { challenge: "AAE", timeout: 600000, user: { id: "AgM", name: "admin" }, excludeCredentials: [{ id: "BA" }] } });
	let failure = refuse("NotAllowedError", "cancelled"), waits = 0, asks = 0;
	const create = open({
		kind: "create", options,
		credentials: { create: async ({ publicKey }) => {
			asks++;
			waits = publicKey.timeout;
			if (failure) {
				throw failure;
			}
			assert.deepStrictEqual([[...publicKey.challenge], [...publicKey.user.id], [...publicKey.excludeCredentials[0].id]], [[0, 1], [2, 3], [4]]);
			return { type: "public-key", rawId: buffer(9), response: { clientDataJSON: buffer(1), attestationObject: buffer(2), getTransports: () => ["internal"] } };
		} },
	});
	for (const [error, says] of [[failure, /^No passkey was made.*cancelled.*certificate/], [refuse("InvalidStateError", ""), /has a passkey of your account already/], [refuse("SecurityError", "wrong domain"), /It says: wrong domain/]]) {
		failure = error;
		await create.click();
		assert.match(create.problem.textContent, says);
		assert(!create.problem.hidden && !create.button.disabled && create.form.sent === 0, "nobody can try again");
	}
	failure = null;
	now += 599_000;
	await create.click();
	assert(create.form.sent === 0 && asks === 3, "a passkey is made that comes too late");
	assert.match(create.problem.textContent, /open for too long.*new code/);
	now -= 499_000;
	await create.click();
	assert.strictEqual(waits, 500_000, "the browser waits longer than the panel");
	assert(create.form.sent === 1 && create.problem.hidden, "it does not work after a failure");
	assert.deepStrictEqual(JSON.parse(create.form.elements.passkey.value).response, { clientDataJSON: "AQ", attestationObject: "Ag", transports: ["internal"] });

	// Back on the page: the device has made one, so it is sent again. Another one would take its place there.
	const first = create.form.elements.passkey.value;
	create.back();
	assert(!create.button.disabled, "the button stays off after the way back");
	create.form.elements.passkey.value = "";
	await create.click();
	assert(asks === 4 && create.form.sent === 2 && create.form.elements.passkey.value === first, "the device makes a second one");

	// Confirming. The form goes to the panel as it stands, but for the code, and comes back signed.
	const sent = [];
	let answer = null, valid = true, codeWasSent = false;
	const signs = { get: async () => ({ type: "public-key", rawId: buffer(9), response: { clientDataJSON: buffer(1), authenticatorData: buffer(2), signature: buffer(3), userHandle: buffer(4) } }) };
	const confirm = open({ kind: "confirm", credentials: signs, fetch: async (path, { method, body }) => {
		codeWasSent ||= !code.disabled;
		sent.push([method, path, body.toString()]);
		return answer;
	} });
	const code = { value: "12", disabled: false };
	Object.assign(confirm.form, {
		elements: { confirm_code: code, confirm_passkey: { value: "" } }, getAttribute: () => "/sites/1/delete", reportValidity: () => valid,
		fields: [["domain", "a.example"], ["confirm_passkey", ""]],
	});
	valid = false;
	await confirm.click();
	assert(sent.length === 0 && confirm.form.sent === 0 && !confirm.button.disabled && !code.disabled, "a form with a gap is sent");
	valid = true;
	answer = json(JSON.stringify({ publicKey: { challenge: "AAE", rpId: "panel.example.com" } }));
	await confirm.click();
	assert.deepStrictEqual(sent, [["POST", "/sites/1/delete", "domain=a.example&confirm_passkey=begin"]]);
	assert.strictEqual(JSON.parse(confirm.form.elements.confirm_passkey.value).response.userHandle, "BA");
	assert(confirm.form.sent === 1 && confirm.button.disabled && !code.disabled && !codeWasSent, "it is not confirmed once");
	assert.strictEqual(code.value, "", "half of a code goes with it");
	// Whoever then types a code and chooses the other button does not mean the signature any more.
	confirm.submit();
	assert.strictEqual(confirm.form.elements.confirm_passkey.value, "");
	confirm.back();
	// There is nothing to sign: the page stays as it is and says why.
	code.value = "34";
	const page = (status, text, more) => ({ ok: status < 400, status, headers: { get: () => "text/html" }, text: async () => text, ...more });
	for (const [what, says] of [
		[page(422, "The key does not fit."), /^The key does not fit\.$/], [page(503, "Too many."), /^Too many\.$/], [page(502, ""), /at the moment/],
		[page(409, "NOTICE The site a.example was changed meanwhile, so nothing was done. These are its current settings."),
			/^The site a\.example was changed meanwhile, so nothing was done\. Load this page again\./],
		// The page has a problem of its own as well, which was there before.
		[page(409, "The site has a problem.NOTICE It was changed meanwhile. This is its state."), /^It was changed meanwhile\. Load this page again\./],
		[page(422, "NOTICE The certificate was not accepted, and nothing was changed. Your code was not used. It is too weak."),
			/^The certificate was not accepted, and nothing was changed\. Your code was not used\. It is too weak\.$/],
		[page(503, "NOTICE The server agent did not answer."), /^The server agent did not answer\.$/],
		[page(409, ""), /^Something was changed meanwhile, so nothing was done\. Load this page again\./],
		[page(409, "This needs none."), /^This needs none\.$/],
		[page(200, "", { redirected: true, url: "https://panel.example.com:8443/login" }), /signed out.*another tab/],
	]) {
		answer = what;
		await confirm.click();
		assert.match(confirm.problem.textContent, says);
		assert(confirm.form.sent === 1 && code.value === "34" && !code.disabled && !confirm.button.disabled, "the page does not stay as it is");
	}
	// Nobody has read a question yet, so the page with it comes. That is no attempt.
	answer = json('{"ask":true}');
	await confirm.click();
	assert(confirm.form.sent === 2 && confirm.form.elements.confirm_passkey.value === "ask", "the question does not come");

	// A page with a question has brought what is to be signed, for as long as that counts.
	const brought = open({ kind: "confirm", options: JSON.stringify({ publicKey: { challenge: "AAE", timeout: 300000 } }), fetch: async () => page(503, "Too late."),
		credentials: { get: async ({ publicKey }) => { waits = publicKey.timeout; return signs.get(); } } });
	Object.assign(brought.form, { elements: { confirm_code: { value: "" }, confirm_passkey: { value: "" } }, getAttribute: () => "/x", reportValidity: () => true, fields: [] });
	now += 100_000;
	await brought.click();
	assert(brought.form.sent === 1 && waits === 200_000 && brought.button.dataset.options === undefined, "it is not signed, or can be used twice");
	brought.button.dataset.options = JSON.stringify({ publicKey: { challenge: "AAE", timeout: 300000 } });
	brought.back();
	now += 180_000;
	await brought.click();
	assert.match(brought.problem.textContent, /Too late/, "an old one is used");

	// The panel answers with a page, or not at all.
	for (const [fetch, says] of [
		[async () => ({ ok: false, status: 503, headers: { get: () => "text/html" }, text: async () => "Too many are used." }), /^Too many are used\.$/],
		[async () => ({ ok: false, status: 502, headers: { get: () => "text/html" }, text: async () => "" }), /cannot ask for a passkey at the moment/],
		[async () => ({ ok: false, status: 500, headers: { get: () => "application/json" }, text: async () => "" }), /cannot ask for a passkey at the moment/],
		[async () => ({ ok: true, status: 200, headers: { get: () => "text/html; charset=utf-8" }, text: async () => "" }), /cannot ask for a passkey at the moment/],
		[async () => { throw refuse("TypeError", "Failed to fetch"); }, /^The panel did not answer/],
		[async () => { throw refuse("TimeoutError", "signal timed out"); }, /^The panel did not answer/],
		[async () => { throw refuse("NotAllowedError", ""); }, /^No passkey was used.*cancelled.*certificate/],
		[async () => { throw refuse("SecurityError", "$& and %s"); }, /It says: \$& and %s$/],
	]) {
		const broken = open({ kind: "login", fetch, credentials: { get: () => assert.fail("the browser is asked for nothing") } });
		await broken.click();
		assert.match(broken.problem.textContent, says);
		assert(!broken.problem.hidden && broken.form.sent === 0 && !broken.button.disabled, "nobody is told");
	}
})().catch((error) => {
	console.error(error);
	process.exit(1);
});
