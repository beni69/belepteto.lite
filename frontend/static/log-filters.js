// A half-filled date field submits as empty, which would look like no filter.
// While a log filter form has one, show an error in place of the log and its
// export link, so neither can disagree with what the form shows.
(() => {
  const forms = document.querySelectorAll(".log-filters");

  function hasIncompleteDate(form) {
    return Array.from(form.elements).some((field) => field.validity?.badInput);
  }

  function showIncompleteDate(form) {
    const region = document.querySelector(form.getAttribute("hx-target"));
    if (!region) return;
    const message = document.createElement("p");
    message.className = "form-error";
    message.setAttribute("role", "alert");
    message.textContent = "Enter both a date and a time, or clear the field.";
    region.replaceChildren(message);
    form.dataset.incomplete = "true";
  }

  forms.forEach((form) => {
    form.addEventListener("focusout", () => {
      if (hasIncompleteDate(form)) {
        showIncompleteDate(form);
      } else if (form.dataset.incomplete) {
        // Emptying a half-filled field fires no change event.
        htmx.trigger(form, "change");
      }
    });
    // htmx validates the form before each request and sends nothing if it fails.
    form.addEventListener("invalid", () => showIncompleteDate(form), true);
  });

  // A response requested before the field became incomplete can still arrive.
  document.addEventListener("htmx:after:swap", () => {
    forms.forEach((form) => {
      if (hasIncompleteDate(form)) {
        showIncompleteDate(form);
      } else {
        delete form.dataset.incomplete;
      }
    });
  });
})();
