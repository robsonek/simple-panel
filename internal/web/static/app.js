// Loaded in the head without "defer", so that the theme is set before the page
// is drawn.
(() => {
	"use strict";

	const system = matchMedia("(prefers-color-scheme: dark)");
	let choice = "system"; // used when the browser does not let us store it

	const applyTheme = () => {
		try {
			choice = localStorage.getItem("theme") || "system";
		} catch {}
		const dark = choice === "dark" || (choice !== "light" && system.matches);
		document.documentElement.dataset.bsTheme = dark ? "dark" : "light";
		for (const button of document.querySelectorAll("[data-theme-choice]")) {
			button.setAttribute("aria-pressed", button.dataset.themeChoice === choice);
		}
	};
	applyTheme();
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
		if (button?.dataset.themeChoice) {
			choice = button.dataset.themeChoice;
			try {
				localStorage.setItem("theme", choice);
			} catch {}
			applyTheme();
		} else if (button?.dataset.copy) {
			const items = document.getElementById(button.dataset.copy).querySelectorAll("li");
			try {
				await navigator.clipboard.writeText([...items].map((item) => item.textContent).join("\n"));
				button.textContent = "Copied";
			} catch {
				button.textContent = "Copying failed, select the codes instead";
			}
		}
	});

	// A second click must not send a form twice: a setup link works once, and
	// the answer to the first request would be lost.
	const setButtons = (form, disabled) => {
		for (const button of form.querySelectorAll("button:not([type=button])")) {
			button.disabled = disabled;
		}
	};
	document.addEventListener("submit", (event) => {
		setTimeout(() => {
			if (!event.defaultPrevented) {
				setButtons(event.target, true);
			}
		});
	});
	window.addEventListener("pageshow", () => setButtons(document, false)); // also on the way back
})();
