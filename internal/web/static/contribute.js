document.addEventListener("click", function (ev) {
  var openBtn = ev.target.closest("[data-open-modal]");
  if (openBtn) {
    var dlg = document.getElementById(openBtn.getAttribute("data-open-modal"));
    if (dlg && typeof dlg.showModal === "function") {
      dlg.showModal();
    }
    return;
  }
  var closeBtn = ev.target.closest("[data-close-modal]");
  if (closeBtn) {
    var parentDlg = closeBtn.closest("dialog");
    if (parentDlg) parentDlg.close();
    return;
  }
  if (ev.target && ev.target.tagName === "DIALOG" && ev.target.open) {
    var rect = ev.target.getBoundingClientRect();
    var inside = ev.clientX >= rect.left && ev.clientX <= rect.right && ev.clientY >= rect.top && ev.clientY <= rect.bottom;
    if (!inside) ev.target.close();
    return;
  }
  var btn = ev.target.closest("[data-copy]");
  if (!btn) return;
  var target = document.getElementById(btn.getAttribute("data-copy"));
  if (!target) return;
  var text = target.textContent || "";
  if (!navigator.clipboard) return;
  navigator.clipboard.writeText(text).then(function () {
    var orig = btn.textContent;
    btn.textContent = "Copied!";
    setTimeout(function () { btn.textContent = orig; }, 1600);
  });
});

(function () {
  var form = document.querySelector("[data-inf-form]");
  if (!form) return;
  var directBox = form.querySelector('[data-mode-only="direct"]');
  var directInputs = directBox ? directBox.querySelectorAll("input, select, textarea") : [];
  var directReq = form.querySelectorAll("[data-direct-required]");
  var submitBtn = form.querySelector("[data-inf-submit]");

  function syncMode() {
    var checked = form.querySelector('input[name="mode"]:checked');
    var isDirect = checked && checked.value === "direct";
    if (directBox) directBox.classList.toggle("is-hidden", !isDirect);
    for (var i = 0; i < directInputs.length; i++) {
      directInputs[i].disabled = !isDirect;
      if (!isDirect && directInputs[i].type === "password") {
        directInputs[i].value = "";
      }
    }
    for (var j = 0; j < directReq.length; j++) {
      directReq[j].required = !!isDirect;
    }
    if (submitBtn) {
      submitBtn.textContent = isDirect ? "Submit Endpoint for Approval" : "Generate Pending Tunnel Token";
    }
  }

  form.addEventListener("change", function (ev) {
    if (ev.target && ev.target.matches("[data-inf-mode]")) syncMode();
  });
  syncMode();
})();
