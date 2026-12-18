// Live update: when the daemon signals a data change, silently re-fetch the
// current view, keeping the active filters. Hand-written, no build step.
(function () {
  if (typeof EventSource === "undefined") return;

  var es = new EventSource("/events");
  es.addEventListener("change", function () {
    // Fetch the /view fragment, not the current page: "/" returns the whole
    // layout, and swapping that into #view nests the page and re-runs its
    // scripts, opening one more EventSource on every change.
    var here = "/view" + location.search;
    if (window.htmx) {
      htmx.ajax("GET", here, { target: "#view", swap: "innerHTML" });
    } else {
      location.reload();
    }
  });
})();
