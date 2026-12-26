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

  wireModal({
    dialogId: 'send-test-dialog',
    openSel: '[data-send-test-open]',
    titleSel: '[data-send-test-title]',
    subSel: '[data-send-test-sub]',
    inputSel: 'textarea[name="note"]',
    cancelSel: '[data-send-test-cancel]',
    presetSel: '[data-send-test-preset]',
    presetKey: 'sendTestPreset',
    defaultTitle: 'Send to Test',
    submitLabel: 'Send to Test',
    busyLabel: 'Sending to test…',
  });
  document.querySelectorAll('[data-send-test-open]').forEach(function (btn) {
    btn.addEventListener('click', function () {
      const dlg = document.getElementById('send-test-dialog');
      if (!dlg) return;
      const hwEl = dlg.querySelector('[data-send-test-hw]');
      const hw = (btn.dataset.hardware || '').trim();
      if (hwEl) {
        if (hw) {
          hwEl.textContent = 'Available online hardware: ' + hw;
          hwEl.hidden = false;
        } else {
          hwEl.textContent = '';
          hwEl.hidden = true;
        }
      }
      const postCb = dlg.querySelector('input[name="post_gh"]');
      if (postCb) postCb.checked = true;
      const useRecBtn = dlg.querySelector('[data-send-test-use-rec]');
      const recText = (btn.dataset.testRec || '').trim();
      if (useRecBtn) {
        useRecBtn.dataset.recText = recText;
        useRecBtn.hidden = !recText;
      }
    });
  });
  (function wireSendTestRecChip() {
    const dlg = document.getElementById('send-test-dialog');
    if (!dlg) return;
    const useRecBtn = dlg.querySelector('[data-send-test-use-rec]');
    const inputEl = dlg.querySelector('textarea[name="note"]');
    if (!useRecBtn || !inputEl) return;
    useRecBtn.addEventListener('click', function () {
      const rec = (useRecBtn.dataset.recText || '').trim();
      if (!rec) return;
      inputEl.value = rec;
      inputEl.focus();
    });
  })();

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

  (function wireBatchActions() {
    const bar = document.querySelector('[data-approved-bar]');
    const copyBtn = document.querySelector('[data-approved-copy]');
    const previewBtn = document.querySelector('[data-approved-preview]');
    const tabsNav = document.querySelector('.mr-tabs');
    const activeShow = tabsNav ? (tabsNav.dataset.activeShow || '') : '';
    const dlg = document.getElementById('approved-prompt-dialog');
    const modalText = dlg ? dlg.querySelector('[data-approved-modal-text]') : null;
    const modalStatus = dlg ? dlg.querySelector('[data-approved-modal-status]') : null;
    const modalCopy = dlg ? dlg.querySelector('[data-approved-modal-copy]') : null;
    const modalClose = dlg ? dlg.querySelector('[data-approved-modal-close]') : null;
    const clearBtn = dlg ? dlg.querySelector('[data-approved-clear]') : null;

    let mergeCount = bar ? Math.max(0, parseInt(bar.dataset.mergeCount || '0', 10) || 0) : 0;
    let closeCount = bar ? Math.max(0, parseInt(bar.dataset.closeCount || '0', 10) || 0) : 0;

    function formatCopyBtnLabel(mc, cc) {
      if (mc > 0 && cc > 0) {
        return 'Copy Agent Prompt (' + mc + ' Merge · ' + cc + ' Close)';
      }
      if (cc > 0) {
        return 'Copy Agent Prompt for Closes (' + cc + ')';
      }
      return 'Copy Agent Prompt for Approved Merges (' + mc + ')';
    }

    function syncCounts(nextMerge, nextClose) {
      mergeCount = Math.max(0, nextMerge);
      closeCount = Math.max(0, nextClose);
      if (bar) {
        bar.dataset.mergeCount = String(mergeCount);
        bar.dataset.closeCount = String(closeCount);
        bar.hidden = (mergeCount + closeCount) === 0;
      }
      const mergeTab = document.querySelector('[data-approved-count="tab"]');
      if (mergeTab) mergeTab.textContent = '(' + mergeCount + ')';
      const closeTab = document.querySelector('[data-close-count="tab"]');
      if (closeTab) closeTab.textContent = '(' + closeCount + ')';
      if (copyBtn && !copyBtn.disabled) {
        copyBtn.textContent = formatCopyBtnLabel(mergeCount, closeCount);
      }
    }

    function setModalStatus(msg, tone) {
      if (!modalStatus) return;
      if (!msg) {
        modalStatus.hidden = true;
        modalStatus.textContent = '';
        modalStatus.className = 'mr-modal-status';
        return;
      }
      modalStatus.hidden = false;
      modalStatus.textContent = msg;
      modalStatus.className = 'mr-modal-status' + (tone ? ' ' + tone : '');
    }

    function fetchPrompt(url) {
      return fetch(url, { headers: { Accept: 'application/json' } }).then(parseActionResponse);
    }

    function copyTextToClipboard(text) {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        return navigator.clipboard.writeText(text);
      }
      return Promise.reject(new Error('Clipboard API unavailable'));
    }

    function applyServerCounts(data) {
      if (data && typeof data.merge_count === 'number' && typeof data.close_count === 'number') {
        syncCounts(data.merge_count, data.close_count);
      } else if (data && typeof data.count === 'number') {
        syncCounts(data.count, closeCount);
      }
    }

    function openPreviewModal(promptURL, preloaded) {
      if (!dlg || !modalText) return;
      setModalStatus('', '');
      if (preloaded && typeof preloaded.prompt === 'string') {
        modalText.value = preloaded.prompt;
        applyServerCounts(preloaded);
        dlg.showModal();
        modalText.focus();
        return;
      }
      modalText.value = 'Loading queued PRs…';
      dlg.showModal();
      fetchPrompt(promptURL)
        .then(function (res) {
          const data = res.data || {};
          if (res.redirected || !res.ok || data.ok !== true) {
            setModalStatus(res.redirected ? 'Your session expired — please reload and sign in again.' : (data.error || res.plainErr || 'Could not load queued agent prompt.'), 'bad');
            modalText.value = '';
            return;
          }
          modalText.value = data.prompt || '';
          applyServerCounts(data);
        })
        .catch(function (err) {
          setModalStatus((err && err.message) ? err.message : 'Network error loading prompt.', 'bad');
          modalText.value = '';
        });
    }

    function clearToggleVisual(cb, toggleSel, bySel, cardClass) {
      if (!cb) return;
      cb.checked = false;
      const t = cb.closest(toggleSel);
      if (t) t.classList.remove('is-checked');
      const byEl = t ? t.querySelector(bySel) : null;
      if (byEl) { byEl.textContent = ''; byEl.hidden = true; }
      const card = cb.closest('[data-pr-card]');
      if (card) card.classList.remove(cardClass);
    }

    function wireBatchCheckbox(opts) {
      document.querySelectorAll(opts.selector).forEach(function (cb) {
        cb.addEventListener('change', function () {
          const want = cb.checked;
          const card = cb.closest('[data-pr-card]');
          const toggle = cb.closest(opts.toggleSel);
          const byEl = toggle ? toggle.querySelector(opts.bySel) : null;
          const otherCb = card ? card.querySelector(opts.otherSelector) : null;
          const errEl = card ? card.querySelector('[data-approve-err]') : null;
          if (errEl) {
            errEl.hidden = true;
            errEl.textContent = '';
          }
          cb.disabled = true;
          if (otherCb) otherCb.disabled = true;

          const params = new URLSearchParams();
          params.set('csrf', cb.dataset.csrf || '');
          params.set('sha', cb.dataset.sha || '');
          params.set(opts.paramName, want ? '1' : '0');

          fetch(cb.dataset.url || '', {
            method: 'POST',
            headers: {
              Accept: 'application/json',
              'Content-Type': 'application/x-www-form-urlencoded;charset=UTF-8',
            },
            body: params.toString(),
          })
            .then(parseActionResponse)
            .then(function (res) {
              cb.disabled = false;
              if (otherCb) otherCb.disabled = false;
              const data = res.data || {};
              if (res.redirected || !res.ok || data.ok !== true) {
                cb.checked = !want;
                if (errEl) {
                  errEl.hidden = false;
                  errEl.textContent = res.redirected
                    ? 'Your session expired — please reload the page and sign in again.'
                    : (data.error || res.plainErr || ('Could not update ' + opts.label + ' (HTTP ' + res.status + ').'));
                }
                return;
              }
              const isOn = !!data[opts.respKey];
              const hadOther = !!(otherCb && otherCb.checked) || !!data.cleared_other;
              if (toggle) toggle.classList.toggle('is-checked', isOn);
              if (card) card.classList.toggle(opts.cardClass, isOn);
              if (byEl) {
                if (isOn && data.by) {
                  byEl.textContent = '· ' + data.by;
                  byEl.hidden = false;
                } else {
                  byEl.textContent = '';
                  byEl.hidden = true;
                }
              }
              if (isOn && otherCb) {
                clearToggleVisual(otherCb, opts.otherToggleSel, opts.otherBySel, opts.otherCardClass);
              }
              if (opts.kind === 'merge') {
                syncCounts(mergeCount + (isOn ? 1 : -1), closeCount - (isOn && hadOther ? 1 : 0));
              } else {
                syncCounts(mergeCount - (isOn && hadOther ? 1 : 0), closeCount + (isOn ? 1 : -1));
              }
              if ((!isOn && activeShow === opts.tabShow) || (isOn && hadOther && activeShow === opts.otherTabShow)) {
                if (card) {
                  card.classList.add('sc-card-hiding');
                  window.setTimeout(function () { card.remove(); }, 180);
                }
              }
            })
            .catch(function (err) {
              cb.disabled = false;
              if (otherCb) otherCb.disabled = false;
              cb.checked = !want;
              if (errEl) {
                errEl.hidden = false;
                errEl.textContent = (err && err.message) ? err.message : ('Network error updating ' + opts.label + '.');
              }
            });
        });
      });
    }

    wireBatchCheckbox({
      kind: 'merge',
      label: 'Merge Approved',
      selector: 'input[data-merge-approve]',
      toggleSel: '.sc-approve-toggle',
      bySel: '[data-approve-by]',
      cardClass: 'is-merge-approved',
      paramName: 'approved',
      respKey: 'approved',
      tabShow: 'approved',
      otherSelector: 'input[data-close-queue]',
      otherToggleSel: '.sc-close-toggle',
      otherBySel: '[data-close-by]',
      otherCardClass: 'is-close-queued',
      otherTabShow: 'close',
    });

    wireBatchCheckbox({
      kind: 'close',
      label: 'Close',
      selector: 'input[data-close-queue]',
      toggleSel: '.sc-close-toggle',
      bySel: '[data-close-by]',
      cardClass: 'is-close-queued',
      paramName: 'closed',
      respKey: 'closed',
      tabShow: 'close',
      otherSelector: 'input[data-merge-approve]',
      otherToggleSel: '.sc-approve-toggle',
      otherBySel: '[data-approve-by]',
      otherCardClass: 'is-merge-approved',
      otherTabShow: 'approved',
    });

    if (copyBtn) {
      copyBtn.addEventListener('click', function () {
        const promptURL = copyBtn.dataset.promptUrl || '';
        copyBtn.disabled = true;
        fetchPrompt(promptURL)
          .then(function (res) {
            const data = res.data || {};
            if (res.redirected || !res.ok || data.ok !== true) {
              copyBtn.disabled = false;
              openPreviewModal(promptURL, null);
              return;
            }
            applyServerCounts(data);
            const count = typeof data.count === 'number' ? data.count : (mergeCount + closeCount);
            if (!count || !data.prompt) {
              copyBtn.disabled = false;
              openPreviewModal(promptURL, data);
              return;
            }
            copyTextToClipboard(data.prompt)
              .then(function () {
                copyBtn.textContent = '✓ Copied prompt (' + count + ' ' + (count === 1 ? 'PR' : 'PRs') + ')';
                window.setTimeout(function () {
                  copyBtn.disabled = false;
                  copyBtn.textContent = formatCopyBtnLabel(mergeCount, closeCount);
                }, 2000);
              })
              .catch(function () {
                copyBtn.disabled = false;
                openPreviewModal(promptURL, data);
                setModalStatus('Select all and press Cmd/Ctrl+C to copy the prompt.', '');
              });
          })
          .catch(function () {
            copyBtn.disabled = false;
            openPreviewModal(promptURL, null);
          });
      });
    }

    if (previewBtn) {
      previewBtn.addEventListener('click', function () {
        openPreviewModal(previewBtn.dataset.promptUrl || '', null);
      });
    }

    if (modalClose && dlg) {
      modalClose.addEventListener('click', function () { dlg.close(); });
    }
    if (dlg) {
      dlg.addEventListener('click', function (e) {
        if (e.target === dlg) dlg.close();
      });
    }
    if (modalCopy && modalText) {
      modalCopy.addEventListener('click', function () {
        const text = modalText.value || '';
        if (!text) return;
        copyTextToClipboard(text)
          .then(function () {
            setModalStatus('Copied agent prompt to clipboard.', 'ok');
          })
          .catch(function () {
            modalText.focus();
            modalText.select();
            setModalStatus('Clipboard access blocked — press Cmd/Ctrl+C to copy.', '');
          });
      });
    }
    if (clearBtn) {
      clearBtn.addEventListener('click', function () {
        if (!window.confirm('Clear all Merge Approved and Close checkmarks in this view?')) {
          return;
        }
        clearBtn.disabled = true;
        const params = new URLSearchParams();
        params.set('csrf', clearBtn.dataset.csrf || '');
        if (clearBtn.dataset.ws) params.set('ws', clearBtn.dataset.ws);
        fetch(clearBtn.dataset.clearUrl || '', {
          method: 'POST',
          headers: {
            Accept: 'application/json',
            'Content-Type': 'application/x-www-form-urlencoded;charset=UTF-8',
          },
          body: params.toString(),
        })
          .then(parseActionResponse)
          .then(function (res) {
            clearBtn.disabled = false;
            const data = res.data || {};
            if (res.redirected || !res.ok || data.ok !== true) {
              setModalStatus(data.error || res.plainErr || 'Could not clear queued actions.', 'bad');
              return;
            }
            document.querySelectorAll('input[data-merge-approve]').forEach(function (cb) {
              clearToggleVisual(cb, '.sc-approve-toggle', '[data-approve-by]', 'is-merge-approved');
              const card = cb.closest('[data-pr-card]');
              if (card && activeShow === 'approved') card.remove();
            });
            document.querySelectorAll('input[data-close-queue]').forEach(function (cb) {
              clearToggleVisual(cb, '.sc-close-toggle', '[data-close-by]', 'is-close-queued');
              const card = cb.closest('[data-pr-card]');
              if (card && activeShow === 'close') card.remove();
            });
            syncCounts(0, 0);
            if (modalText) modalText.value = 'No pull requests are currently marked Merge Approved or Close.';
            setModalStatus(data.message || 'Cleared all queued selections.', 'ok');
          })
          .catch(function (err) {
            clearBtn.disabled = false;
            setModalStatus((err && err.message) ? err.message : 'Network error clearing queued selections.', 'bad');
          });
      });
    }
  })();

  (function wireApproveCIModal() {
    const copyPromptBtn = document.querySelector('[data-ci-approve-copy]');
    const copyScriptBtn = document.querySelector('[data-ci-approve-script]');
    const previewBtn = document.querySelector('[data-ci-approve-preview]');
    const dlg = document.getElementById('ci-approve-dialog');
    const modalText = dlg ? dlg.querySelector('[data-ci-modal-text]') : null;
    const modalStatus = dlg ? dlg.querySelector('[data-ci-modal-status]') : null;
    const modalCount = dlg ? dlg.querySelector('[data-ci-modal-count]') : null;
    const modalCopy = dlg ? dlg.querySelector('[data-ci-modal-copy]') : null;
    const modalClose = dlg ? dlg.querySelector('[data-ci-modal-close]') : null;
    const modeBtns = dlg ? dlg.querySelectorAll('[data-ci-mode]') : [];
    if (!copyPromptBtn && !copyScriptBtn && !previewBtn) return;

    let cachedData = null;
    let currentMode = 'prompt';

    function copyText(text) {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        return navigator.clipboard.writeText(text);
      }
      return Promise.reject(new Error('Clipboard API unavailable'));
    }

    function setStatus(msg, tone) {
      if (!modalStatus) return;
      if (!msg) {
        modalStatus.hidden = true;
        modalStatus.textContent = '';
        modalStatus.className = 'mr-modal-status';
        return;
      }
      modalStatus.hidden = false;
      modalStatus.textContent = msg;
      modalStatus.className = 'mr-modal-status' + (tone ? ' ' + tone : '');
    }

    function applyMode(mode) {
      currentMode = mode === 'script' ? 'script' : 'prompt';
      modeBtns.forEach(function (b) {
        b.classList.toggle('active', b.dataset.ciMode === currentMode);
      });
      if (modalCopy) {
        modalCopy.textContent = currentMode === 'script' ? 'Copy gh Script' : 'Copy Agent Prompt';
      }
      if (modalText && cachedData) {
        modalText.value = currentMode === 'script' ? (cachedData.script || '') : (cachedData.prompt || '');
      }
    }

    function fetchCI(url) {
      return fetch(url, { headers: { Accept: 'application/json' } }).then(parseActionResponse);
    }

    function openModal(url, mode, preloaded) {
      if (!dlg || !modalText) return;
      setStatus('', '');
      applyMode(mode || 'prompt');
      if (preloaded && typeof preloaded.prompt === 'string') {
        cachedData = preloaded;
        applyMode(currentMode);
        if (modalCount) modalCount.textContent = (preloaded.count || 0) + ' Merge-Ready PR' + (preloaded.count === 1 ? '' : 's');
        dlg.showModal();
        modalText.focus();
        return;
      }
      cachedData = null;
      modalText.value = 'Loading Merge-Ready PRs awaiting CI approval…';
      if (modalCount) modalCount.textContent = '';
      dlg.showModal();
      fetchCI(url)
        .then(function (res) {
          const data = res.data || {};
          if (res.redirected || !res.ok || data.ok !== true) {
            setStatus(res.redirected ? 'Your session expired — please reload and sign in again.' : (data.error || res.plainErr || 'Could not load CI approval prompt.'), 'bad');
            modalText.value = '';
            return;
          }
          cachedData = data;
          applyMode(currentMode);
          if (modalCount) modalCount.textContent = (data.count || 0) + ' Merge-Ready PR' + (data.count === 1 ? '' : 's');
        })
        .catch(function (err) {
          setStatus((err && err.message) ? err.message : 'Network error loading CI approval prompt.', 'bad');
          modalText.value = '';
        });
    }

    function wireDirectCopy(btn, mode) {
      if (!btn) return;
      const origLabel = btn.textContent;
      btn.addEventListener('click', function () {
        const url = btn.dataset.promptUrl || '';
        btn.disabled = true;
        fetchCI(url)
          .then(function (res) {
            const data = res.data || {};
            if (res.redirected || !res.ok || data.ok !== true) {
              btn.disabled = false;
              openModal(url, mode, null);
              return;
            }
            const text = mode === 'script' ? data.script : data.prompt;
            const count = typeof data.count === 'number' ? data.count : 0;
            if (!count || !text) {
              btn.disabled = false;
              openModal(url, mode, data);
              return;
            }
            copyText(text)
              .then(function () {
                btn.textContent = mode === 'script'
                  ? '✓ Copied gh script (' + count + ' ' + (count === 1 ? 'PR' : 'PRs') + ')'
                  : '✓ Copied CI prompt (' + count + ' ' + (count === 1 ? 'PR' : 'PRs') + ')';
                window.setTimeout(function () {
                  btn.disabled = false;
                  btn.textContent = origLabel;
                }, 2000);
              })
              .catch(function () {
                btn.disabled = false;
                openModal(url, mode, data);
                setStatus('Select all and press Cmd/Ctrl+C to copy.', '');
              });
          })
          .catch(function () {
            btn.disabled = false;
            openModal(url, mode, null);
          });
      });
    }

    wireDirectCopy(copyPromptBtn, 'prompt');
    wireDirectCopy(copyScriptBtn, 'script');

    if (previewBtn) {
      previewBtn.addEventListener('click', function () {
        openModal(previewBtn.dataset.promptUrl || '', 'prompt', null);
      });
    }
    modeBtns.forEach(function (b) {
      b.addEventListener('click', function () {
        setStatus('', '');
        applyMode(b.dataset.ciMode || 'prompt');
      });
    });
    if (modalClose && dlg) {
      modalClose.addEventListener('click', function () { dlg.close(); });
    }
    if (dlg) {
      dlg.addEventListener('click', function (e) {
        if (e.target === dlg) dlg.close();
      });
    }
    if (modalCopy && modalText) {
      modalCopy.addEventListener('click', function () {
        const text = modalText.value || '';
        if (!text) return;
        copyText(text)
          .then(function () {
            setStatus(currentMode === 'script' ? 'Copied gh CLI script to clipboard.' : 'Copied CI approval agent prompt to clipboard.', 'ok');
          })
          .catch(function () {
            modalText.focus();
            modalText.select();
            setStatus('Clipboard access blocked — press Cmd/Ctrl+C to copy.', '');
          });
      });
    }
  })();
})();
