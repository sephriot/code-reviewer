var evtSource;

function connectSSE() {
  if (evtSource) {
    evtSource.close();
  }
  evtSource = new EventSource('/events');
  evtSource.onmessage = function(e) {
    try {
      const event = JSON.parse(e.data);
      handleEvent(event);
    } catch (err) {
      console.error('SSE parse error', err);
    }
  };
}

function disconnectSSE() {
  if (evtSource) {
    evtSource.close();
    evtSource = null;
  }
}

window.addEventListener('beforeunload', disconnectSSE);

document.addEventListener('DOMContentLoaded', function() {
  if (window.Notification?.permission === 'default') {
    Notification.requestPermission();
  }
  consumeFlashToast();
  connectSSE();
  initMuteToggle();
  initActiveNav();
});

function initActiveNav() {
  const path = window.location.pathname || '/';
  document.querySelectorAll('.nav-links a[data-nav]').forEach(function(a) {
    const nav = a.getAttribute('data-nav');
    const active = nav === '/' ? path === '/' : path === nav || path.indexOf(nav + '/') === 0;
    a.classList.toggle('active', active);
  });
}

async function initMuteToggle() {
  const el = document.getElementById('mute-notifications');
  const wrap = document.getElementById('mute-toggle');
  if (!el || !wrap) return;

  function applyMuteUI(muted) {
    el.checked = muted;
    wrap.classList.toggle('is-muted', muted);
    const label = wrap.querySelector('.mute-toggle-label');
    if (label) {
      label.textContent = muted ? (label.dataset.off || 'Muted') : (label.dataset.on || 'Sound on');
    }
  }

  el.disabled = true;
  try {
    const res = await fetch('/api/notifications/mute');
    if (!res.ok) throw new Error();
    applyMuteUI((await res.json()).muted);
  } catch {
    showToast('Could not load sound settings. Reload to retry.', 'error');
    return;
  }
  el.disabled = false;
  el.addEventListener('change', async function() {
    const muted = el.checked;
    el.disabled = true;
    applyMuteUI(muted);
    try {
      const res = await fetch('/api/notifications/mute', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ muted })
      });
      if (!res.ok) throw new Error();
      applyMuteUI((await res.json()).muted);
    } catch {
      applyMuteUI(!muted);
      showToast('Could not save sound settings.', 'error');
    } finally {
      el.disabled = false;
    }
  });
}

function showToast(message, type) {
  const toast = document.createElement('div');
  toast.className = 'toast toast-' + (type || 'info');
  toast.textContent = message;
  document.body.appendChild(toast);
  setTimeout(function() { toast.remove(); }, 5000);
}

function flashToast(message, type) {
  try {
    sessionStorage.setItem('cr-toast', JSON.stringify({
      message: message,
      type: type || 'info'
    }));
  } catch (e) {}
}

function consumeFlashToast() {
  try {
    const raw = sessionStorage.getItem('cr-toast');
    if (!raw) return;
    sessionStorage.removeItem('cr-toast');
    const data = JSON.parse(raw);
    if (data && data.message) {
      showToast(data.message, data.type);
    }
  } catch (e) {}
}

async function runAction(url, opts) {
  opts = opts || {};
  try {
    const res = await fetch(url, {
      method: opts.method || 'POST',
      headers: opts.headers,
      body: opts.body
    });
    if (!res.ok) {
      const body = (await res.text()).trim();
      showToast(body || ('Request failed (' + res.status + ')'), 'error');
      return false;
    }
    if (opts.successMessage) {
      if (opts.reload || opts.redirect) {
        flashToast(opts.successMessage, 'success');
      } else {
        showToast(opts.successMessage, 'success');
      }
    }
    if (opts.reload) {
      location.reload();
    } else if (opts.redirect) {
      location.href = opts.redirect;
    }
    return true;
  } catch (err) {
    showToast(String(err.message || err), 'error');
    return false;
  }
}

function handleEvent(event) {
  const followUp = document.querySelector('[data-follow-up-pr]');
  if (followUp && event.PR && Number(followUp.dataset.followUpPr) === event.PR.id) {
    if (event.Type === 'review_start') {
      followUp.querySelector('strong').textContent = 'Follow-up running';
    } else if (['review_success', 'review_fail', 'review_cancel', 'human_review_needed', 'changes_requested'].includes(event.Type)) {
      location.reload();
    }
  }
  const msg = event.Message || event.Type;
  showToast(msg, event.Type);
  const title = 'Code Reviewer';

  if (window.Notification?.permission === 'granted') {
    let n;
    try {
      n = new Notification(title, { body: msg });
    } catch (err) {
      console.warn('Desktop notification unavailable', err);
      return;
    }
    const prURL = event.PR ? '/' + event.PR.repo.split('/').map(encodeURIComponent).join('/') + '/pull/' + event.PR.pr_number + '/' : null;
    if (prURL) {
      n.onclick = function() { window.open(prURL, '_blank'); this.close(); };
    }
  }
}

async function removeQueueItem(id, btn) {
  if (btn) btn.disabled = true;
  try {
    const res = await fetch('/api/review-request/' + id, { method: 'DELETE' });
    if (!res.ok) {
      const body = await res.text();
      alert('Failed to remove queue item: ' + (body || res.status));
      if (btn) btn.disabled = false;
      return;
    }
    const li = btn && btn.closest ? btn.closest('li') : null;
    if (li) li.remove();
  } catch (err) {
    alert('Failed to remove queue item: ' + err);
    if (btn) btn.disabled = false;
  }
}
