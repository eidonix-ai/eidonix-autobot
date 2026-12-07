(function () {
  function wireModal(opts) {
    const dlg = document.getElementById(opts.dialogId);
    if (!dlg) return;
    const form = dlg.querySelector('form');
    const titleEl = dlg.querySelector(opts.titleSel);
    const subEl = dlg.querySelector(opts.subSel);
    const inputEl = dlg.querySelector(opts.inputSel);
    const submitBtn = dlg.querySelector('button[type="submit"]');
    const cancelBtn = dlg.querySelector(opts.cancelSel);

    document.querySelectorAll(opts.openSel).forEach(function (btn) {
      btn.addEventListener('click', function () {
        form.action = btn.dataset.action || '';
        if (titleEl) titleEl.textContent = btn.dataset.heading || opts.defaultTitle;
        if (subEl) subEl.textContent = btn.dataset.prTitle || '';
        if (inputEl) inputEl.value = '';
        const modelSel = form.querySelector('select[name="model"]');
        if (modelSel) modelSel.value = '';
        if (submitBtn) {
          submitBtn.disabled = false;
          submitBtn.textContent = opts.submitLabel;
        }
        dlg.showModal();
        if (inputEl) inputEl.focus();
      });
    });

    dlg.querySelectorAll(opts.presetSel).forEach(function (chip) {
      chip.addEventListener('click', function () {
        if (!inputEl) return;
        const text = chip.dataset[opts.presetKey] || '';
        const cur = inputEl.value.trim();
        inputEl.value = cur ? cur + '\n' + text : text;
        inputEl.focus();
      });
    });

    if (cancelBtn) {
      cancelBtn.addEventListener('click', function () {
        dlg.close();
      });
    }

    dlg.addEventListener('click', function (e) {
      if (e.target === dlg) dlg.close();
    });

    form.addEventListener('submit', function () {
      if (submitBtn) {
        submitBtn.disabled = true;
        submitBtn.textContent = opts.busyLabel;
      }
    });
  }

  wireModal({
    dialogId: 'rework-dialog',
    openSel: '[data-rework-open]',
    titleSel: '[data-rework-title]',
    subSel: '[data-rework-sub]',
    inputSel: 'textarea[name="note"]',
    cancelSel: '[data-rework-cancel]',
    presetSel: '[data-rework-preset]',
    presetKey: 'reworkPreset',
    defaultTitle: 'Request Re-Work',
    submitLabel: 'Send to Autobot',
    busyLabel: 'Drafting & posting…',
  });

  wireModal({
    dialogId: 'frontier-dialog',
    openSel: '[data-frontier-open]',
    titleSel: '[data-frontier-title]',
    subSel: '[data-frontier-sub]',
    inputSel: 'textarea[name="steering"]',
    cancelSel: '[data-frontier-cancel]',
    presetSel: '[data-frontier-preset]',
    presetKey: 'frontierPreset',
    defaultTitle: 'Frontier Review',
    submitLabel: 'Start Frontier Review',
    busyLabel: 'Starting review…',
  });

  wireModal({
    dialogId: 'followup-dialog',
    openSel: '[data-followup-open]',
    titleSel: '[data-followup-title]',
    subSel: '[data-followup-sub]',
    inputSel: 'textarea[name="question"]',
    cancelSel: '[data-followup-cancel]',
    presetSel: '[data-followup-preset]',
    presetKey: 'followupPreset',
    defaultTitle: 'Ask Frontier Follow-up',
    submitLabel: 'Ask Frontier Follow-up',
    busyLabel: 'Starting follow-up…',
  });

  document.querySelectorAll('form[data-confirm]').forEach(function (f) {
    f.addEventListener('submit', function (e) {
      if (!window.confirm(f.dataset.confirm)) {
        e.preventDefault();
      }
    });
  });
})();
