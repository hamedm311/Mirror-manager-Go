// mirrord public site: search/category filtering and copy buttons. The pages
// work without it; it only reveals the controls it drives.
(function () {
  "use strict";
  var toast = document.querySelector(".toast");
  function say(ok) {
    if (!toast) return;
    toast.textContent = toast.getAttribute(ok ? "data-ok" : "data-fail");
    toast.hidden = false;
    clearTimeout(say.t);
    say.t = setTimeout(function () { toast.hidden = true; }, 1800);
  }
  document.querySelectorAll("[data-copy]").forEach(function (b) {
    if (!navigator.clipboard) return;
    b.hidden = false;
    b.addEventListener("click", function () {
      navigator.clipboard.writeText(b.getAttribute("data-copy")).then(function () { say(true); }, function () { say(false); });
    });
  });
  var list = document.querySelector("[data-list]");
  var q = document.querySelector("[data-search]");
  if (!list || !q) return;
  document.querySelectorAll("[data-js]").forEach(function (e) { e.hidden = false; });
  var cards = Array.prototype.slice.call(list.children);
  var empty = document.querySelector("[data-empty]");
  var cat = "";
  function apply() {
    var words = q.value.toLowerCase().trim().split(/\s+/).filter(Boolean);
    var shown = 0;
    cards.forEach(function (c) {
      var name = c.getAttribute("data-name") || "";
      var cats = " " + (c.getAttribute("data-cats") || "") + " ";
      var ok = (!cat || cats.indexOf(" " + cat + " ") >= 0) &&
        words.every(function (w) { return name.indexOf(w) >= 0; });
      c.hidden = !ok;
      if (ok) shown++;
    });
    if (empty) empty.hidden = shown > 0;
  }
  q.addEventListener("input", apply);
  document.querySelectorAll("[data-cat]").forEach(function (b) {
    b.addEventListener("click", function () {
      cat = b.getAttribute("data-cat");
      document.querySelectorAll("[data-cat]").forEach(function (x) { x.classList.toggle("on", x === b); });
      apply();
    });
  });
})();
