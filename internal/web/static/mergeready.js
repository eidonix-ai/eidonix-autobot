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

  (function wireMergeApproved() {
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

    function currentApprovedCount() {
      const el = document.querySelector('[data-approved-count="btn"]') || document.querySelector('[data-approved-count="tab"]');
      if (!el) return 0;
      const m = (el.textContent || '').match(/\d+/);
      return m ? parseInt(m[0], 10) : 0;
    }

    function setApprovedCount(next) {
      const n = Math.max(0, next);
      const btnCount = document.querySelector('[data-approved-count="btn"]');
      if (btnCount) btnCount.textContent = String(n);
      const tabCount = document.querySelector('[data-approved-count="tab"]');
      if (tabCount) tabCount.textContent = '(' + n + ')';
      if (bar) bar.hidden = n === 0;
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

    function openPreviewModal(promptURL, preloaded) {
      if (!dlg || !modalText) return;
      setModalStatus('', '');
      if (preloaded && typeof preloaded.prompt === 'string') {
        modalText.value = preloaded.prompt;
        if (typeof preloaded.count === 'number') setApprovedCount(preloaded.count);
        dlg.showModal();
        modalText.focus();
        modalText.select();
        return;
      }
      modalText.value = 'Loading approved PRs…';
      dlg.showModal();
      fetchPrompt(promptURL)
        .then(function (res) {
          const data = res.data || {};
          if (res.redirected || !res.ok || data.ok !== true) {
            setModalStatus(res.redirected ? 'Your session expired — please reload and sign in again.' : (data.error || res.plainErr || 'Could not load approved merges prompt.'), 'bad');
            modalText.value = '';
            return;
          }
          modalText.value = data.prompt || '';
          if (typeof data.count === 'number') setApprovedCount(data.count);
        })
        .catch(function (err) {
          setModalStatus((err && err.message) ? err.message : 'Network error loading prompt.', 'bad');
          modalText.value = '';
        });
    }

    document.querySelectorAll('input[data-merge-approve]').forEach(function (cb) {
      cb.addEventListener('change', function () {
        const want = cb.checked;
        const card = cb.closest('[data-pr-card]');
        const toggle = cb.closest('.sc-approve-toggle');
        const byEl = toggle ? toggle.querySelector('[data-approve-by]') : null;
        const errEl = card ? card.querySelector('[data-approve-err]') : null;
        if (errEl) {
          errEl.hidden = true;
          errEl.textContent = '';
        }
        cb.disabled = true;

        const params = new URLSearchParams();
        params.set('csrf', cb.dataset.csrf || '');
        params.set('sha', cb.dataset.sha || '');
        params.set('approved', want ? '1' : '0');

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
            const data = res.data || {};
            if (res.redirected || !res.ok || data.ok !== true) {
              cb.checked = !want;
              if (errEl) {
                errEl.hidden = false;
                errEl.textContent = res.redirected
                  ? 'Your session expired — please reload the page and sign in again.'
                  : (data.error || res.plainErr || ('Could not update Merge Approved (HTTP ' + res.status + ').'));
              }
              return;
            }
            const isApproved = !!data.approved;
            if (toggle) toggle.classList.toggle('is-checked', isApproved);
            if (card) card.classList.toggle('is-merge-approved', isApproved);
            if (byEl) {
              if (isApproved && data.by) {
                byEl.textContent = '· ' + data.by;
                byEl.hidden = false;
              } else {
                byEl.textContent = '';
                byEl.hidden = true;
              }
            }
            setApprovedCount(currentApprovedCount() + (isApproved ? 1 : -1));
            if (!isApproved && activeShow === 'approved' && card) {
              card.classList.add('sc-card-hiding');
              window.setTimeout(function () { card.remove(); }, 180);
            }
          })
          .catch(function (err) {
            cb.disabled = false;
            cb.checked = !want;
            if (errEl) {
              errEl.hidden = false;
              errEl.textContent = (err && err.message) ? err.message : 'Network error updating Merge Approved.';
            }
          });
      });
    });

    if (copyBtn) {
      copyBtn.addEventListener('click', function () {
        const promptURL = copyBtn.dataset.promptUrl || '';
        const origHTML = copyBtn.innerHTML;
        copyBtn.disabled = true;
        fetchPrompt(promptURL)
          .then(function (res) {
            const data = res.data || {};
            if (res.redirected || !res.ok || data.ok !== true) {
              copyBtn.disabled = false;
              openPreviewModal(promptURL, null);
              return;
            }
            const count = typeof data.count === 'number' ? data.count : currentApprovedCount();
            setApprovedCount(count);
            if (!count || !data.prompt) {
              copyBtn.disabled = false;
              openPreviewModal(promptURL, data);
              return;
            }
            copyTextToClipboard(data.prompt)
              .then(function () {
                copyBtn.textContent = '✓ Copied prompt (' + count + ' ' + (count === 1 ? 'PR' : 'PRs') + ')';
                window.setTimeout(function () {
                  copyBtn.innerHTML = origHTML;
                  setApprovedCount(count);
                  copyBtn.disabled = false;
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
        if (!window.confirm('Clear the Merge Approved checkmark from all approved PRs in this view?')) {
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
              setModalStatus(data.error || res.plainErr || 'Could not clear approvals.', 'bad');
              return;
            }
            document.querySelectorAll('input[data-merge-approve]').forEach(function (cb) {
              cb.checked = false;
              const toggle = cb.closest('.sc-approve-toggle');
              if (toggle) toggle.classList.remove('is-checked');
              const byEl = toggle ? toggle.querySelector('[data-approve-by]') : null;
              if (byEl) { byEl.textContent = ''; byEl.hidden = true; }
              const card = cb.closest('[data-pr-card]');
              if (card) {
                card.classList.remove('is-merge-approved');
                if (activeShow === 'approved') card.remove();
              }
            });
            setApprovedCount(0);
            if (modalText) modalText.value = 'No pull requests are currently marked Merge Approved.';
            setModalStatus(data.message || 'Cleared all approvals.', 'ok');
          })
          .catch(function (err) {
            clearBtn.disabled = false;
            setModalStatus((err && err.message) ? err.message : 'Network error clearing approvals.', 'bad');
          });
      });
    }
  })();
})();
