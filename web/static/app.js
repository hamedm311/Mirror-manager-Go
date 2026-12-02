// mirrord panel — small progressive enhancement, no dependencies.
// Everything works without JavaScript; this file only adds:
//   * [data-poll]     periodic refresh of a server-rendered fragment
//   * [data-confirm]  confirmation before submitting a form
//   * pre[data-sse]   live run log via EventSource (Server-Sent Events)
(function () {
  "use strict";

  // ---- polling partials ----
  function startPolling(el) {
    var url = el.getAttribute("data-poll");
    var every = Math.max(5, parseInt(el.getAttribute("data-interval"), 10) || 15) * 1000;
    var busy = false;
    function tick() {
      if (busy || document.hidden) return;
      busy = true;
      fetch(url, { credentials: "same-origin", headers: { "X-Mirrord-Poll": "1" }, cache: "no-store" })
        .then(function (resp) {
          if (resp.status === 401) { window.location.reload(); return null; }
          if (!resp.ok) return null;
          return resp.text();
        })
        .then(function (html) {
          if (html === null || html === undefined) return;
          var doc = new DOMParser().parseFromString(html, "text/html");
          el.replaceChildren.apply(el, Array.prototype.slice.call(doc.body.childNodes));
        })
        .catch(function () { /* keep the last content */ })
        .then(function () { busy = false; });
    }
    window.setInterval(tick, every);
  }

  // ---- confirmations ----
  document.addEventListener("submit", function (ev) {
    var form = ev.target;
    if (!(form instanceof HTMLFormElement)) return;
    var typed = form.getAttribute("data-confirm-typed");
    if (typed !== null) {
      var input = form.querySelector("input[name=confirm]");
      if (!input || input.value.trim() !== typed) {
        ev.preventDefault();
        if (input) { input.focus(); input.setCustomValidity(form.getAttribute("data-confirm") || ""); input.reportValidity(); input.setCustomValidity(""); }
        return;
      }
    }
    var msg = form.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) ev.preventDefault();
  }, true);

  // ---- live log (SSE) ----
  var MAX_LOG_CHARS = 2 * 1024 * 1024;
  function startLog(pre) {
    if (!window.EventSource) return;
    var url = pre.getAttribute("data-sse") + "?offset=" + encodeURIComponent(pre.getAttribute("data-offset") || "0");
    var badge = document.getElementById("log-live");
    var es = new EventSource(url);
    es.onmessage = function (e) {
      var nearBottom = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 40;
      pre.appendChild(document.createTextNode(e.data + "\n"));
      if (pre.textContent.length > MAX_LOG_CHARS) {
        pre.textContent = pre.textContent.slice(-MAX_LOG_CHARS / 2);
      }
      if (nearBottom) pre.scrollTop = pre.scrollHeight;
    };
    es.addEventListener("end", function () {
      es.close();
      if (badge) {
        badge.textContent = badge.getAttribute("data-ended-label") || "";
        badge.className = "badge";
      }
    });
  }

  function init() {
    Array.prototype.forEach.call(document.querySelectorAll("[data-poll]"), startPolling);
    Array.prototype.forEach.call(document.querySelectorAll("pre[data-sse]"), startLog);
    var log = document.getElementById("log");
    if (log) log.scrollTop = log.scrollHeight;
  }
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", init);
  else init();
})();
