// Runs app.js with a form that signs in with a passkey, and one that makes one.
// Called by script_test.go with the path of app.js.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const vm = require("node:vm");

const script = fs.readFileSync(process.argv[2], "utf8");
const buffer = (...bytes) => Uint8Array.from(bytes).buffer;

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
		documentElement: { dataset: {} }, addEventListener: listen, getElementById: () => null, querySelector: () => null,
		querySelectorAll: (selector) => lists[selector] ?? [],
	};
	const window = { addEventListener: listen, PublicKeyCredential: credentials && class {} };
	vm.runInNewContext(script, {
		window, document, navigator: { credentials }, fetch, localStorage: { getItem: () => null }, matchMedia: () => ({ matches: false, addEventListener() {} }),
		AbortSignal, URLSearchParams, FormData: class { constructor(of) { return of.fields; } }, atob, btoa, Date, Number, String, setTimeout, setInterval, console, Intl,
	});
	for (const listener of listeners.DOMContentLoaded) {
		listener({});
	}
	const click = () => Promise.all(listeners.click.map((listener) => listener({ target: { closest: (selector) => (selector === "button[data-passkey]" ? button : null) } })));
	return { problem, form, button, shown, instead, click };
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
	const options = JSON.stringify({ publicKey: { challenge: "AAE", user: { id: "AgM", name: "admin" }, excludeCredentials: [{ id: "BA" }] } });
	let failure = refuse("NotAllowedError", "cancelled");
	const create = open({
		kind: "create", options,
		credentials: { create: async ({ publicKey }) => {
			if (failure) {
				throw failure;
			}
			assert.deepStrictEqual([[...publicKey.challenge], [...publicKey.user.id], [...publicKey.excludeCredentials[0].id]], [[0, 1], [2, 3], [4]]);
			return { type: "public-key", rawId: buffer(9), response: { clientDataJSON: buffer(1), attestationObject: buffer(2), getTransports: () => ["internal"] } };
		} },
	});
	for (const [error, says] of [[failure, /cancelled.*certificate/], [refuse("InvalidStateError", ""), /has a passkey of your account already/], [refuse("SecurityError", "wrong domain"), /wrong domain/]]) {
		failure = error;
		await create.click();
		assert.match(create.problem.textContent, says);
		assert(!create.problem.hidden && !create.button.disabled && create.form.sent === 0, "nobody can try again");
	}
	failure = null;
	await create.click();
	assert(create.form.sent === 1 && create.problem.hidden, "it does not work after a failure");
	assert.deepStrictEqual(JSON.parse(create.form.elements.passkey.value).response, { clientDataJSON: "AQ", attestationObject: "Ag", transports: ["internal"] });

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
	// There is nothing to sign: the page that comes says why. No code and no old signature goes with it.
	answer = { ok: false, headers: { get: () => "text/html" } };
	confirm.button.disabled = false;
	await confirm.click();
	assert(confirm.form.sent === 2 && code.value === "" && confirm.form.elements.confirm_passkey.value === "", "the form is not sent as it is");

	// The panel answers with a page, or not at all.
	for (const fetch of [
		async () => ({ ok: false, status: 503, headers: { get: () => "text/html" } }),
		async () => ({ ok: true, status: 200, headers: { get: () => "text/html; charset=utf-8" } }),
		async () => { throw refuse("TypeError", "no connection"); },
	]) {
		const broken = open({ kind: "login", fetch, credentials: { get: () => assert.fail("the browser is asked for nothing") } });
		await broken.click();
		assert(!broken.problem.hidden && broken.form.sent === 0 && !broken.button.disabled, "nobody is told");
	}
})().catch((error) => {
	console.error(error);
	process.exit(1);
});
