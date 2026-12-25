// What the pages of the demo do on top of app.js. Like that it is loaded in the head without
// "defer", so that nothing is drawn which is not to be seen.
(() => {
	"use strict";

	// For a frame that shows the demo as a picture of the panel: index.html?embed has no line about the demo.
	if (new URLSearchParams(location.search).has("embed")) {
		document.documentElement.dataset.embed = "on";
	}

	// Without this script, whatever has data-demo leads to a page that says the same.
	const explain = (event) => {
		event.preventDefault();
		const message = document.querySelector(".demo-message .alert");
		message.hidden = true;
		requestAnimationFrame(() => { // so that a screen reader says it again
			message.hidden = false;
		});
	};
	document.addEventListener("submit", (event) => {
		if ("demo" in event.target.dataset) {
			explain(event);
		}
	});
	document.addEventListener("click", (event) => {
		if (event.target.closest("a[data-demo]")) {
			explain(event);
		} else if (event.target.closest(".demo-message button")) {
			document.querySelector(".demo-message .alert").hidden = true;
		}
	});

	// app.js shows the end of a log only together with the switch for loading it again.
	document.addEventListener("DOMContentLoaded", () => {
		const log = document.getElementById("log");
		if (log) {
			log.scrollTop = log.scrollHeight;
		}
	});
})();
