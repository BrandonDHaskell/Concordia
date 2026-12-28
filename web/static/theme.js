// Theme choice: auto (follow the device), light, or dark, kept in this
// browser only. Loaded in <head> without defer so the saved theme applies
// before the first paint. Hand-written, no build step.
(function () {
  var KEY = "concordia-theme";
  var NEXT = { auto: "light", light: "dark", dark: "auto" };

  function saved() {
    try {
      var t = localStorage.getItem(KEY);
      return NEXT[t] ? t : "auto";
    } catch (e) {
      return "auto"; // storage blocked: follow the device
    }
  }

  // The button sits in the header, which live updates replace, so its label
  // is set again after every swap.
  function label() {
    var b = document.getElementById("theme-toggle");
    if (!b) return;
    var t = saved();
    b.textContent = "theme: " + t;
    b.setAttribute("aria-label", "Theme " + t + ", click to change");
  }

  function apply(t) {
    var root = document.documentElement;
    if (t === "auto") root.removeAttribute("data-theme");
    else root.setAttribute("data-theme", t);
    label();
  }

  apply(saved());

  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("#theme-toggle");
    if (!b) return;
    var t = NEXT[saved()];
    try {
      localStorage.setItem(KEY, t);
    } catch (err) {
      // not saved; still switch for this page
    }
    apply(t);
  });
  document.addEventListener("DOMContentLoaded", label);
  document.addEventListener("htmx:afterSwap", label);
})();
