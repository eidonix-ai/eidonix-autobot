// A page that is still going (a run) loads this script. Every few seconds it fetches the page again
// and puts in only what changed: each element marked data-live is matched by id; in a list marked
// data-live-list items are matched by data-key (or index) and only changed items are replaced.
// DOM mutations never fire while a user is pressing a pointer button, hovering an interactive form
// button inside the target element, or submitting a form — so live updates never swallow clicks.
(function () {
  'use strict';
  var every = 3000;
  var self = document.currentScript && document.currentScript.getAttribute('src');
  var pressing = false;
  var submitting = false;
  var pendingDoc = null;

  document.addEventListener('pointerdown', function () { pressing = true; }, true);
  function releasePress() {
    if (!pressing) return;
    pressing = false;
    if (pendingDoc && !submitting) {
      var doc = pendingDoc;
      pendingDoc = null;
      // Wait one frame after pointerup so any click / form submit completes first.
      setTimeout(function () { if (!submitting && !pressing) applyDoc(doc); }, 120);
    }
  }
  document.addEventListener('pointerup', releasePress, true);
  document.addEventListener('pointercancel', releasePress, true);
  document.addEventListener('submit', function () { submitting = true; pendingDoc = null; }, true);

  function isInteracting(el) {
    if (!el || !el.querySelector) return false;
    try {
      return !!el.querySelector('form:hover, button:hover, input:focus, select:focus, textarea:focus');
    } catch (_) {
      return false;
    }
  }

  // The markup of an item, as the page was sent: a details a person has opened is still the same item.
  function markup(el) {
    var copy = el.cloneNode(true);
    copy.querySelectorAll('details[open]').forEach(function (d) { d.removeAttribute('open'); });
    if (copy.hasAttribute('open')) copy.removeAttribute('open');
    return copy.outerHTML;
  }

  // Replaces an item with its new version, the details a person had opened still open.
  function replaceKeepingOpen(list, fresh, current) {
    var opened = Array.prototype.map.call(current.querySelectorAll('details'), function (d) { return d.open; });
    var node = document.importNode(fresh, true);
    node.querySelectorAll('details').forEach(function (d, i) { if (opened[i]) d.open = true; });
    list.replaceChild(node, current);
  }

  function sync(old, next) {
    if (!old.hasAttribute('data-live-list')) {
      if (old.innerHTML !== next.innerHTML && !isInteracting(old)) {
        old.innerHTML = next.innerHTML;
      }
      return;
    }
    var want = Array.prototype.slice.call(next.children);
    var keyed = want.length > 0 && want[0].hasAttribute('data-key');
    if (keyed) {
      var byKey = Object.create(null);
      Array.prototype.forEach.call(old.children, function (el) {
        var k = el.getAttribute('data-key');
        if (k) byKey[k] = el;
      });
      var wantKeys = Object.create(null);
      want.forEach(function (w) {
        var k = w.getAttribute('data-key');
        if (k) wantKeys[k] = true;
      });
      // Remove items no longer present (unless the user is actively interacting with one).
      Array.prototype.slice.call(old.children).forEach(function (el) {
        var k = el.getAttribute('data-key');
        if (k && !wantKeys[k] && !isInteracting(el)) old.removeChild(el);
      });
      // Reconcile desired order in place, preserving unchanged DOM nodes and skipping hovered buttons.
      for (var i = 0; i < want.length; i++) {
        var w = want[i];
        var k = w.getAttribute('data-key');
        var cur = k ? byKey[k] : null;
        var ref = old.children[i] || null;
        if (cur) {
          if (cur !== ref && !isInteracting(cur)) {
            old.insertBefore(cur, ref);
          }
          if (markup(cur) !== markup(w) && !isInteracting(cur)) {
            replaceKeepingOpen(old, w, cur);
          }
        } else {
          old.insertBefore(document.importNode(w, true), ref);
        }
      }
      return;
    }
    var have = old.children;
    for (var j = 0; j < want.length; j++) {
      if (j >= have.length) old.appendChild(document.importNode(want[j], true));
      else if (markup(have[j]) !== markup(want[j]) && !isInteracting(have[j])) replaceKeepingOpen(old, want[j], have[j]);
    }
    while (have.length > want.length && !isInteracting(old.lastElementChild)) old.removeChild(old.lastElementChild);
  }

  function applyDoc(doc) {
    var root = document.scrollingElement || document.documentElement;
    var atEnd = root.scrollTop + root.clientHeight >= root.scrollHeight - 40;
    doc.querySelectorAll('[data-live][id]').forEach(function (next) {
      var old = document.getElementById(next.id);
      if (old) sync(old, next);
    });
    if (atEnd && root.scrollHeight > root.clientHeight) root.scrollTop = root.scrollHeight;
  }

  function tick() {
    if (submitting) return;
    fetch(location.pathname + location.search, { credentials: 'same-origin', cache: 'no-store' })
      .then(function (r) { if (!r.ok) throw new Error(r.status); return r.text(); })
      .then(function (html) {
        if (submitting) return;
        var doc = new DOMParser().parseFromString(html, 'text/html');
        if (pressing) {
          pendingDoc = doc;
        } else {
          applyDoc(doc);
        }
        if (doc.querySelector('script[src="' + self + '"]')) setTimeout(tick, every);
      })
      .catch(function () { if (!submitting) setTimeout(tick, every * 2); });
  }
  setTimeout(tick, every);
})();
