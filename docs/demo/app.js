// Loaded in the head without "defer", so that the theme is set before the page
// is drawn.
(() => {
	"use strict";

	// All that this script says. The layout writes it into the attributes of the script element.
	const words = document.currentScript.dataset;

	const system = matchMedia("(prefers-color-scheme: dark)");
	let choice = null; // "light" or "dark" if somebody wants another theme than the system has
	const systemTheme = () => (system.matches ? "dark" : "light");
	const theme = () => choice ?? systemTheme();

	const applyTheme = () => {
		try {
			const stored = localStorage.getItem("theme");
			choice = stored === "light" || stored === "dark" ? stored : null;
		} catch {} // then the choice holds for this page
		document.documentElement.dataset.bsTheme = theme();
		for (const button of document.querySelectorAll("[data-theme-switch]")) {
			button.textContent = theme() === "dark" ? words.lightTheme : words.darkTheme;
		}
	};
	// Whoever goes back to the theme of the system follows it again.
	const switchTheme = () => {
		const other = theme() === "dark" ? "light" : "dark";
		choice = other === systemTheme() ? null : other;
		try {
			if (choice) {
				localStorage.setItem("theme", choice);
			} else {
				localStorage.removeItem("theme");
			}
		} catch {}
		applyTheme();
	};
	applyTheme();
	document.documentElement.dataset.script = "on"; // for what only a script can open again
	system.addEventListener("change", applyTheme);
	window.addEventListener("storage", applyTheme); // changed in another tab

	document.addEventListener("DOMContentLoaded", () => {
		for (const element of document.querySelectorAll("[data-js]")) {
			element.hidden = false;
		}
		applyTheme();
	});

	document.addEventListener("click", async (event) => {
		const button = event.target.closest("button");
		if (button && "themeSwitch" in button.dataset) {
			switchTheme();
		} else if (button?.dataset.copy) {
			const source = document.getElementById(button.dataset.copy);
			const items = [...source.querySelectorAll("li")]; // or it is a text as it is
			try {
				await navigator.clipboard.writeText(items.length > 0 ? items.map((item) => item.textContent).join("\n") : source.textContent);
				button.textContent = words.copied;
			} catch {
				button.textContent = words.notCopied;
			}
		}
	});

	// A link to something that is folded unfolds it, each time: the address does not change with the second click.
	const unfold = (hash) => {
		const target = document.getElementById(hash.slice(1));
		const fold = target?.matches("details") ? target : target?.querySelector(":scope > details");
		if (fold) {
			fold.open = true;
			target.scrollIntoView();
		}
	};
	// What is loaded once it can be seen, each time again. Folded, there is what was there before, and nothing asks for news.
	document.addEventListener("toggle", ({ target }) => {
		for (const place of target.querySelectorAll("[data-unfolds]")) {
			if (target.open) {
				place.before = [...place.childNodes];
				htmx.trigger(place, "unfold");
			} else if (place.before) {
				htmx.trigger(place, "htmx:abort");
				place.replaceChildren(...place.before);
			}
		}
	}, true); // it does not bubble
	document.addEventListener("DOMContentLoaded", () => unfold(location.hash));
	window.addEventListener("hashchange", () => unfold(location.hash));
	document.addEventListener("click", (event) => {
		const link = event.target.closest('a[href^="#"]');
		if (link) {
			unfold(link.getAttribute("href"));
		}
	});

	// The end of the page stays in view, and a browser takes what stands behind it for visible: it does not scroll there. Only the
	// key Tab leads somewhere that nobody has seen. A click has seen it, and whoever comes back to the window is where he was.
	let tabbed = false;
	document.addEventListener("keydown", ({ key, ctrlKey, metaKey }) => {
		tabbed = key === "Tab" && !ctrlKey && !metaKey;
	});
	const forget = () => {
		tabbed = false;
	};
	document.addEventListener("keyup", forget);
	document.addEventListener("pointerdown", forget);
	window.addEventListener("blur", forget);
	document.addEventListener("focusin", ({ target }) => {
		const end = document.querySelector(".site-footer");
		if (tabbed && end && !end.contains(target)) {
			const at = target.getBoundingClientRect();
			if (at.bottom > end.getBoundingClientRect().top || at.top < 0) { // on the way back, Safari cuts off the top of a field
				target.scrollIntoView({ block: "nearest" }); // above the end, see scroll-padding-bottom
			}
		}
		tabbed = false;
	});

	// The menu of a narrow window, and that of the user. Both close when somebody turns to
	// something else.
	const closeMenus = (except) => {
		for (const menu of document.querySelectorAll(".user-menu[open]")) {
			if (!menu.contains(except)) {
				menu.open = false;
			}
		}
		const button = document.querySelector(".menu-button");
		if (button && !button.contains(except) && !document.getElementById("main-menu").contains(except)) {
			button.setAttribute("aria-expanded", "false");
		}
	};
	document.addEventListener("click", (event) => {
		closeMenus(event.target);
		const button = event.target.closest(".menu-button");
		button?.setAttribute("aria-expanded", String(button.getAttribute("aria-expanded") !== "true"));
	});
	document.addEventListener("keydown", (event) => {
		if (event.key !== "Escape") {
			return;
		}
		const opener = document.querySelector(".user-menu[open] > summary, .menu-button[aria-expanded=true]");
		closeMenus(null);
		opener?.focus();
	});
	window.addEventListener("pageshow", () => closeMenus(null)); // on the way back

	// The server writes all times in UTC. The pages show them in the time zone of the browser and
	// name it, with UTC in the title. Only what is about cron jobs keeps the zone of the server,
	// in which their schedules are: it is within data-times="server".
	const english = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
	const months = words.months.split(" ");
	const partsIn = (timeZone) => {
		const format = new Intl.DateTimeFormat("en-GB", {
			year: "numeric", month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit",
			hourCycle: "h23", timeZoneName: "short", timeZone,
		});
		return (at) => Object.fromEntries(format.formatToParts(at).map((part) => [part.type, part.value]));
	};
	const local = partsIn(undefined);
	const universal = partsIn("UTC");
	// words.time is a time as the language of the page writes it, with signs for its parts.
	const timeOf = (p, clock) => words.time.replace(/%[dmyc]|UTC/g, (sign) => (
		{ "%d": Number(p.day), "%m": months[p.month - 1], "%y": p.year, "%c": clock, UTC: p.timeZoneName })[sign]);
	const minuteOf = (p) => timeOf(p, `${p.hour}:${p.minute}`);
	const secondOf = (p) => timeOf(p, `${p.hour}:${p.minute}:${p.second}`);

	// Those within sentences, such as the messages of jobs, which are English in every language:
	// "2 Jan 2027, 15:04 UTC", also with seconds, or as Let's Encrypt writes them.
	const written = new RegExp(`(\\d{1,2} (?:${english.join("|")}) \\d{4}, \\d\\d:\\d\\d(?::\\d\\d)? UTC|\\d{4}-\\d\\d-\\d\\d \\d\\d:\\d\\d:\\d\\d UTC)`);
	const readTime = (text) => {
		let m = /^(\d+) (\w+) (\d+), (\d+):(\d+)(?::(\d+))? UTC$/.exec(text);
		if (m) {
			return new Date(Date.UTC(m[3], english.indexOf(m[2]), m[1], m[4], m[5], m[6] ?? 0));
		}
		m = /^(\d+)-(\d+)-(\d+) (\d+):(\d+):(\d+) UTC$/.exec(text);
		return new Date(Date.UTC(m[1], m[2] - 1, m[3], m[4], m[5], m[6]));
	};
	const localOf = (text) => minuteOf(local(readTime(text)));

	const localTimes = () => {
		const zone = local(new Date()).timeZoneName;
		const main = document.getElementById("main");
		if (zone === "UTC" || !main) {
			return;
		}
		for (const element of main.querySelectorAll("[data-zone]")) {
			// Of the log below it, which can be from the other half of the year.
			const clock = element.closest(".card")?.querySelector("time[data-clock]");
			const at = clock ? new Date(clock.dateTime) : new Date();
			element.textContent = Number.isNaN(at.getTime()) ? zone : local(at).timeZoneName;
		}
		for (const time of main.querySelectorAll("time[datetime]:not([title])")) {
			const at = new Date(time.dateTime);
			if (Number.isNaN(at.getTime()) || time.closest("[data-times=server]")) {
				continue;
			}
			const parts = local(at);
			if ("clock" in time.dataset) { // the page names the zone once
				time.title = secondOf(universal(at));
				time.textContent = `${parts.hour}:${parts.minute}:${parts.second}`;
			} else {
				time.title = time.textContent;
				time.textContent = ("seconds" in time.dataset ? secondOf : minuteOf)(parts);
			}
		}
		// No tag can be in there. The seconds of a backup tell it from another one of the same minute.
		for (const option of main.querySelectorAll("option[data-time]:not([title])")) {
			const at = new Date(option.dataset.time);
			option.title = option.textContent;
			option.textContent = option.title.replace(secondOf(universal(at)), () => secondOf(local(at)));
		}
		const texts = document.createTreeWalker(main, NodeFilter.SHOW_TEXT);
		const found = [];
		while (texts.nextNode()) {
			const node = texts.currentNode;
			if (written.test(node.data) && !node.parentElement.closest("[data-times=server], time, pre, code, textarea, script, option")) {
				found.push(node);
			}
		}
		for (const node of found) {
			const parts = node.data.split(written);
			node.replaceWith(...parts.map((part, i) => {
				if (i % 2 === 0) {
					return part;
				}
				const at = readTime(part);
				const time = document.createElement("time");
				time.dateTime = at.toISOString();
				time.title = part;
				time.textContent = localOf(part);
				return time;
			}));
		}
	};
	document.addEventListener("DOMContentLoaded", localTimes);
	document.addEventListener("htmx:afterSwap", localTimes);
	document.addEventListener("htmx:oobAfterSwap", localTimes);

	// nginx counts every request with a wrong password of the gate, and five of them close the
	// panel to this address. The panel itself never answers with 401. Once somebody has changed
	// the password, a browser can go on sending the previous one, so after the first refusal no
	// page asks for news by itself any more, in this tab or another one, until it is loaded again.
	const loaded = Date.now();
	let refused = false;
	const notUpdated = (why) => {
		const message = document.createElement("div");
		message.className = "alert alert-warning";
		message.setAttribute("role", "alert");
		message.textContent = why;
		document.getElementById("main").prepend(message);
	};
	const stopAsking = () => {
		if (refused) {
			return;
		}
		refused = true;
		notUpdated(words.gateChanged);
	};
	const refusedElsewhere = () => {
		try {
			return Number(localStorage.getItem("gate-refused")) > loaded;
		} catch {
			return false;
		}
	};
	document.addEventListener("htmx:beforeRequest", (event) => {
		if (!refused && refusedElsewhere()) { // the browser may have frozen this tab meanwhile
			stopAsking();
		}
		if (refused) {
			event.preventDefault();
		}
	});
	document.addEventListener("htmx:responseError", (event) => {
		if (event.detail.xhr.status === 401) {
			stopAsking();
			try {
				localStorage.setItem("gate-refused", Date.now());
			} catch {}
		}
	});
	// A part of a page that is loaded afterwards says so, and must not say for ever that it is coming.
	for (const failure of ["htmx:responseError", "htmx:sendError", "htmx:timeout"]) {
		document.addEventListener(failure, (event) => {
			const part = event.detail.elt;
			for (const text of part?.querySelectorAll?.("[data-loading]") ?? []) {
				text.hidden = true;
			}
			for (const text of part?.querySelectorAll?.("[data-not-loaded]") ?? []) {
				text.hidden = false;
			}
		});
	}
	window.addEventListener("storage", () => {
		if (refusedElsewhere()) {
			stopAsking();
		}
	});

	// A forgotten page stops asking. The session ends by itself an hour after the last page was loaded,
	// because these requests do not count as somebody being there.
	const patience = 30 * 60 * 1000;
	let touched = Date.now();
	for (const event of ["pointerdown", "pointermove", "keydown", "wheel"]) {
		document.addEventListener(event, () => {
			touched = Date.now();
		}, { passive: true });
	}
	const signedOut = (xhr) => xhr.getResponseHeader("HX-Redirect");

	// What asks how something is for as long as that can change (data-watch). Somebody may read or type
	// on the page meanwhile, and the login must not take its place.
	const watches = (element) => element?.dataset !== undefined && "watch" in element.dataset;
	let watching = true;
	document.addEventListener("htmx:beforeRequest", (event) => {
		if (watches(event.detail?.elt) && (!watching || Date.now() - touched > patience)) {
			event.preventDefault();
		}
	});
	document.addEventListener("htmx:beforeOnLoad", (event) => {
		if (watches(event.detail?.elt) && signedOut(event.detail.xhr)) {
			event.preventDefault();
			if (watching) {
				watching = false;
				notUpdated(words.signedOut);
			}
		}
	});

	// The parts of a form that belong to other kinds of sites. A disabled part is
	// not sent and cannot stop the browser from sending the form.
	const showKind = () => {
		const kind = document.querySelector("input[name=kind]:checked")?.value;
		for (const part of document.querySelectorAll("[data-kinds]")) {
			part.disabled = part.hidden = !part.dataset.kinds.split(" ").includes(kind);
		}
	};
	document.addEventListener("DOMContentLoaded", showKind);
	document.addEventListener("change", showKind);
	window.addEventListener("pageshow", showKind); // the browser may restore a choice

	// The line of what is folded in a form says what the server has put there. Once something in it is another one, it stays
	// unfolded, or the line would say what the form does not send.
	const isAsLoaded = (field) => {
		if (field.matches(":disabled")) {
			return true;
		}
		if (field.options) {
			return [...field.options].every((option) => option.selected === option.defaultSelected);
		}
		return field.type === "radio" || field.type === "checkbox" ? field.checked === field.defaultChecked : field.value === field.defaultValue;
	};
	const keepUnfolded = () => {
		for (const fold of document.querySelectorAll("details[data-as-loaded]")) {
			// In a form that comes back, the server has already put something else there than the line says.
			fold.open ||= fold.matches("[data-differs]") || ![...fold.querySelectorAll("input, select, textarea")].every(isAsLoaded);
		}
	};
	for (const change of ["DOMContentLoaded", "input", "change"]) {
		document.addEventListener(change, keepUnfolded);
	}
	document.addEventListener("toggle", keepUnfolded, true); // whoever folds it
	window.addEventListener("pageshow", keepUnfolded); // the browser may restore what was typed

	// A common schedule of a cron job goes into the field, where it can be
	// changed. What is typed there counts, not the choice.
	document.addEventListener("input", (event) => {
		const preset = document.getElementById("preset");
		const schedule = document.getElementById("schedule");
		if (event.target === preset && preset.value) {
			schedule.value = preset.value;
		} else if (event.target === schedule && preset) {
			preset.value = "";
		}
	});

	// The log is loaded again every few seconds as long as somebody looks at its
	// end. Whoever reads further up, or selects text, is left alone.
	document.addEventListener("DOMContentLoaded", () => {
		const log = document.getElementById("log");
		const auto = document.getElementById("log-auto");
		const state = document.getElementById("log-state");
		if (!log || !auto) {
			return;
		}
		const every = 5000;
		let loading = false;
		const atEnd = () => log.scrollHeight - log.scrollTop - log.clientHeight < 8;
		const toEnd = () => {
			log.scrollTop = log.scrollHeight;
		};
		const say = (text) => {
			if (state.textContent !== text) {
				state.textContent = text;
			}
		};
		const stop = (reason) => {
			auto.checked = false;
			say(reason);
		};
		const selecting = () => {
			const selection = getSelection();
			return !selection.isCollapsed && log.contains(selection.anchorNode);
		};
		const refresh = () => {
			if (!auto.checked || document.hidden || loading) {
				return;
			}
			if (Date.now() - touched > patience) {
				stop(words.logIdle);
			} else if (!atEnd() || selecting()) {
				say(words.logPaused);
			} else {
				say("");
				htmx.trigger(log, "refresh-log");
			}
		};

		try {
			auto.checked = localStorage.getItem("log-refresh") !== "off";
		} catch {}
		auto.addEventListener("change", () => {
			try {
				localStorage.setItem("log-refresh", auto.checked ? "on" : "off");
			} catch {}
			say("");
			refresh();
		});
		document.addEventListener("visibilitychange", refresh);

		log.addEventListener("htmx:beforeRequest", () => {
			loading = true;
		});
		log.addEventListener("htmx:beforeOnLoad", (event) => {
			// Otherwise the login would take the place of what somebody is reading.
			if (signedOut(event.detail.xhr)) {
				event.preventDefault();
				stop(words.logSignedOut);
			}
		});
		log.addEventListener("htmx:afterRequest", (event) => {
			loading = false;
			if (!event.detail.successful) {
				stop(words.logFailed);
			}
		});
		log.addEventListener("htmx:afterSwap", toEnd); // where it was before
		if (log.querySelector("[data-failed]")) {
			stop("");
		}
		toEnd();
		setInterval(refresh, every);
	});

	// Passkeys. The server sends what the browser needs with all bytes as base64url, and gets the
	// answer in the same way, in a field of the form. The browser refuses a page whose certificate it
	// does not trust. It signs the address of the page as well, which the server compares.
	const toBytes = (text) => Uint8Array.from(atob(text.replaceAll("-", "+").replaceAll("_", "/")), (char) => char.charCodeAt(0));
	const toText = (buffer) => btoa(String.fromCharCode(...new Uint8Array(buffer))).replaceAll("+", "-").replaceAll("/", "_").replaceAll("=", "");
	const askAuthenticator = async ({ publicKey }) => {
		const creates = "user" in publicKey;
		publicKey.challenge = toBytes(publicKey.challenge);
		for (const known of [...(publicKey.allowCredentials ?? []), ...(publicKey.excludeCredentials ?? [])]) {
			known.id = toBytes(known.id);
		}
		if (creates) {
			publicKey.user.id = toBytes(publicKey.user.id);
		}
		const answer = await (creates ? navigator.credentials.create({ publicKey }) : navigator.credentials.get({ publicKey }));
		const response = { clientDataJSON: toText(answer.response.clientDataJSON) };
		if (creates) {
			response.attestationObject = toText(answer.response.attestationObject);
			response.transports = answer.response.getTransports?.() ?? [];
		} else {
			response.authenticatorData = toText(answer.response.authenticatorData);
			response.signature = toText(answer.response.signature);
			if (answer.response.userHandle) {
				response.userHandle = toText(answer.response.userHandle);
			}
		}
		return JSON.stringify({ id: toText(answer.rawId), rawId: toText(answer.rawId), type: answer.type, response });
	};
	const forPeople = (message) => Object.assign(new Error(message), { name: "ForPeople" });
	const passkeyProblem = (error, creates) => {
		switch (error.name) {
			case "ForPeople":
				return error.message;
			case "NotAllowedError":
				return creates ? words.passkeyNotMade : words.passkeyNotUsed;
			case "InvalidStateError":
				return words.passkeyTwice;
			case "TypeError": // what fetch says without a connection
			case "TimeoutError":
				return words.noAnswer;
			default:
				return words.passkeyFailed.replace("%s", () => error.message);
		}
	};
	// Why the panel has sent a page and nothing to sign. nginx sends pages as well, which say nothing.
	const reasonOf = async (answer) => {
		const page = new DOMParser().parseFromString(await answer.text(), "text/html");
		const reasons = [...page.querySelectorAll("[data-reason]")].map((element) => element.textContent.trim());
		const notice = page.querySelector("[data-notice]")?.textContent.trim() ?? ""; // why nothing was done
		if (answer.status === 409 && (notice || reasons.length === 0)) {
			// Something is not as it was when this page was loaded. The rest of the notice is about the page
			// that the panel has sent, which nobody sees.
			const why = /^.*?\.(?=\s|$)/s.exec(notice)?.[0] ?? words.changed;
			return `${why} ${words.loadPageAgain}`;
		}
		return [notice, ...reasons].filter(Boolean).join(" ") || words.nothingToSign;
	};
	const isQuestion = (answer) => answer.ok && answer.headers.get("Content-Type")?.startsWith("application/json");
	const passkeyQuestions = {
		// The server has sent it with the page. A passkey that is made after its time would stay in the
		// device, and the panel would not know it.
		create: (button) => {
			const question = JSON.parse(button.dataset.options);
			const left = loaded + question.publicKey.timeout - Date.now();
			if (left < 5000) {
				throw forPeople(words.passkeyLate);
			}
			question.publicKey.timeout = left;
			return question;
		},
		// The panel looks at the whole form, and what is signed counts for this form alone. If it has
		// nothing to sign, the page stays with all that was typed, and says why. A form without a question
		// that somebody has read is sent for the page with the question, which confirms nothing.
		confirm: async (button) => {
			const form = button.form;
			if (button.dataset.options) { // it came with the question
				const question = JSON.parse(button.dataset.options);
				const left = loaded + question.publicKey.timeout - Date.now();
				if (left > 30000) {
					question.publicKey.timeout = left;
					return question;
				}
			}
			const code = form.elements.confirm_code ?? form.elements.code;
			code.disabled = true; // it is required, and must not be sent
			try {
				if (!form.reportValidity()) {
					return null;
				}
				const body = new URLSearchParams(new FormData(form));
				body.set("confirm_passkey", "begin");
				const answer = await fetch(form.getAttribute("action"), { method: "POST", body, signal: AbortSignal.timeout(20000) });
				if (answer.redirected && new URL(answer.url).pathname === "/login") {
					throw forPeople(words.signInAgain);
				}
				if (!isQuestion(answer)) {
					throw forPeople(await reasonOf(answer));
				}
				const question = await answer.json();
				if (!question.ask) {
					return question;
				}
				form.elements.confirm_passkey.value = "ask";
				form.submit();
				return null;
			} finally {
				code.disabled = false;
			}
		},
		login: async () => {
			const answer = await fetch("/login/passkey/begin", { method: "POST", signal: AbortSignal.timeout(20000) });
			if (!isQuestion(answer)) {
				throw forPeople(await reasonOf(answer));
			}
			return answer.json();
		},
	};
	// What the device has made for a form. If somebody comes back to the page, it is sent once more:
	// another one would take its place in the device, and the panel would refuse that.
	const made = new WeakMap();
	document.addEventListener("click", async (event) => {
		const button = event.target.closest("button[data-passkey]");
		if (!button || button.disabled) {
			return;
		}
		const form = button.form;
		const creates = button.dataset.passkey === "create";
		const problem = form.querySelector("[data-passkey-error]");
		problem.hidden = true;
		button.disabled = true;
		try {
			let answer = made.get(form);
			if (!answer) {
				const question = await passkeyQuestions[button.dataset.passkey](button);
				if (!question) {
					button.disabled = false;
					return;
				}
				answer = await askAuthenticator(question);
			}
			if (creates) {
				made.set(form, answer);
			}
			delete button.dataset.options; // it counts once
			(form.elements.confirm_passkey ?? form.elements.passkey).value = answer;
			const code = form.elements.confirm_code ?? form.elements.code;
			if (code) {
				code.value = ""; // a code would count more
			}
			form.submit(); // the button stays as it is: the answer works once
		} catch (error) {
			problem.textContent = passkeyProblem(error, creates);
			problem.hidden = false;
			button.disabled = false;
		}
	});
	document.addEventListener("DOMContentLoaded", () => {
		if (!window.PublicKeyCredential || !navigator.credentials) {
			return;
		}
		for (const element of document.querySelectorAll("[data-passkeys]")) {
			element.hidden = false;
		}
		for (const element of document.querySelectorAll("[data-no-passkeys]")) {
			element.hidden = true;
		}
	});

	// A second click must not send a form twice: a setup link works once, and
	// the answer to the first request would be lost.
	const setButtons = (form, disabled) => {
		for (const button of form.querySelectorAll("button:not([type=button]), button[data-passkey]")) {
			button.disabled = disabled;
		}
	};
	document.addEventListener("submit", (event) => {
		// What a passkey has signed for this form before is not meant: somebody has chosen the other button.
		const signed = event.target.elements?.confirm_passkey;
		if (signed) {
			signed.value = "";
		}
		setTimeout(() => {
			if (!event.defaultPrevented) {
				setButtons(event.target, true);
			}
		});
	});
	window.addEventListener("pageshow", () => setButtons(document, false)); // also on the way back
})();
