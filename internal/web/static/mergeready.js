(function () {
  const dlg = document.getElementById('rework-dialog');
  if (dlg) {
    const form = dlg.querySelector('form');
    const titleEl = dlg.querySelector('[data-rework-title]');
    const subEl = dlg.querySelector('[data-rework-sub]');
    const noteEl = dlg.querySelector('textarea[name="note"]');
    const submitBtn = dlg.querySelector('button[type="submit"]');
    const cancelBtn = dlg.querySelector('[data-rework-cancel]');

    document.querySelectorAll('[data-rework-open]').forEach(function (btn) {
      btn.addEventListener('click', function () {
        form.action = btn.dataset.action || '';
        if (titleEl) titleEl.textContent = btn.dataset.heading || 'Request Re-Work';
        if (subEl) subEl.textContent = btn.dataset.prTitle || '';
        if (noteEl) noteEl.value = '';
        if (submitBtn) {
          submitBtn.disabled = false;
          submitBtn.textContent = 'Send to Autobot';
        }
        dlg.showModal();
        if (noteEl) noteEl.focus();
      });
    });

    dlg.querySelectorAll('[data-rework-preset]').forEach(function (chip) {
      chip.addEventListener('click', function () {
        if (!noteEl) return;
        const text = chip.dataset.reworkPreset || '';
        const cur = noteEl.value.trim();
        noteEl.value = cur ? cur + '\n' + text : text;
        noteEl.focus();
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
        submitBtn.textContent = 'Drafting & posting…';
      }
    });
  }

  document.querySelectorAll('form[data-confirm]').forEach(function (f) {
    f.addEventListener('submit', function (e) {
      if (!window.confirm(f.dataset.confirm)) {
        e.preventDefault();
      }
    });
  });
})();
