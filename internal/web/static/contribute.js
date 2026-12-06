document.addEventListener("click", function (ev) {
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
  var directReq = form.querySelectorAll("[data-direct-required]");
  var submitBtn = form.querySelector("[data-inf-submit]");

  function syncMode() {
    var checked = form.querySelector('input[name="mode"]:checked');
    var isDirect = checked && checked.value === "direct";
    if (directBox) directBox.classList.toggle("is-hidden", !isDirect);
    for (var i = 0; i < directReq.length; i++) {
      directReq[i].required = !!isDirect;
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
