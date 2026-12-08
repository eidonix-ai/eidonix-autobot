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
        form.setAttribute('action', btn.dataset.action || '');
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

  function parseActionResponse(resp) {
    return resp.text().then(function (text) {
      let data = null;
      try {
        data = text ? JSON.parse(text) : null;
      } catch (_) {
        data = null;
      }
      const trimmed = (text || '').trim();
      const plainErr = (!data && trimmed && trimmed[0] !== '<') ? trimmed : '';
      return {
        ok: resp.ok,
        status: resp.status,
        redirected: !!resp.redirected,
        data: data,
        plainErr: plainErr,
      };
    });
  }

  (function wireCharterModal() {
    const dlg = document.getElementById('charter-dialog');
    if (!dlg) return;
    const form = dlg.querySelector('form');
    const subEl = dlg.querySelector('[data-charter-sub]');
    const statusEl = dlg.querySelector('[data-charter-status]');
    const bodyEl = form.querySelector('textarea[name="body"]');
    const revEl = form.querySelector('input[name="base_rev"]');
    const csrfEl = form.querySelector('input[name="csrf"]');
    const submitBtn = dlg.querySelector('[data-charter-submit]');
    const cancelBtn = dlg.querySelector('[data-charter-cancel]');
    let triggerBtn = null;

    function setStatus(msg, tone) {
      if (!statusEl) return;
      if (!msg) {
        statusEl.hidden = true;
        statusEl.textContent = '';
        statusEl.className = 'mr-modal-status';
        return;
      }
      statusEl.hidden = false;
      statusEl.textContent = msg;
      statusEl.className = 'mr-modal-status' + (tone ? ' ' + tone : '');
    }

    document.querySelectorAll('[data-charter-open]').forEach(function (btn) {
      btn.addEventListener('click', function () {
        triggerBtn = btn;
        const getURL = btn.dataset.charterGet || '';
        const saveURL = btn.dataset.charterSave || '';
        const wsName = btn.dataset.charterWs || '';
        form.setAttribute('action', saveURL);
        if (subEl) subEl.textContent = wsName ? wsName + ' · loading…' : 'Loading…';
        bodyEl.value = '';
        bodyEl.disabled = true;
        submitBtn.disabled = true;
        submitBtn.textContent = 'Save Charter';
        setStatus('', '');
        dlg.showModal();

        fetch(getURL, { headers: { Accept: 'application/json' } })
          .then(function (resp) {
            if (!resp.ok) throw new Error('Could not load Workspace Charter (HTTP ' + resp.status + ')');
            return resp.json();
          })
          .then(function (data) {
            revEl.value = String(data.rev || 0);
            bodyEl.value = data.body || '';
            bodyEl.disabled = false;
            submitBtn.disabled = false;
            if (subEl) subEl.textContent = (data.workspace || wsName) + ' · rev ' + (data.rev || 0);
            bodyEl.focus();
          })
          .catch(function (err) {
            bodyEl.disabled = false;
            setStatus(err.message || 'Could not load Workspace Charter.', 'bad');
          });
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

    form.addEventListener('submit', function (e) {
      e.preventDefault();
      submitBtn.disabled = true;
      submitBtn.textContent = 'Saving…';
      setStatus('', '');
      const params = new URLSearchParams();
      params.set('csrf', csrfEl ? csrfEl.value : '');
      params.set('base_rev', revEl ? revEl.value : '0');
      params.set('body', bodyEl ? bodyEl.value : '');

      fetch(form.getAttribute('action') || '', {
        method: 'POST',
        headers: {
          Accept: 'application/json',
          'Content-Type': 'application/x-www-form-urlencoded;charset=UTF-8',
        },
        body: params.toString(),
      })
        .then(parseActionResponse)
        .then(function (res) {
          const data = res.data || {};
          if (res.redirected || !res.ok || typeof data.rev === 'undefined') {
            if (data.current_rev) {
              revEl.value = String(data.current_rev);
            }
            submitBtn.disabled = false;
            submitBtn.textContent = 'Save Charter';
            const msg = res.redirected
              ? 'Your session expired — please reload the page and sign in again.'
              : (data.error || res.plainErr || ('Could not save Workspace Charter (HTTP ' + res.status + ').'));
            setStatus(msg, 'bad');
            return;
          }
          const newRev = data.rev;
          revEl.value = String(newRev);
          if (subEl) subEl.textContent = (data.workspace || '') + ' · rev ' + newRev;
          setStatus('Saved Workspace Charter (rev ' + newRev + ').', 'ok');
          if (triggerBtn) {
            triggerBtn.textContent = 'Edit Workspace Charter (rev ' + newRev + ' ✓)';
          }
          window.setTimeout(function () {
            dlg.close();
            submitBtn.disabled = false;
            submitBtn.textContent = 'Save Charter';
          }, 550);
        })
        .catch(function (err) {
          submitBtn.disabled = false;
          submitBtn.textContent = 'Save Charter';
          setStatus(err.message || 'Network error saving Workspace Charter.', 'bad');
        });
    });
  })();

  (function wireDecisionCards() {
    const forms = document.querySelectorAll('form[data-dec-async]');
    if (!forms.length) return;

    function decrementCounter(el, parens) {
      if (!el) return;
      const m = (el.textContent || '').match(/\d+/);
      if (!m) return;
      const next = Math.max(0, parseInt(m[0], 10) - 1);
      el.textContent = parens ? '(' + next + ')' : String(next);
    }

    forms.forEach(function (form) {
      form.addEventListener('submit', function (e) {
        e.preventDefault();
        const card = form.closest('[data-dec-card]');
        const section = card ? card.closest('[data-dec-section]') : null;
        const kind = section ? section.dataset.decSection : '';
        const errEl = card ? card.querySelector('[data-dec-err]') : null;
        const submitter = e.submitter || null;
        const btns = card ? Array.prototype.slice.call(card.querySelectorAll('button[type="submit"]')) : [];
        const origLabels = btns.map(function (b) { return b.textContent; });

        if (errEl) {
          errEl.hidden = true;
          errEl.textContent = '';
        }
        btns.forEach(function (b) { b.disabled = true; });
        if (submitter) {
          submitter.textContent = 'Working…';
        }

        const fd = new FormData(form);
        if (submitter && submitter.name) {
          fd.set(submitter.name, submitter.value || '');
        }
        const params = new URLSearchParams();
        fd.forEach(function (v, k) {
          params.append(k, String(v));
        });

        // Read the action attribute via getAttribute so child <button name="action"> controls
        // cannot shadow the DOM property into a RadioNodeList.
        const actionURL = form.getAttribute('action') || '';
        fetch(actionURL, {
          method: 'POST',
          headers: {
            Accept: 'application/json',
            'Content-Type': 'application/x-www-form-urlencoded;charset=UTF-8',
          },
          body: params.toString(),
        })
          .then(parseActionResponse)
          .then(function (res) {
            const data = res.data || {};
            if (res.redirected || !res.ok || data.ok !== true) {
              btns.forEach(function (b, idx) {
                b.disabled = false;
                b.textContent = origLabels[idx];
              });
              if (errEl) {
                errEl.hidden = false;
                errEl.textContent = res.redirected
                  ? 'Your session expired — please reload the page and sign in again.'
                  : (data.error || res.plainErr || ('Request failed (HTTP ' + res.status + ').'));
              }
              return;
            }
            if (section) {
              decrementCounter(section.querySelector('[data-dec-section-count]'), true);
            }
            if (kind) {
              decrementCounter(document.querySelector('[data-dec-count="' + kind + '"]'), false);
            }
            decrementCounter(document.querySelector('[data-dec-count="all"]'), false);
            decrementCounter(document.querySelector('[data-dec-count="tab"]'), true);

            if (card) {
              card.classList.add('dec-card-hiding');
              window.setTimeout(function () {
                card.remove();
                if (section && !section.querySelector('[data-dec-card]') && !section.querySelector('.dec-distilling')) {
                  section.hidden = true;
                }
              }, 180);
            }
          })
          .catch(function (err) {
            btns.forEach(function (b, idx) {
              b.disabled = false;
              b.textContent = origLabels[idx];
            });
            if (errEl) {
              errEl.hidden = false;
              errEl.textContent = (err && err.message) ? err.message : 'Network error — please try again.';
            }
          });
      });
    });
  })();
})();
