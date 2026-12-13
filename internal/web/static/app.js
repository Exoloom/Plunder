// Plunder's admin behavior: everything here enhances pages that already work without it.
(() => {
  'use strict';
  const $ = (s, r = document) => r.querySelector(s);
  const $$ = (s, r = document) => Array.from(r.querySelectorAll(s));

  // Announce briefly in a status element, without moving focus.
  function say(el, msg) {
    if (!el) return;
    el.textContent = msg;
    clearTimeout(el.plunderTimer);
    el.plunderTimer = setTimeout(() => { el.textContent = ''; }, 4000);
  }

  let announcer;
  function globalStatus() {
    if (!announcer) {
      announcer = document.createElement('p');
      announcer.className = 'sr-only';
      announcer.setAttribute('role', 'status');
      document.body.append(announcer);
    }
    return announcer;
  }

  async function copy(text) {
    if (!navigator.clipboard || !window.isSecureContext) throw new Error('no clipboard');
    await navigator.clipboard.writeText(text);
  }

  document.addEventListener('focusin', (e) => {
    if (e.target.matches && e.target.matches('[data-select]')) e.target.select();
  });

  document.addEventListener('click', async (e) => {
    const t = e.target;
    const copyBtn = t.closest('[data-copy]');
    if (copyBtn) {
      const input = document.getElementById(copyBtn.dataset.copy);
      const status = $(`[data-copy-status="${copyBtn.dataset.copy}"]`);
      try {
        await copy(input.value);
        say(status, 'Copied.');
      } catch {
        input.focus();
        input.select();
        say(status, 'Copy the selected link.');
      }
      return;
    }
    const copyLink = t.closest('[data-copy-text]');
    if (copyLink) {
      e.preventDefault();
      try {
        await copy(copyLink.dataset.copyText);
        const menu = copyLink.closest('details.menu');
        if (menu) { menu.open = false; menu.querySelector('summary').focus(); }
        say(globalStatus(), 'Copied.');
      } catch {
        // Without clipboard access, the link's own page shows the URL ready to copy.
        location.href = copyLink.href;
      }
      return;
    }
    if (t.closest('[data-close]')) {
      t.closest('dialog')?.close();
      return;
    }
    if (t.closest('.toast-close')) {
      t.closest('.flash')?.remove();
      return;
    }
    for (const d of $$('details.menu[open]')) {
      if (!d.contains(t)) d.open = false;
    }
  });

  document.addEventListener('keydown', (e) => {
    if (e.key !== 'Escape') return;
    const menu = (e.target.closest && e.target.closest('details.menu[open]')) || $('details.menu[open]');
    if (menu && !$('dialog[open]')) {
      menu.open = false;
      menu.querySelector('summary').focus();
    }
  });

  document.addEventListener('change', (e) => {
    if (e.target.matches('[data-autosubmit]')) e.target.form.requestSubmit();
    // Keep the limit editor's override count in step with the Inherit/Custom choices.
    const limits = e.target.closest('#limits');
    const count = limits && limits.querySelector('[data-override-count]');
    if (count) {
      const n = limits.querySelectorAll('input.custom:checked').length;
      count.textContent = n === 1 ? '1 custom limit' : n + ' custom limits';
    }
  });

  // Keep the label of a pending submit steady, block repeats and say what is happening.
  function pending(btn, on) {
    if (!btn || btn.tagName !== 'BUTTON') return;
    btn.setAttribute('aria-busy', on ? 'true' : 'false');
    const out = btn.parentElement && btn.parentElement.querySelector('.pending');
    if (on) {
      setTimeout(() => { btn.disabled = true; }, 0);
      if (out) out.textContent = btn.dataset.pending || 'Saving…';
    } else {
      btn.disabled = false;
      if (out) out.textContent = '';
    }
  }
  document.addEventListener('submit', (e) => {
    if (!e.defaultPrevented) pending(e.submitter, true);
  });
  // Coming back through the history cache must not leave buttons stuck.
  window.addEventListener('pageshow', () => $$('button[aria-busy=true]').forEach((b) => pending(b, false)));

  // Confirmation dialogs arrive as htmx fragments in #dialogs.
  let invoker = null;
  document.addEventListener('htmx:beforeRequest', (e) => {
    const elt = e.detail.elt;
    if (e.detail.target && e.detail.target.id === 'dialogs') {
      const menu = elt.closest('details.menu');
      invoker = menu ? menu.querySelector('summary') : elt;
      if (menu) menu.open = false;
    }
    if (elt.matches('button[data-pending]')) pending(elt, true);
  });
  document.addEventListener('htmx:afterRequest', (e) => {
    const elt = e.detail.elt;
    if (elt.matches('button[data-pending]')) pending(elt, false);
  });
  document.addEventListener('htmx:afterSwap', (e) => {
    if (e.detail.target.id !== 'dialogs') return;
    const dlg = $('#dialogs dialog');
    if (!dlg) return;
    dlg.addEventListener('close', () => {
      dlg.remove();
      if (invoker && invoker.isConnected) invoker.focus();
    });
    dlg.showModal();
    const cancel = dlg.querySelector('[data-close]');
    if (cancel) cancel.focus();
  });

  // After a failed submit, start at the error summary or the first invalid field.
  const invalid = $('#settings-errors') || $('[aria-invalid=true]');
  if (invalid) invalid.focus();

  // Success toasts leave after five seconds unless someone is reading them.
  for (const toast of $$('.toasts .flash')) {
    let timer;
    const arm = () => { timer = setTimeout(() => toast.remove(), 5000); };
    const hold = () => clearTimeout(timer);
    toast.addEventListener('mouseenter', hold);
    toast.addEventListener('focusin', hold);
    toast.addEventListener('mouseleave', arm);
    toast.addEventListener('focusout', arm);
    arm();
  }

  // Dashboard live refresh: every 2 s while visible, unless paused or the admin is in the middle
  // of something the swap would disturb.
  const poll = $('[data-live]');
  if (poll) {
    const status = $('[data-live-status]');
    const time = $('[data-live-time]');
    const toggle = $('[data-live-toggle]');
    const retry = $('[data-live-retry]');
    let paused = false;
    let last = new Date();
    const clock = (d) => d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
    const busy = () => {
      if (document.hidden || paused || $('#content details.menu[open]') || $('dialog[open]')) return true;
      const a = document.activeElement;
      return !!(a && a !== document.body && a.closest('[hx-swap-oob]'));
    };
    const show = (cls, label, detail) => {
      status.className = 'status ' + cls;
      status.textContent = label;
      time.textContent = detail;
    };
    document.addEventListener('htmx:beforeRequest', (e) => {
      const elt = e.detail.elt;
      if ((elt === poll || elt.id === 'traffic') && busy()) e.preventDefault();
    });
    document.addEventListener('htmx:afterRequest', (e) => {
      if (e.detail.elt !== poll) return;
      if (e.detail.successful) {
        last = new Date();
        retry.hidden = true;
        if (!paused) show('ok', 'Live', '');
      } else {
        retry.hidden = false;
        show('warning', 'Not updating', 'Last update ' + clock(last));
      }
    });
    toggle.addEventListener('click', () => {
      paused = !paused;
      toggle.setAttribute('aria-pressed', String(paused));
      const label = paused ? 'Resume live updates' : 'Pause live updates';
      toggle.setAttribute('aria-label', label);
      toggle.title = label;
      if (paused) show('', 'Paused', 'Updated ' + clock(last));
      else show('ok', 'Live', '');
    });
    retry.addEventListener('click', () => {
      htmx.ajax('GET', poll.getAttribute('hx-get'), { source: poll, swap: 'none' });
    });
  }

  // Logs: follow new lines only when asked, and never while text is selected for reading.
  const tail = $('[data-tail-toggle]');
  if (tail) {
    const status = $('[data-tail-status]');
    window.plunderTail = () => tail.getAttribute('aria-pressed') === 'true' && !document.hidden && !String(window.getSelection()).trim();
    tail.addEventListener('click', () => {
      const on = tail.getAttribute('aria-pressed') !== 'true';
      tail.setAttribute('aria-pressed', String(on));
      tail.querySelector('span').textContent = on ? 'Pause' : 'Follow';
      status.className = 'status js-only' + (on ? ' ok' : '');
      status.textContent = on ? 'Following' : 'Paused';
    });
  }

  // After a restart, move on once the server has gone away and answers again.
  const wait = $('[data-restart-wait]');
  if (wait) {
    const started = Date.now();
    const out = $('[data-restart-status]');
    let down = false;
    const failed = () => { down = true; out.textContent = 'Restarting…'; };
    document.addEventListener('htmx:sendError', failed);
    document.addEventListener('htmx:afterRequest', (e) => {
      if (e.detail.elt !== wait) return;
      if (!e.detail.successful) failed();
      else if (down || Date.now() - started > 8000) location.href = wait.dataset.restartWait;
    });
  }
})();
