// Expands and collapses the secondary actions of a person on narrow screens.
// Listening on the document covers rows that htmx replaces. The styles react to
// aria-expanded, and show the actions regardless of it on wide screens.
document.addEventListener("click", (event) => {
  const toggle = event.target.closest(".user-actions-toggle");
  if (!toggle) return;
  const expanded = toggle.getAttribute("aria-expanded") === "true";
  toggle.setAttribute("aria-expanded", String(!expanded));
});
