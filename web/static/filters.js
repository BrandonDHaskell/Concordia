// Filters panel: on narrow screens it is folded away behind the filters
// button; on wide screens it is a sidebar and the button is hidden. Whether
// it is open is kept per browser tab. The state lives on <html>, outside the
// part live updates replace, so a refresh does not close the panel. Loaded in
// <head> without defer so a saved open panel shows on the first paint.
// Hand-written, no build step.
(function () {
  var KEY = "concordia-filters";
  var root = document.documentElement;

  function isOpen() {
    return root.classList.contains("filters-open");
  }

  // The button sits in the top bar, which live updates replace.
  function sync() {
    var b = document.getElementById("filters-toggle");
    if (b) b.setAttribute("aria-expanded", isOpen() ? "true" : "false");
  }

  root.classList.add("js");
  try {
    if (sessionStorage.getItem(KEY) === "open") root.classList.add("filters-open");
  } catch (e) {
    // storage blocked: start closed
  }

  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("#filters-toggle");
    if (!b) return;
    root.classList.toggle("filters-open");
    try {
      sessionStorage.setItem(KEY, isOpen() ? "open" : "closed");
    } catch (err) {
      // not saved; still toggles for this page
    }
    sync();
  });
  document.addEventListener("DOMContentLoaded", sync);
  document.addEventListener("htmx:afterSwap", sync);
})();
