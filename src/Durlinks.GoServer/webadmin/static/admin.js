// Admin console frontend script: SSR pages + a few fetch interactions (the .NET version's code-behind equivalent)
(function () {
  'use strict';

  var TOKEN_KEY = 'durlinks_token';
  function token() { return localStorage.getItem(TOKEN_KEY) || ''; }

  // ---------- Basics ----------
  window.go = function (href) { location.href = href; };
  var loggingOut = false;
  window.logout = function () {
    if (loggingOut) return;
    loggingOut = true;
    // Bump the server-side TokenVersion first to revoke issued Bearer tokens; then clear local credentials and go to the login page.
    // Don't use api() here: on 401 api() would call logout() again, forming a recursion.
    fetch('/api/auth/logout', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Authorization': 'Bearer ' + token() }
    }).then(function (r) {
      // A 401 means the credentials were already invalid, so navigating is safe; on 500 / network errors, GET /console/logout
      // doesn't clear the HttpOnly cookie, and navigating would leave "UI logged out but cookie still alive", so stay and retry.
      if (!r.ok && r.status !== 401) throw new Error('logout failed');
      try { localStorage.clear(); } catch (e) {}
      location.href = '/console/logout';
    }).catch(function () {
      loggingOut = false;
      if (window.flash) window.flash('退出失败，请重试', true);
    });
  };

  // Sidebar focus helpers: the new-library form sits at the bottom of the list and
  // the reload used to jump back to the top, so scroll to what the user just acted on.
  (function () {
    var nameInput = document.getElementById('libNewName');
    if (nameInput) {
      setTimeout(function () {
        nameInput.scrollIntoView({ block: 'center' });
        nameInput.focus();
      }, 60);
      return;
    }
    try {
      var target = sessionStorage.getItem('libScrollTo');
      if (target) {
        sessionStorage.removeItem('libScrollTo');
        var card = document.querySelector('.lib-card[data-lib-id="' + target + '"]');
        if (card) {
          setTimeout(function () {
            card.scrollIntoView({ block: 'center' });
            card.classList.add('lib-flash');
            setTimeout(function () { card.classList.remove('lib-flash'); }, 1200);
          }, 80);
        }
      }
    } catch (e) { }
  })();

  var flashTimer = null;
  window.flash = function (msg, isErr) {
    var bar = document.getElementById('flashBar');
    if (!bar) return;
    bar.textContent = msg;
    bar.className = 'flash-bar' + (isErr ? ' err' : '');
    bar.hidden = false;
    clearTimeout(flashTimer);
    flashTimer = setTimeout(function () { bar.hidden = true; }, isErr ? 4200 : 2400);
  };

  // A reverse proxy answers with an HTML error page (502/504) instead of JSON.
  // The old code did r.json().catch(function () { return {}; }) and threw the body
  // away, so a gateway timeout surfaced as a bare "识别失败" with no cause at all.
  function httpFailureMessage(status, raw) {
    var known = {
      400: '请求参数不正确', 401: '登录已失效', 403: '没有权限', 404: '接口不存在',
      408: '请求超时', 413: '内容过大', 429: '请求过于频繁',
      500: '服务端内部错误', 502: '网关错误（上游服务不可达）',
      503: '服务暂不可用', 504: '网关超时（上游未在规定时间内返回）'
    };
    var head = 'HTTP ' + status + (known[status] ? ' ' + known[status] : '');
    var text = (raw || '').replace(/\s+/g, ' ').trim();
    // An HTML page is the proxy's own error document, not a message meant for the admin
    if (!text || text.charAt(0) === '<') return head;
    return head + '：' + text.slice(0, 160);
  }

  function api(path, method, body) {
    return fetch(path, {
      method: method,
      headers: { 'Content-Type': 'application/json', 'Authorization': 'Bearer ' + token() },
      body: body === undefined ? null : JSON.stringify(body)
    }).then(function (r) {
      if (r.status === 401) {
        var err = new Error('登录已失效');
        err.authFailed = true;
        logout();
        throw err;
      }
      return r.text().then(function (raw) {
        var data = {};
        if (raw) {
          try { data = JSON.parse(raw); }
          catch (e) { data = { message: httpFailureMessage(r.status, raw) }; }
        } else if (!r.ok) {
          data = { message: httpFailureMessage(r.status, '') };
        }
        return { ok: r.ok, status: r.status, data: data };
      });
    }).catch(function (e) {
      // 401 has already triggered navigation; hand control back to the caller to stop the flow. Other failures
      // (offline, DNS, timeout) are turned into a "failure result" instead of a rejection — otherwise the
      // button-restoration code in the caller's .then never runs and the UI stays stuck on "Saving...".
      if (e && e.authFailed) throw e;
      return { ok: false, status: 0, data: { message: '网络异常，未能连上服务端（' + (e && e.message ? e.message : '请求被中断') + '）' } };
    });
  }

  // Password fields inside modals start as type=text (with data-secret): right after page load the DOM contains no password field,
  // so Chrome won't classify the whole page as a login form, and plain inputs like search/filter won't pop saved credentials.
  // Switch back to password when the corresponding modal opens; restore to text and clear on close.
  function revealSecrets(root) {
    var list = (root || document).querySelectorAll('input[data-secret]');
    for (var i = 0; i < list.length; i++) list[i].type = 'password';
  }
  function hideSecrets() {
    var list = document.querySelectorAll('input[data-secret]');
    for (var i = 0; i < list.length; i++) { list[i].type = 'text'; list[i].value = ''; }
  }

  window.closeModal = function (id) {
    var m = document.getElementById(id);
    if (m) m.style.display = 'none';
    hideSecrets();
  };

  // Modals only close via the top-right × (and each modal's own "Cancel" button).
  // Clicking the blank backdrop does NOT close them — an explicit product requirement: a stray click outside
  // during data entry must not wipe what has already been filled in. No backdrop click listeners are attached here on purpose;
  // when text is drag-selected inside an element and released over the backdrop, the browser dispatches the click
  // to the common ancestor (the backdrop), so click-based checks would mis-close; coordinate checks are skipped too.

  function show(id, text) {
    var el = document.getElementById(id);
    if (!el) { flash(text, true); return; }
    el.textContent = text;
    el.className = (el.className.indexOf('err') >= 0 ? el.className : 'msg err');
    el.style.display = '';
  }

  // When not logged in (cookie expired), go straight back to the login page
  if (!token()) { location.href = '/'; return; }

  // Single implementation for every fold toggle (nav / publish libraries / category options).
  // Toggles a class in place (no reload); the URL query is rewritten with replaceState so
  // the state still survives a refresh, and the server renders the same classes on load.
  window.toggleFold = function (btn) {
    var key = (btn && btn.getAttribute('data-fold')) || 'nav';
    var u = new URL(location.href);
    var folded = u.searchParams.get(key) === '1';
    if (folded) u.searchParams.delete(key);
    else u.searchParams.set(key, '1');
    try { history.replaceState(null, '', u.toString()); } catch (e) { }
    applyFold(key, !folded, btn);
  };
  function applyFold(key, folded, btn) {
    if (key === 'nav') {
      var consoleEl = document.querySelector('.console');
      if (consoleEl) consoleEl.classList.toggle('nav-folded', folded);
    } else if (key === 'fold') {
      var layout = document.querySelector('.publish-layout');
      var col = document.querySelector('.lib-column');
      if (layout) layout.classList.toggle('lib-folded', folded);
      if (col) col.classList.toggle('folded', folded);
    } else if (key === 'cfold') {
      var catLayout = document.querySelector('.cat-layout');
      var catCol = document.querySelector('.cat-options-column');
      if (catLayout) catLayout.classList.toggle('lib-folded', folded);
      if (catCol) catCol.classList.toggle('folded', folded);
    }
    if (btn) btn.textContent = folded ? '»' : '«';
  }

  // ---------- Publish management: filters / pagination ----------
  function withParam(k, v, resetPage) {
    var u = new URL(location.href);
    if (v === '' || v === null || v === undefined) u.searchParams.delete(k);
    else u.searchParams.set(k, v);
    if (resetPage) u.searchParams.delete('page');
    u.searchParams.delete('edit');
    location.href = u.toString();
  }
  window.applySearch = function (v) { withParam('q', (v || '').trim(), true); };
  window.applyFilter = function (k, v) { withParam(k, (v || '').trim(), true); };
  window.applySrc = function (v) { window.applyFilter('src', v); };
  window.applySize = function (v) { withParam('size', v, true); };
  window.applyPage = function (v) { withParam('page', v, false); };

  // Checkbox selection
  function selectedIds() {
    var out = [], boxes = document.querySelectorAll('.row-check');
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) out.push(Number(boxes[i].value));
    return out;
  }
  function refreshSel() {
    var ids = selectedIds();
    var el = document.getElementById('selCount');
    if (el) el.textContent = String(ids.length);
    var scope = document.getElementById('enrichScope');
    if (scope) scope.textContent = ids.length ? ('✦ AI 补料（已选 ' + ids.length + ' 条）') : '✦ AI 补料';
    var all = document.getElementById('checkAll');
    if (!all) return;
    var boxes = document.querySelectorAll('.row-check'), on = 0;
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) on++;
    all.checked = boxes.length > 0 && on === boxes.length;
    all.indeterminate = on > 0 && on < boxes.length;
  }
  var checkAll = document.getElementById('checkAll');
  if (checkAll) checkAll.addEventListener('change', function () {
    var boxes = document.querySelectorAll('.row-check');
    for (var i = 0; i < boxes.length; i++) boxes[i].checked = checkAll.checked;
    refreshSel();
  });
  document.addEventListener('change', function (e) {
    if (e.target && e.target.classList && e.target.classList.contains('row-check')) refreshSel();
  });
  refreshSel();

  function needSel() {
    var ids = selectedIds();
    if (!ids.length) { flash('请先勾选链接', true); return null; }
    return ids;
  }
  function reloadSoon(msg, ms) {
    if (msg) flash(msg);
    setTimeout(function () { location.reload(); }, ms || 650);
  }

  window.batchHidden = function (hide) {
    var ids = needSel(); if (!ids) return;
    api('/api/admin/links/batch/hidden', 'PATCH', { ids: ids, hidden: hide }).then(function (r) {
      if (r.ok) reloadSoon('已' + (hide ? '隐藏' : '显示') + ' ' + (r.data.affected || ids.length) + ' 条');
      else flash(r.data.message || '操作失败', true);
    });
  };
  window.batchDel = function () {
    var ids = needSel(); if (!ids) return;
    ask('批量删除', '将删除选中的 ' + ids.length + ' 条链接（软删除，界面不再展示）。', 'delete', '', function () {
      api('/api/admin/links/batch', 'DELETE', { ids: ids }).then(function (r) {
        if (r.ok) reloadSoon('已删除 ' + (r.data.affected || ids.length) + ' 条');
        else flash(r.data.message || '删除失败', true);
      });
    });
  };
  window.transfer = function (isCopy) {
    var ids = needSel(); if (!ids) return;
    var sel = document.getElementById('targetLib');
    var target = sel ? Number(sel.value) : 0;
    if (!target) { flash('请选择目标发布库', true); return; }
    api('/api/admin/links/' + (isCopy ? 'copy' : 'move'), 'POST', { ids: ids, targetLibraryId: target })
      .then(function (r) {
        if (r.ok) reloadSoon('已' + (isCopy ? '复制' : '移动') + ' ' + (r.data.affected || r.data.copied || ids.length) + ' 条');
        else flash(r.data.message || '操作失败', true);
      });
  };

  window.setHidden = function (id, hide) {
    api('/api/admin/links/' + id + '/hidden', 'PATCH', { hidden: hide }).then(function (r) {
      if (r.ok) location.reload(); else flash(r.data.message || '操作失败', true);
    });
  };

  // ---------- Submission management ----------
  window.approveSubmission = function (id) {
    api('/api/admin/submissions/' + id + '/approve', 'POST').then(function (r) {
      if (r.ok) reloadSoon('已通过，链接已显示在用户端');
      else flash(r.data.message || '操作失败', true);
    });
  };
  window.rejectSubmission = function (id) {
    ask('拒绝投稿', '拒绝后这条投稿不会出现在用户端，仍可在「已拒绝」里查看。', 'delete', '', function () {
      api('/api/admin/submissions/' + id + '/reject', 'POST').then(function (r) {
        if (r.ok) reloadSoon('已拒绝这条投稿');
        else flash(r.data.message || '操作失败', true);
      });
    });
  };
  window.delOne = function (id) {
    ask('删除链接', '确定删除这条链接？软删除后界面不再展示。', 'delete', '', function () {
      api('/api/admin/links/' + id, 'DELETE').then(function (r) {
        if (r.ok) reloadSoon('已删除'); else flash(r.data.message || '删除失败', true);
      });
    });
  };
  window.enrichOne = function (id) {
    flash('AI 补料中…');
    api('/api/admin/ai/enrich/' + id, 'POST').then(function (r) {
      if (r.ok) reloadSoon('补料完成：' + ((r.data.tags || []).join('、') || '无标签'));
      else flash(r.data.message || '补料失败', true);
    });
  };
  window.exportLinks = function () {
    var lib = new URL(location.href).searchParams.get('lib');
    location.href = '/api/admin/ai/enrich/export' + (lib ? '?libraryId=' + lib : '');
  };

  // ---------- AI enrichment help bubble ----------
  function closeEnrichHelp() {
    var pop = document.getElementById('enrichHelpPop');
    var btn = document.getElementById('enrichHelp');
    if (!pop || !btn) return;
    pop.style.display = 'none';
    btn.setAttribute('aria-expanded', 'false');
  }
  window.toggleEnrichHelp = function (e) {
    if (e && e.stopPropagation) e.stopPropagation();
    var pop = document.getElementById('enrichHelpPop');
    var btn = document.getElementById('enrichHelp');
    if (!pop || !btn) return;
    var show = pop.style.display !== 'block';
    pop.style.display = show ? 'block' : 'none';
    btn.setAttribute('aria-expanded', show ? 'true' : 'false');
  };
  document.addEventListener('click', function (e) {
    var btn = document.getElementById('enrichHelp');
    if (btn && !btn.contains(e.target)) closeEnrichHelp();
  });
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape') {
      // Close the top-most open dialog first (category-new, then manage-libraries), then the help popover
      var catNew = document.getElementById('catNewModal');
      if (catNew && catNew.style.display !== 'none') { closeModal('catNewModal'); return; }
      var manage = document.getElementById('libOrderModal');
      if (manage && manage.style.display !== 'none') { closeLibOrder(); return; }
      closeEnrichHelp();
    }
  });

  // ---------- Batch AI enrichment ----------
  function pollEnrich() {
    var bar = document.getElementById('enrichProgress');
    var startBtn = document.getElementById('enrichStart');
    var cancelBtn = document.getElementById('enrichCancel');
    function tick() {
      fetch('/api/admin/ai/enrich/batch/status', { headers: { 'Authorization': 'Bearer ' + token() } })
        .then(function (r) { return r.json(); })
        .then(function (s) {
          if (bar) {
            bar.style.display = '';
            bar.textContent = (s.selected ? '已选 ' + s.selected + ' · ' : '') +
              s.processed + '/' + s.total + '  ✓' + s.succeeded + '  ✗' + s.failed + '  ⊘' + s.skipped +
              (s.message ? '  ' + s.message : '');
          }
          if (cancelBtn) cancelBtn.style.display = s.running ? '' : 'none';
          if (startBtn) startBtn.disabled = !!s.running;
          if (s.running) setTimeout(tick, 1200);
          else if (s.processed > 0) setTimeout(function () { location.reload(); }, 900);
        })
        .catch(function () { if (startBtn) startBtn.disabled = false; });
    }
    tick();
  }
  window.startEnrich = function () {
    var ids = selectedIds(); // table selection takes priority: enrich only the checked links
    var lim = Number((document.getElementById('enrichLimit') || {}).value || 0);
    if (!(lim > 0)) lim = 100;
    if (lim > 100000) lim = 100000;
    var mode = (document.getElementById('enrichMode') || {}).value || 'missing';
    var run = function () {
      var payload = ids.length
        ? { linkIds: ids, mode: mode, concurrency: 3 }
        : { mode: mode, limit: lim, concurrency: 3 };
      api('/api/admin/ai/enrich/batch', 'POST', payload).then(function (r) {
        if (!r.ok) { flash(r.data.message || '启动失败', true); return; }
        pollEnrich();
      });
    };
    if (mode === 'all') {
      var msg = ids.length
        ? '已选 ' + ids.length + ' 条，将覆盖这 ' + ids.length + ' 条的已有摘要并追加标签，确定继续？'
        : '「全部」会覆盖已有摘要并追加标签，确定继续？';
      ask('批量补料（全部）', msg, 'confirm', '', run);
    } else run();
  };
  window.cancelEnrich = function () {
    api('/api/admin/ai/enrich/batch/cancel', 'POST').then(function () { pollEnrich(); });
  };
  if (document.getElementById('enrichProgress')) {
    fetch('/api/admin/ai/enrich/batch/status', { headers: { 'Authorization': 'Bearer ' + token() } })
      .then(function (r) { return r.json(); })
      .then(function (s) { if (s.running) pollEnrich(); })
      .catch(function () {});
  }

  // ---------- Generic confirmation modal ----------
  var askHandler = null;
  function ask(title, message, kind, value, onConfirm) {
    document.getElementById('askTitle').textContent = title;
    document.getElementById('askMessage').textContent = message;
    document.getElementById('askRenameBox').style.display = kind === 'rename' ? '' : 'none';
    var input = document.getElementById('askValue');
    input.value = value || '';
    var btn = document.getElementById('askConfirm');
    btn.className = kind === 'delete' ? 'danger-solid' : 'primary';
    btn.textContent = '确认';
    askHandler = onConfirm;
    document.getElementById('askModal').style.display = 'flex';
    if (kind === 'rename') setTimeout(function () { input.focus(); input.select(); }, 30);
  }
  window.ask = ask;
  var askConfirmBtn = document.getElementById('askConfirm');
  if (askConfirmBtn) askConfirmBtn.addEventListener('click', function () {
    var fn = askHandler; askHandler = null;
    var v = document.getElementById('askValue').value;
    closeModal('askModal');
    if (fn) fn(v);
  });

  // ---------- Libraries: inline create / inline edit / delete / channels (same as the .NET version) ----------
  function libPayload(nameId, descId, webId, clientId) {
    return {
      name: (document.getElementById(nameId).value || '').trim(),
      description: (document.getElementById(descId).value || '').trim(),
      visibleOnWeb: document.getElementById(webId).checked,
      visibleOnClient: document.getElementById(clientId).checked
    };
  }
  window.saveLibInline = function (id) {
    var payload = libPayload('libEditName', 'libEditDesc', 'libEditWeb', 'libEditClient');
    if (!payload.name) { show('libEditMsg', '名称不能为空'); return; }
    api('/api/admin/libraries/' + id, 'PUT', payload).then(function (r) {
      if (!r.ok) { show('libEditMsg', r.data.message || '保存失败'); return; }
      // Drop libedit so the edit form does not reopen after the reload
      var u = new URL(location.href);
      u.searchParams.delete('libedit');
      try { sessionStorage.setItem('libScrollTo', String(id)); } catch (e) { }
      location.href = u.toString();
    });
  };
  window.saveLibNew = function () {
    var payload = libPayload('libNewName', 'libNewDesc', 'libNewWeb', 'libNewClient');
    if (!payload.name) { show('libNewMsg', '名称不能为空'); return; }
    api('/api/admin/libraries', 'POST', payload).then(function (r) {
      if (!r.ok) { show('libNewMsg', r.data.message || '保存失败'); return; }
      // Success: drop libnew from the URL (otherwise the empty form reopens on
      // reload) and jump into the new library; remember it so the sidebar can
      // scroll to the new card instead of jumping back to the top.
      var u = new URL(location.href);
      u.searchParams.delete('libnew');
      if (r.data && r.data.id) {
        u.searchParams.set('lib', String(r.data.id));
        u.searchParams.set('page', '0');
        try { sessionStorage.setItem('libScrollTo', String(r.data.id)); } catch (e) { }
      }
      location.href = u.toString();
    });
  };
  var libDelId = 0;
  window.openLibDelete = function (btn) {
    libDelId = btn.getAttribute('data-id');
    var name = btn.getAttribute('data-name') || '', count = btn.getAttribute('data-count') || '0';
    document.getElementById('libDelWarn').textContent = '将删除发布库「' + name + '」及其下 ' + count + ' 条链接（软删除，界面上不可恢复）。';
    document.getElementById('libDelPwd').value = '';
    document.getElementById('libDelMsg').style.display = 'none';
    document.getElementById('libDelModal').style.display = 'flex';
    revealSecrets(document.getElementById('libDelModal'));
    setTimeout(function () { document.getElementById('libDelPwd').focus(); }, 30);
  };
  window.confirmLibDelete = function () {
    var pwd = document.getElementById('libDelPwd').value || '';
    if (!pwd) { show('libDelMsg', '请输入当前账号密码'); return; }
    var btn = document.getElementById('libDelConfirm');
    btn.disabled = true; btn.textContent = '删除中…';
    api('/api/admin/libraries/' + libDelId + '/delete', 'POST', { password: pwd }).then(function (r) {
      btn.disabled = false; btn.textContent = '确认删除';
      if (r.ok) { closeModal('libDelModal'); reloadSoon('已删除，连带软删除 ' + (r.data.deletedLinks || 0) + ' 条链接', 900); }
      else show('libDelMsg', r.data.message || '删除失败');
    });
  };
  window.toggleChannel = function (id, isWeb) {
    fetch('/api/admin/libraries', { headers: { 'Authorization': 'Bearer ' + token() } })
      .then(function (r) { return r.json(); })
      .then(function (list) {
        var lib = (list || []).filter(function (x) { return String(x.id) === String(id); })[0];
        if (!lib) { flash('发布库不存在', true); return; }
        api('/api/admin/libraries/' + id, 'PUT', {
          name: lib.name,
          description: lib.description || '',
          visibleOnWeb: isWeb ? !lib.visibleOnWeb : lib.visibleOnWeb,
          visibleOnClient: isWeb ? lib.visibleOnClient : !lib.visibleOnClient
        }).then(function (r) {
          if (r.ok) location.reload(); else flash(r.data.message || '切换失败', true);
        });
      });
  };

  // ---------- All-libraries control: toggle every library's visibility on one channel at once ----------
  // All-on: one click → hide all; all-off or "partial": one click → show all (idempotent global setting; click again to undo)
  window.toggleAllChannels = function (isWeb, el) {
    if (!el) {
      var pills = document.querySelectorAll('.lib-manage-all .ch-pill');
      el = pills[isWeb ? 0 : 1];
    }
    if (!el) return;
    var want = el.getAttribute('data-state') !== 'on';
    el.disabled = true;
    api('/api/admin/libraries/channel', 'POST', {
      channel: isWeb ? 'web' : 'client',
      visible: want
    }).then(function (r) {
      if (r.ok) { flash((r.data && r.data.message) || '已更新全部发布库'); location.reload(); }
      else { el.disabled = false; flash((r.data && r.data.message) || '切换失败', true); }
    }).catch(function () { el.disabled = false; flash('网络异常，请重试', true); });
  };

  // ---------- Manage-libraries modal: inline rename / channel switch ----------
  // Row state lives in data-* attributes so rename and channel toggles never
  // overwrite each other (the PUT carries the full library payload).
  function libRow(el) { return el.closest ? el.closest('.lib-order-item') : null; }
  function libRowPayload(row) {
    return {
      name: row.getAttribute('data-name') || '',
      description: row.getAttribute('data-desc') || '',
      visibleOnWeb: row.getAttribute('data-web') === 'true',
      visibleOnClient: row.getAttribute('data-client') === 'true'
    };
  }
  window.libManageRename = function (input) {
    var row = libRow(input);
    if (!row) return;
    var name = (input.value || '').trim();
    if (!name) { flash('名称不能为空', true); input.value = row.getAttribute('data-name') || ''; return; }
    if (name === row.getAttribute('data-name')) return;
    var payload = libRowPayload(row);
    payload.name = name;
    api('/api/admin/libraries/' + row.getAttribute('data-id'), 'PUT', payload).then(function (r) {
      if (r.ok) {
        row.setAttribute('data-name', name);
        var del = row.querySelector('.lib-order-ops .danger');
        if (del) del.setAttribute('data-name', name);
        flash('已改名：' + name + '（刷新后左侧列表同步）');
      } else {
        input.value = row.getAttribute('data-name') || '';
        flash((r.data && r.data.message) || '改名失败', true);
      }
    }).catch(function () { input.value = row.getAttribute('data-name') || ''; flash('网络异常，请重试', true); });
  };
  window.libManageToggle = function (btn) {
    var row = libRow(btn);
    if (!row) return;
    var isWeb = btn.getAttribute('data-ch') === 'web';
    var payload = libRowPayload(row);
    if (isWeb) { payload.visibleOnWeb = !payload.visibleOnWeb; } else { payload.visibleOnClient = !payload.visibleOnClient; }
    if (!payload.name) { flash('发布库名称缺失，请刷新后重试', true); return; }
    btn.disabled = true;
    api('/api/admin/libraries/' + row.getAttribute('data-id'), 'PUT', payload).then(function (r) {
      btn.disabled = false;
      if (r.ok) {
        row.setAttribute('data-web', String(payload.visibleOnWeb));
        row.setAttribute('data-client', String(payload.visibleOnClient));
        btn.className = 'ch-pill ' + (isWeb ? (payload.visibleOnWeb ? 'on' : 'off') : (payload.visibleOnClient ? 'on' : 'off'));
      } else {
        flash((r.data && r.data.message) || '切换失败', true);
      }
    }).catch(function () { btn.disabled = false; flash('网络异常，请重试', true); });
  };

  // ---------- Library ordering ----------
  // Drag by the grip on the card's left: saved on drop, reloaded to restore on failure
  (function () {
    var list = document.querySelector('.lib-list');
    if (!list) return;
    var dragging = null, startIds = '';
    function ids() {
      var out = [], cards = list.querySelectorAll('.lib-card[data-lib-id]');
      for (var i = 0; i < cards.length; i++) out.push(Number(cards[i].getAttribute('data-lib-id')));
      return out;
    }
    list.addEventListener('dragstart', function (e) {
      var grip = e.target.closest ? e.target.closest('.lib-grip') : null;
      if (!grip) return;
      dragging = grip.closest('.lib-card');
      if (!dragging) return;
      startIds = ids().join(',');
      dragging.classList.add('dragging');
      if (e.dataTransfer) {
        e.dataTransfer.effectAllowed = 'move';
        try { e.dataTransfer.setData('text/plain', dragging.getAttribute('data-lib-id') || ''); } catch (err) {}
        try { e.dataTransfer.setDragImage(dragging, 18, 18); } catch (err) {}
      }
    });
    list.addEventListener('dragover', function (e) {
      if (!dragging) return;
      e.preventDefault();
      if (e.dataTransfer) e.dataTransfer.dropEffect = 'move';
      var over = e.target.closest ? e.target.closest('.lib-card[data-lib-id]') : null;
      if (!over || over === dragging) return;
      var r = over.getBoundingClientRect();
      list.insertBefore(dragging, (e.clientY - r.top) > r.height / 2 ? over.nextSibling : over);
    });
    list.addEventListener('drop', function (e) { if (dragging) e.preventDefault(); });
    list.addEventListener('dragend', function () {
      if (!dragging) return;
      dragging.classList.remove('dragging');
      dragging = null;
      if (ids().join(',') === startIds) return;
      api('/api/admin/libraries/order', 'POST', { ids: ids() }).then(function (r) {
        if (r.ok) flash('发布库顺序已保存');
        else { flash((r.data && r.data.message) || '顺序保存失败，已还原', true); location.reload(); }
      }).catch(function () { flash('网络异常，已还原顺序', true); location.reload(); });
    });
  })();

  function libOrderItems() {
    return [].slice.call(document.querySelectorAll('#libOrderList .lib-order-item'));
  }
  function syncLibOrderButtons() {
    var items = libOrderItems();
    for (var i = 0; i < items.length; i++) {
      var up = items[i].querySelector('.lib-order-ops button[data-dir="-1"]');
      var down = items[i].querySelector('.lib-order-ops button[data-dir="1"]');
      if (up) up.disabled = i === 0;
      if (down) down.disabled = i === items.length - 1;
    }
  }
  window.openLibOrder = function () {
    var modal = document.getElementById('libOrderModal');
    if (!modal) return;
    modal.style.display = 'flex';
    syncLibOrderButtons();
  };
  window.closeLibOrder = function () {
    var modal = document.getElementById('libOrderModal');
    if (modal) modal.style.display = 'none';
  };
  window.moveLibOrder = function (btn, dir) {
    var item = btn.closest('.lib-order-item');
    var list = document.getElementById('libOrderList');
    if (!item || !list) return;
    if (dir < 0) {
      var prev = item.previousElementSibling;
      if (prev) list.insertBefore(item, prev);
    } else {
      var next = item.nextElementSibling;
      if (next) list.insertBefore(next, item);
    }
    syncLibOrderButtons();
  };
  window.saveLibOrder = function () {
    var items = libOrderItems(), ids = [];
    for (var i = 0; i < items.length; i++) ids.push(Number(items[i].getAttribute('data-id')));
    if (!ids.length) return;
    var btn = document.querySelector('#libOrderModal .modal-foot .primary');
    if (btn) { btn.disabled = true; btn.textContent = '保存中…'; }
    api('/api/admin/libraries/order', 'POST', { ids: ids }).then(function (r) {
      if (r.ok) { closeLibOrder(); reloadSoon('发布库顺序已保存'); }
      else {
        if (btn) { btn.disabled = false; btn.textContent = '保存'; }
        flash((r.data && r.data.message) || '保存失败', true);
      }
    }).catch(function () {
      if (btn) { btn.disabled = false; btn.textContent = '保存'; }
      flash('网络异常，请重试', true);
    });
  };
  // Dragging inside the modal list
  (function () {
    var list = document.getElementById('libOrderList');
    if (!list) return;
    var dragEl = null;
    list.addEventListener('dragstart', function (e) {
      dragEl = e.target.closest ? e.target.closest('.lib-order-item') : null;
      if (!dragEl) return;
      dragEl.classList.add('dragging');
      if (e.dataTransfer) e.dataTransfer.effectAllowed = 'move';
    });
    list.addEventListener('dragover', function (e) {
      if (!dragEl) return;
      e.preventDefault();
      var over = e.target.closest ? e.target.closest('.lib-order-item') : null;
      if (!over || over === dragEl) return;
      var r = over.getBoundingClientRect();
      list.insertBefore(dragEl, (e.clientY - r.top) > r.height / 2 ? over.nextSibling : over);
    });
    list.addEventListener('dragend', function () {
      if (dragEl) dragEl.classList.remove('dragging');
      dragEl = null;
      syncLibOrderButtons();
    });
  })();

  // ---------- Link create / edit ----------
  function toggleNetdiskRow() {
    var t = document.getElementById('lfLinkType').value;
    document.getElementById('lfNetdiskRow').style.display = (t === '网盘') ? '' : 'none';
  }
  window.toggleNetdiskRow = toggleNetdiskRow;

  // ---------- Multi-select chips (group / platform / tags) ----------
  // Values are written back to a hidden input (comma-separated); saveLink still reads the original fields, so the API contract is unchanged.
  // Instantiated per element: the edit modal uses fixed ids, each new draft row gets its own set.
  // opts.max = 1 turns it into a single-value picker (link type): same menu, but a new
  // choice replaces the old one instead of appending.
  //
  // Every committed value is a real, clickable chip, never dead text:
  //   · click a chip       -> edit it in place (Enter/blur commits, Esc cancels, emptying it deletes it)
  //   · click its ×        -> drop just that one
  //   · click the box      -> existing values; picked ones are ticked and stay clickable (click to un-pick)
  //   · type + Enter/click -> add one entry immediately, without waiting for the rest of the form
  // `values` is the single source of truth and the hidden input is rewritten on every change,
  // so partial input is never lost and flush() can commit a half-finished inline edit.
  function createMulti(root, listId, hidden, opts) {
    if (!root || !hidden) return null;
    opts = opts || {};
    var max = Number(opts.max) > 0 ? Number(opts.max) : 0;
    var input = root.querySelector('.multi-input');
    var menu = root.querySelector('.multi-menu');
    var chips = root.querySelector('.multi-chips');
    var ph = input ? input.placeholder : '';
    // Narrow cells (draft rows) override the "click to change" hint with a short
    // symbol, otherwise the text is clipped to an unreadable two characters.
    var filledHint = root.getAttribute('data-hint') || (max === 1 ? '点击更换' : '继续添加…');
    var values = [];
    var editing = -1;   // index of the chip whose inline editor is open
    var armed = -1;     // index marked by one Backspace: the next press removes it
    var dupTimer = 0;

    // Commas/semicolons are the separators the server splits on, so a single entry may
    // not contain them: collapse them into a space instead of truncating the text.
    // Existing values are otherwise kept verbatim (no space squeezing) so a save cannot
    // silently rewrite data the user did not touch.
    function clean(v) {
      return String(v == null ? '' : v).replace(/[,;，；\t\r\n]+/g, ' ').trim();
    }
    function splitList(s) {
      return String(s || '').split(/[,;，；\n\r]/).map(clean).filter(Boolean);
    }
    function dedupe(list) {
      var out = [];
      for (var i = 0; i < list.length; i++) if (list[i] && out.indexOf(list[i]) < 0) out.push(list[i]);
      return out;
    }
    // IME guard: with a Chinese input method Enter first accepts the candidate, so
    // committing on isComposing would swallow the text the user just typed.
    function isComposing(e) { return e.isComposing || e.keyCode === 229; }

    function options() {
      var dl = document.getElementById(listId), out = [];
      if (dl) {
        var os = dl.querySelectorAll('option');
        for (var i = 0; i < os.length; i++) {
          var v = clean(os[i].value || '');
          if (v && out.indexOf(v) < 0) out.push(v);
        }
      }
      return out;
    }

    function markDup(i) {
      var c = chips.querySelector('.multi-chip[data-index="' + i + '"]');
      if (!c) return;
      c.classList.add('dup');
      clearTimeout(dupTimer);
      dupTimer = setTimeout(function () { c.classList.remove('dup'); }, 1200);
    }

    function renderChips() {
      chips.innerHTML = '';
      values.forEach(function (v, i) {
        var c = document.createElement('span');
        c.className = 'multi-chip' + (i === editing ? ' editing' : '') + (i === armed ? ' armed' : '');
        c.setAttribute('data-index', String(i));
        if (i === editing) {
          var box = document.createElement('input');
          box.type = 'text';
          box.className = 'multi-chip-edit';
          box.value = v;
          box.setAttribute('aria-label', '编辑词条 ' + v);
          box.style.width = Math.max(30, Math.min(220, String(v).length * 8 + 16)) + 'px';
          box.addEventListener('click', function (e) { e.stopPropagation(); });
          box.addEventListener('keydown', function (e) {
            if (isComposing(e)) return;
            if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); commitEdit(i, box.value); }
            else if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); cancelEdit(); }
          });
          // Committing re-renders (the node is gone), so only a genuine "walked away" blur gets here.
          box.addEventListener('blur', function () {
            setTimeout(function () { if (editing === i) commitEdit(i, box.value); }, 0);
          });
          c.appendChild(box);
          chips.appendChild(c);
          setTimeout(function () {
            box.focus();
            try { box.setSelectionRange(box.value.length, box.value.length); } catch (err) {}
          }, 0);
          return;
        }
        c.setAttribute('role', 'button');
        c.setAttribute('tabindex', '0');
        c.title = '点击编辑，× 删除';
        var t = document.createElement('span'); t.textContent = v;
        var x = document.createElement('button');
        x.type = 'button'; x.className = 'multi-x'; x.textContent = '×';
        x.title = '删除「' + v + '」';
        x.setAttribute('aria-label', '删除 ' + v);
        x.addEventListener('click', function (e) {
          e.preventDefault(); e.stopPropagation();
          // Commit a sibling's open editor first, then remove by value so the index is still right.
          flushEdit();
          var at = values.indexOf(v);
          if (at >= 0) removeAt(at);
        });
        c.appendChild(t); c.appendChild(x);
        c.addEventListener('click', function (e) {
          if (e.target === x) return;
          e.preventDefault(); e.stopPropagation();
          // Another chip may still be open in its inline editor: commit that one first,
          // then re-resolve this chip's index (a commit can renumber the list).
          flushEdit();
          var at = values.indexOf(v);
          if (at >= 0) startEdit(at);
        });
        c.addEventListener('keydown', function (e) {
          if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); startEdit(i); }
          else if (e.key === 'Delete' || e.key === 'Backspace') { e.preventDefault(); removeAt(i); }
        });
        chips.appendChild(c);
      });
    }

    function commit(vals) {
      vals = dedupe((vals || []).map(clean).filter(Boolean));
      if (max > 0 && vals.length > max) vals = vals.slice(vals.length - max);
      values = vals;
      editing = -1;
      armed = -1;
      hidden.value = vals.join(',');
      renderChips();
      // Keep an explicit hint inside the box: an empty transparent input next to
      // chips looked like plain text and users thought the field was read-only.
      if (input) input.placeholder = vals.length ? filledHint : ph;
      // Hidden inputs do not emit events; draft rows rely on change to reveal the
      // netdisk fields, and the edit dialog reuses the same listener contract.
      hidden.dispatchEvent(new Event('change', { bubbles: true }));
      if (opts.onCommit) opts.onCommit(vals.slice());
      if (menu.classList.contains('open')) renderMenu(); else menu.innerHTML = '';
    }

    function startEdit(i) {
      if (i < 0 || i >= values.length) return;
      flushEdit();                     // no-op unless another chip was already open
      if (i >= values.length) return;  // that flush may have shortened the list
      menu.classList.remove('open');
      editing = i; armed = -1;
      renderChips();
    }
    function cancelEdit() {
      editing = -1;
      renderChips();
      if (input) input.focus();
    }
    function commitEdit(i, raw) {
      if (editing !== i) return;
      var next = clean(raw);
      if (!next) { removeAt(i); return; }             // emptied on purpose -> delete just this entry
      var dup = false;
      for (var k = 0; k < values.length; k++) if (k !== i && values[k] === next) { dup = true; break; }
      if (dup) {                                       // never overwrite an existing entry
        editing = -1; renderChips(); markDup(i);
        if (input) input.focus();
        return;
      }
      var copy = values.slice();
      copy[i] = next;
      commit(copy);
      if (input) input.focus();
    }
    function removeAt(i) {
      if (i < 0 || i >= values.length) return;
      commit(values.filter(function (_, k) { return k !== i; }));
      if (input) input.focus();
    }
    // Commits the chip that is currently open for inline editing (if any).
    function flushEdit() {
      if (editing < 0) return;
      var box = chips.querySelector('.multi-chip.editing .multi-chip-edit');
      commitEdit(editing, box ? box.value : values[editing]);
    }
    function armRemove() {
      if (!values.length) return;
      if (armed === values.length - 1) { removeAt(armed); return; }
      armed = values.length - 1;
      renderChips();
    }

    function placeMenu() {
      // Draft lists/modals are all overflow:auto and would clip an absolute menu; use fixed positioning throughout.
      var r = root.getBoundingClientRect();
      var w = Math.max(r.width, 180);
      menu.style.position = 'fixed';
      menu.style.right = 'auto';
      menu.style.bottom = 'auto';
      menu.style.marginTop = '0';
      menu.style.width = w + 'px';
      menu.style.left = Math.min(r.left, window.innerWidth - w - 8) + 'px';
      var h = menu.offsetHeight || 190;
      if (r.bottom + h + 8 > window.innerHeight && r.top > h + 8) {
        menu.style.top = (r.top - h - 4) + 'px';
      } else {
        menu.style.top = (r.bottom + 4) + 'px';
      }
    }
    function renderMenu() {
      var kw = (input.value || '').trim().toLowerCase();
      var all = options();
      var matched = all.filter(function (v) { return !kw || v.toLowerCase().indexOf(kw) >= 0; });
      // Picked values stay listed (ticked): an existing entry can be clicked again to
      // un-pick it, instead of having to delete and retype the whole thing.
      var picked = matched.filter(function (v) { return values.indexOf(v) >= 0; });
      var fresh = matched.filter(function (v) { return values.indexOf(v) < 0; });
      var typed = clean(input.value || '');
      menu.innerHTML = '';
      function row(v, on) {
        var d = document.createElement('div');
        d.className = 'multi-opt' + (on ? ' on' : '');
        var tick = document.createElement('span'); tick.className = 'tick'; tick.textContent = on ? '✓' : '+';
        var s = document.createElement('span'); s.textContent = v;
        d.appendChild(tick); d.appendChild(s);
        d.addEventListener('mousedown', function (e) { e.preventDefault(); });  // keep the keyboard in the box
        d.addEventListener('click', function (e) {
          e.stopPropagation();
          if (on && max !== 1) commit(values.filter(function (w) { return w !== v; }));
          else commit(values.concat([v]));
          input.value = '';
          if (menu.classList.contains('open')) renderMenu();
          input.focus();
        });
        menu.appendChild(d);
      }
      picked.forEach(function (v) { row(v, true); });
      fresh.slice(0, 200).forEach(function (v) { row(v, false); });
      // Mouse-only path for a brand-new value: clicking the row adds it, no Enter needed.
      if (typed && all.indexOf(typed) < 0 && values.indexOf(typed) < 0) {
        var d2 = document.createElement('div');
        d2.className = 'multi-opt new';
        var n1 = document.createElement('span'); n1.className = 'tick'; n1.textContent = '＋';
        var n2 = document.createElement('span'); n2.textContent = '新建「' + typed + '」';
        d2.appendChild(n1); d2.appendChild(n2);
        d2.addEventListener('mousedown', function (e) { e.preventDefault(); });
        d2.addEventListener('click', function (e) { e.stopPropagation(); addTyped(); });
        menu.appendChild(d2);
      }
      if (!menu.children.length) {
        var e3 = document.createElement('div'); e3.className = 'multi-empty';
        e3.textContent = max === 1 ? '暂无可选项，直接输入后回车' : '暂无可选项，输入后回车，或点「新建」';
        menu.appendChild(e3);
      }
      menu.classList.add('open');
      placeMenu();
    }
    function addTyped() {
      var parts = splitList(input.value);
      if (!parts.length) return;
      var next = values.slice();
      parts.forEach(function (p) { if (next.indexOf(p) < 0) next.push(p); });
      input.value = '';
      commit(next);
      input.focus();
    }
    // Clicking the box must always reopen the menu. focus() alone is not enough:
    // after Esc (or any close that keeps focus) the input is already focused, so
    // no focus event fires and the dropdown looked dead.
    root.addEventListener('click', function (e) {
      // Chips own their clicks (edit/delete); stealing focus here would kill the inline editor.
      if (e.target.closest && e.target.closest('.multi-chip')) return;
      if (e.target !== input) input.focus();
      if (!menu.classList.contains('open')) renderMenu();
    });
    input.addEventListener('focus', renderMenu);
    input.addEventListener('input', function () {
      if (armed >= 0) { armed = -1; renderChips(); }
      renderMenu();
    });
    input.addEventListener('keydown', function (e) {
      if (isComposing(e)) return;   // never eat the Enter that accepts an IME candidate
      if (e.key === 'Enter') { e.preventDefault(); addTyped(); }
      else if (e.key === 'Escape') {
        if (armed >= 0) { armed = -1; renderChips(); }
        menu.classList.remove('open');
      }
      else if (e.key === 'Backspace' && !input.value && values.length) {
        // First Backspace arms the last chip (dashed, struck through); a second press
        // removes it. No more silent data loss from a stray Backspace.
        e.preventDefault(); armRemove();
      }
    });
    // Must use the capture phase: the modal container has onclick="event.stopPropagation()",
    // so bubble-phase document listeners never see clicks inside the modal and the menu would never close.
    document.addEventListener('click', function (e) {
      if (!root.contains(e.target) && !menu.contains(e.target)) menu.classList.remove('open');
    }, true);
    // Clicking the modal backdrop/scrollbar etc. also counts as "clicked elsewhere": capture-phase fallback, collapse on blur
    input.addEventListener('blur', function () {
      setTimeout(function () {
        if (document.activeElement !== input) menu.classList.remove('open');
      }, 120);
    });
    // The menu must follow container scrolling: collapsing outright would mis-close it from "scroll on focus"
    window.addEventListener('scroll', function () {
      if (menu.classList.contains('open')) placeMenu();
    }, true);
    window.addEventListener('resize', function () {
      if (menu.classList.contains('open')) placeMenu();
    });
    var api = {
      set: function (s) { commit(splitList(s)); },
      get: function () { return values.slice(); },
      // Commits an in-progress inline edit so saveLink cannot drop a half-edited chip.
      flush: function () { flushEdit(); },
      isEditing: function () { return editing >= 0; }
    };
    root.__multiApi = api;
    return api;
  }

  // Commits every pending inline chip edit inside `scope` before a save/duplicate reads the hidden inputs.
  function flushMultis(scope) {
    var roots = (scope || document).querySelectorAll('.multi');
    for (var i = 0; i < roots.length; i++) {
      var api = roots[i].__multiApi;
      if (api) api.flush();
    }
  }

  var multis = {
    // Link type used to be a native <select>: it could not accept a new value, so
    // an unknown type was silently rewritten to 普通网址 on save. The picker keeps
    // the dropdown but allows typing a new form.
    type: createMulti(document.getElementById('msType'), 'cat-linktype-list', document.getElementById('lfLinkType'), { max: 1, onCommit: toggleNetdiskRow }),
    group: createMulti(document.getElementById('msGroup'), 'cat-group-list', document.getElementById('lfGroup')),
    platform: createMulti(document.getElementById('msPlatform'), 'cat-platform-list', document.getElementById('lfPlatform')),
    tags: createMulti(document.getElementById('msTags'), 'cat-tag-list', document.getElementById('lfTags'))
  };

  // Multi-selects in draft rows: each row's .multi[data-list] pairs with its in-row hidden input
  function initRowMultis(row) {
    var list = row.querySelectorAll('.multi[data-list]');
    for (var i = 0; i < list.length; i++) {
      var m = list[i];
      var hidden = m.querySelector('input[type=hidden]');
      var max = Number(m.getAttribute('data-max') || 0);
      var api = createMulti(m, m.getAttribute('data-list'), hidden, { max: max });
      if (api) api.set(hidden.value || '');
    }
  }


  // Link type options are provided by the template's datalist#cat-linktype-list (same source as the server's .Cats.LinkTypes)
  var draftSeq = 0;
  // Dynamically inserted inputs must carry anti-autofill markers in their HTML: by the time the MutationObserver adds them,
  // the browser has already written the saved account (v1.8.33 only scans the first paint and misses dynamic rows).
  var AF = ' autocomplete="off" data-form-type="other" data-lpignore="true" data-1p-ignore="true" data-bwignore="true" spellcheck="false"';
  // Auto-grow: the input expands as content wraps, scrolling internally after 132px.
  function growArea(el) {
    if (!el) return;
    el.style.height = 'auto';
    el.style.height = Math.min(el.scrollHeight + 2, 132) + 'px';
  }
  function bindAutoGrow(root) {
    var list = (root || document).querySelectorAll('textarea.d-auto');
    for (var i = 0; i < list.length; i++) {
      (function (el) {
        if (el.getAttribute('data-grow') === '1') { growArea(el); return; }
        el.setAttribute('data-grow', '1');
        el.addEventListener('input', function () { growArea(el); });
        growArea(el);
      })(list[i]);
    }
  }
  window.bindAutoGrow = bindAutoGrow;

  function draftRowHTML(opt) {
    opt = opt || {};
    // All text columns use auto-growing textareas: long titles, many tags and multi-line sub links wrap directly,
    // instead of being squeezed into a horizontal scrollbar like an input.
    function ta(cls, ph, title, val) {
      return '<textarea class="' + cls + ' d-auto" rows="1" placeholder="' + ph + '" title="' + title + '"' +
        ' autocomplete="off" spellcheck="false">' + esc(val || '') + '</textarea>';
    }
    // Group/platform/tags/link type: dropdown chip controls whose values go back to
    // the in-row hidden input (saveLink still reads by class name). Link form is
    // capped at one value but stays typable, so a new form can be created inline.
    function multiCell(cls, listId, ph, val, max) {
      return '<div class="multi draft-multi" data-list="' + listId + '"' + (max === 1 ? ' data-max="1" data-hint="＋"' : '') + '>' +
        '<div class="multi-chips"></div>' +
        '<input class="multi-input" placeholder="' + ph + '" autocomplete="off" spellcheck="false">' +
        '<div class="multi-menu"></div>' +
        '<input type="hidden" class="' + cls + '" value="' + esc(val || '') + '">' +
      '</div>';
    }
    return '<div class="link-draft" data-seq="' + (++draftSeq) + '">' +
      '<div class="draft-row">' +
        '<span class="draft-no"></span>' +
        multiCell('draft-type', 'cat-linktype-list', '形式', opt.linkType, 1) +
        ta('d-title', '名称', '名称（导入模板第 4 列）', opt.title) +
        ta('d-url', 'URL', '链接（导入模板第 5 列）', opt.url) +
        multiCell('d-group', 'cat-group-list', '分组', opt.groupName) +
        multiCell('d-platform', 'cat-platform-list', '平台', opt.platform) +
        multiCell('d-tags', 'cat-tag-list', '标签', (opt.tags || []).join(',')) +
        ta('d-version', '版本', '版本（导入模板第 9 列）', opt.version) +
        ta('d-remark', '备注', '备注（导入模板第 12 列）', opt.remark) +
        '<span class="draft-ops"><button type="button" onclick="duplicateLinkDraft(this)" title="复制这一行">克隆</button>' +
          '<button type="button" class="danger" onclick="removeLinkDraft(this)" title="删除">×</button></span>' +
      '</div>' +
      '<div class="draft-extra"><span class="draft-spacer"></span>' +
        '<span class="draft-net-label">附属链接</span>' +
        ta('d-sub', '多个用换行或逗号分隔', '附属链接（导入模板第 10 列）', opt.subLinks) +
        '<span class="draft-net-label">AI 摘要</span>' +
        ta('d-summary', '一句话摘要，可留空', 'AI摘要（导入模板第 13 列）', opt.summary) + '</div>' +
      '<div class="draft-netdisk" style="display:none"><span class="draft-spacer"></span>' +
        '<span class="draft-net-label">网盘提取码</span><input class="d-extract" name="draft-extract" placeholder="提取码" title="提取码（导入模板第 6 列）" value="' + esc(opt.extractCode || '') + '"' + AF + '>' +
        '<span class="draft-net-label">网盘过期时间</span><input class="d-expire" name="draft-expire" placeholder="2026-12-31" title="网盘过期时间（导入模板第 7 列）" value="' + esc(opt.expireAt || '') + '"' + AF + '></div>' +
    '</div>';
  }
  function esc(s) { return String(s == null ? '' : s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;'); }
  function renumberDrafts() {
    var rows = document.querySelectorAll('#linkDraftsBody .link-draft');
    for (var i = 0; i < rows.length; i++) {
      rows[i].querySelector('.draft-no').textContent = String(i + 1);
      var del = rows[i].querySelector('.draft-ops .danger');
      if (del) del.disabled = rows.length === 1;
    }
  }
  function syncDraftNetdisk(row) {
    var el = row.querySelector('.draft-type');
    var t = el ? (el.value || '').trim() : '';
    row.querySelector('.draft-netdisk').style.display = (t === '网盘') ? '' : 'none';
  }
  // input + datalist: change fires only on blur/suggestion pick, so typing needs the input event to expand the netdisk row immediately
  function bindDraftType(row) {
    var el = row.querySelector('.draft-type');
    if (!el) return;
    var h = function () { syncDraftNetdisk(row); };
    el.addEventListener('input', h);
    el.addEventListener('change', h);
  }
  // opt is optional: the task preview reuses this to prefill recognized rows.
  window.addLinkDraft = function (opt) {
    var body = document.getElementById('linkDraftsBody');
    body.insertAdjacentHTML('beforeend', draftRowHTML(opt || {}));
    renumberDrafts();
    var rows = body.querySelectorAll('.link-draft');
    var last = rows[rows.length - 1];
    bindDraftType(last);
    bindAutoGrow(last);
    initRowMultis(last);
    syncDraftNetdisk(last);
  };
  window.duplicateLinkDraft = function (btn) {
    var row = btn.closest('.link-draft');
    // A chip still being edited inline must be committed first, otherwise the clone copied the stale hidden value.
    flushMultis(row);
    function v(cls) { var e = row.querySelector(cls); return e ? e.value : ''; }
    var opt = {
      linkType: v('.draft-type'), title: v('.d-title'), url: v('.d-url'), groupName: v('.d-group'),
      platform: v('.d-platform'), tags: v('.d-tags').split(/[,;，；]/).map(function (s) { return s.trim(); }).filter(Boolean),
      version: v('.d-version'), remark: v('.d-remark'), extractCode: v('.d-extract'), expireAt: v('.d-expire'),
      subLinks: v('.d-sub').split(/[\n,;，；]+/).map(function (s) { return s.trim(); }).filter(Boolean).join(','),
      summary: v('.d-summary')
    };
    var body = document.getElementById('linkDraftsBody');
    body.insertAdjacentHTML('beforeend', draftRowHTML(opt));
    renumberDrafts();
    var rows = body.querySelectorAll('.link-draft'), last = rows[rows.length - 1];
    bindDraftType(last);
    bindAutoGrow(last);
    initRowMultis(last);
    syncDraftNetdisk(last);
  };
  window.removeLinkDraft = function (btn) {
    var rows = document.querySelectorAll('#linkDraftsBody .link-draft');
    if (rows.length <= 1) return;
    btn.closest('.link-draft').remove();
    renumberDrafts();
  };

  window.openLinkNew = function () {
    document.getElementById('linkModalTitle').textContent = '新建链接';
    document.getElementById('linkModalBox').className = 'modal wide';
    document.getElementById('linkFormSingle').style.display = 'none';
    document.getElementById('linkFormDrafts').style.display = '';
    // Leave task-preview mode: the footer belongs to the normal save flow again
    if (typeof resetTaskPreviewState === 'function') resetTaskPreviewState();
    var body = document.getElementById('linkDraftsBody');
    body.innerHTML = '';
    window.addLinkDraft();
    document.getElementById('lfMsg').style.display = 'none';
    document.getElementById('linkModal').style.display = 'flex';
  };

  window.openLinkEdit = function (id) {
    fetch('/api/admin/links?page=1&pageSize=1&id=' + id, { headers: { 'Authorization': 'Bearer ' + token() } })
      .then(function (r) { return r.json(); })
      .then(function (paged) {
        var l = (paged.items || [])[0];
        if (!l) { flash('链接不存在', true); return; }
        if (typeof resetTaskPreviewState === 'function') resetTaskPreviewState();
        document.getElementById('linkModalTitle').textContent = '编辑链接';
        document.getElementById('linkModalBox').className = 'modal';
        document.getElementById('linkFormDrafts').style.display = 'none';
        document.getElementById('linkFormSingle').style.display = '';
        document.getElementById('lfId').value = l.id;
        if (multis.type) multis.type.set(l.linkType || ''); else document.getElementById('lfLinkType').value = l.linkType || '';
        if (multis.group) multis.group.set(l.groupName || ''); else document.getElementById('lfGroup').value = l.groupName || '';
        document.getElementById('lfTitle').value = l.title || '';
        document.getElementById('lfUrl').value = l.url || '';
        document.getElementById('lfExtractCode').value = l.extractCode || '';
        document.getElementById('lfExpireAt').value = l.expireAt || '';
        if (multis.platform) multis.platform.set(l.platform || ''); else document.getElementById('lfPlatform').value = l.platform || '';
        document.getElementById('lfVersion').value = l.version || '';
        if (multis.tags) multis.tags.set((l.tags || []).join(',')); else document.getElementById('lfTags').value = (l.tags || []).join(',');
        document.getElementById('lfRemark').value = l.remark || '';
        document.getElementById('lfSummary').value = l.summary || '';
        document.getElementById('lfSubLinks').value = (l.subLinks || []).map(function (s) { return s.url; }).join('\n');
        document.getElementById('lfMsg').style.display = 'none';
        toggleNetdiskRow();
        document.getElementById('linkModal').style.display = 'flex';
      })
      .catch(function () { flash('加载链接失败，请重试', true); });
  };

  function splitTags(s) { return (s || '').split(/[,;，；]/).map(function (x) { return x.trim(); }).filter(Boolean); }
  // Sub links: newline / comma / semicolon all count as separators, converted into the backend's [{url,title}] format
  function splitSubLinks(s) {
    return (s || '').split(/[\n\r,;，；]+/).map(function (x) { return x.trim(); }).filter(Boolean)
      .map(function (u) { return { url: u, title: null }; });
  }
  window.saveLink = function () {
    // Commit any chip whose inline editor is still open, so a partially edited entry is
    // saved as edited instead of silently falling back to the previous value.
    flushMultis(document.getElementById('linkModal'));
    var id = Number(document.getElementById('lfId').value || 0);
    var draftsMode = document.getElementById('linkFormDrafts').style.display !== 'none';
    var lib = Number(new URL(location.href).searchParams.get('lib') || 0);
    var payload = {
      linkType: (document.getElementById('lfLinkType').value || '').trim() || '普通网址',
      groupName: (document.getElementById('lfGroup').value || '').trim() || '未分类',
      title: (document.getElementById('lfTitle').value || '').trim(),
      url: (document.getElementById('lfUrl').value || '').trim(),
      extractCode: (document.getElementById('lfExtractCode').value || '').trim(),
      expireAt: (document.getElementById('lfExpireAt').value || '').trim(),
      platform: (document.getElementById('lfPlatform').value || '').trim(),
      version: (document.getElementById('lfVersion').value || '').trim(),
      remark: (document.getElementById('lfRemark').value || '').trim(),
      summary: (document.getElementById('lfSummary').value || '').trim(),
      subLinks: splitSubLinks(document.getElementById('lfSubLinks').value),
      tags: splitTags(document.getElementById('lfTags').value)
    };
    if (id > 0 || !draftsMode) {
      if (!payload.url) { show('lfMsg', 'URL 不能为空'); return; }
      // Only creation assigns a library; if editing sent lib=0, the backend would fall back to the first library
      // in the "All" view, silently relocating the link with a single save.
      if (id === 0) payload.libraryId = lib;
      var p = id > 0 ? api('/api/admin/links/' + id, 'PUT', payload) : api('/api/admin/links', 'POST', payload);
      p.then(function (r) {
        if (r.ok) { closeModal('linkModal'); reloadSoon('已保存'); }
        else show('lfMsg', r.data.message || '保存失败');
      });
      return;
    }
    // New: create batch drafts one by one (same as the .NET version's SaveLinkForm)
    var rows = document.querySelectorAll('#linkDraftsBody .link-draft'), created = 0, failed = 0, lastMsg = '';
    var list = [];
    for (var i = 0; i < rows.length; i++) {
      var row = rows[i];
      function rv(cls) { var e = row.querySelector(cls); return e ? e.value.trim() : ''; }
      var title = rv('.d-title'), url = rv('.d-url');
      if (!title && !url) continue;
      list.push({
        libraryId: lib, title: title, url: url,
        linkType: rv('.draft-type') || '普通网址',
        groupName: rv('.d-group') || '未分类',
        platform: rv('.d-platform'), version: rv('.d-version'), remark: rv('.d-remark'),
        extractCode: rv('.d-extract'), expireAt: rv('.d-expire'),
        summary: rv('.d-summary'), subLinks: splitSubLinks(rv('.d-sub')),
        tags: splitTags(rv('.d-tags'))
      });
    }
    if (!list.length) { show('lfMsg', '请至少填写一条链接'); return; }
    var btn = document.querySelector('#linkModal .modal-foot .primary');
    btn.disabled = true; btn.textContent = '保存中…';
    var chain = Promise.resolve();
    list.forEach(function (item) {
      chain = chain.then(function () {
        return api('/api/admin/links', 'POST', item).then(function (r) {
          if (r.ok) created++; else { failed++; lastMsg = r.data.message || '保存失败'; }
        });
      });
    });
    chain.then(function () {
      btn.disabled = false; btn.textContent = '保存';
      if (failed === 0) { closeModal('linkModal'); reloadSoon('已保存 ' + created + ' 条链接'); }
      else show('lfMsg', '已保存 ' + created + ' 条，失败 ' + failed + ' 条：' + lastMsg);
    });
  };

  // ---------- Import ----------
  window.openImport = function () {
    var m = document.getElementById('importModal');
    if (!m) { flash('请先进入发布管理页', true); return; }
    m.style.display = 'flex';
    refreshImportStatus();
  };
  window.importTab = function (tab) {
    var tabs = document.querySelectorAll('.import-tab');
    for (var i = 0; i < tabs.length; i++) {
      tabs[i].className = 'import-tab' + (tabs[i].getAttribute('data-tab') === tab ? ' on' : '');
    }
    document.getElementById('tabPaste').style.display = tab === 'paste' ? '' : 'none';
    document.getElementById('tabExcel').style.display = tab === 'excel' ? '' : 'none';
  };
  function importMsg(text, isErr) {
    var el = document.getElementById('importMsg');
    if (!el) return;
    if (!text) { el.style.display = 'none'; return; }
    el.textContent = text;
    el.className = 'msg' + (isErr ? ' err' : '');
    el.style.display = '';
  }
  function refreshImportStatus() {
    var box = document.getElementById('excelProgress');
    if (!box) return;
    fetch('/api/admin/import/excel/jobs/status', { headers: { 'Authorization': 'Bearer ' + token() } })
      .then(function (r) { return r.json(); })
      .then(function (s) {
        if (s.running) {
          box.style.display = '';
          var line = document.getElementById('excelLine');
          if (line) line.textContent = '已扫描 ' + s.processed + ' 行 · 已入库 ' + s.imported + ' 条';
          var bar = document.getElementById('excelBar');
          if (bar) bar.style.width = (s.processed > 0 ? Math.min(100, Math.round(s.processed * 100 / Math.max(1, s.total || s.processed))) : 0) + '%';
          setTimeout(refreshImportStatus, 1000);
        } else {
          box.style.display = 'none';
          if (s.message) importMsg(s.message, s.failed > 0);
        }
      })
      .catch(function () {});
  }
  // Recognition runs as a background task now: submitting writes the text to the
  // server and closes the modal. The task center polls it, previews the rows with
  // the same draft editor as 新建链接, and imports into the chosen library.
  var currentTask = null;
  var taskPollTimer = null;
  // Clears the search box; when a query was active, also reloads the unfiltered list.
  window.clearSearch = function () {
    var input = document.getElementById('searchInput');
    if (!input) return;
    var had = input.value.trim() !== '';
    input.value = '';
    if (had) applySearch('');
    input.focus();
  };
  // Keeps the sidebar badge honest right after submitting, without a page reload
  // (the badge only exists in the HTML when the server saw an open task).
  function bumpTaskBadge(n) {
    var btn = document.getElementById('navTasks');
    if (!btn) return;
    var span = document.getElementById('navTaskCount');
    if (!span) {
      span = document.createElement('span');
      span.className = 'nav-count';
      span.id = 'navTaskCount';
      span.textContent = '0';
      btn.appendChild(span);
    }
    var cur = Number(span.textContent || 0) + n;
    span.textContent = String(cur);
    span.title = cur + ' 个识别任务待处理';
    span.style.display = cur > 0 ? '' : 'none';
  }
  // POST the pasted text as a recognition task, then let the admin walk away.
  window.submitRecognizeTask = function () {
    var text = (document.getElementById('pasteText') || {}).value || '';
    if (!text.trim()) { importMsg('请先粘贴链接', true); return; }
    var btn = document.getElementById('taskSubmitBtn');
    var t0 = btn.textContent;
    btn.disabled = true; btn.textContent = '提交中…';
    var modal = document.getElementById('importModal');
    var lib = Number((modal && modal.getAttribute('data-lib')) || 0);
    api('/api/admin/import/tasks', 'POST', { text: text, libraryId: lib || null }).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok) { importMsg(r.data.message || '提交失败', true); return; }
      document.getElementById('pasteText').value = '';
      importMsg('已提交识别任务 #' + r.data.id + '（' + (r.data.itemCount || 0) + ' 行），可在「任务中心」预览、修改或导入。');
      flash('已提交识别任务，可关闭本窗口');
      bumpTaskBadge(1);
      setTimeout(function () {
        closeModal('importModal');
        importMsg('');
      }, 900);
    }).catch(function () {
      btn.disabled = false; btn.textContent = t0;
      importMsg('提交失败', true);
    });
  };
  window.showExcelFile = function (input) {
    var hint = document.getElementById('excelFileHint');
    if (!hint) return;
    if (!input.files || !input.files.length) { hint.style.display = 'none'; return; }
    var f = input.files[0];
    hint.textContent = '已选择：' + f.name + '（' + (Math.round(f.size / 102.4) / 10) + ' KB）';
    hint.style.display = '';
  };
  window.importExcel = function () {
    var input = document.getElementById('excelFile');
    if (!input || !input.files || !input.files.length) { importMsg('请选择 xlsx 文件', true); return; }
    var fd = new FormData();
    fd.append('file', input.files[0]);
    var lib = new URL(location.href).searchParams.get('lib');
    var big = input.files[0].size > 10 * 1024 * 1024;
    var ep = '/api/admin/import/excel' + (big ? '/jobs' : '') + (lib ? '?libraryId=' + lib : '');
    var btn = document.getElementById('excelBtn');
    btn.disabled = true; var t0 = btn.textContent; btn.textContent = '上传中…';
    fetch(ep, { method: 'POST', headers: { 'Authorization': 'Bearer ' + token() }, body: fd })
      .then(function (resp) { return resp.json().then(function (d) { return { ok: resp.ok, data: d }; }); })
      .then(function (r) {
        btn.disabled = false; btn.textContent = t0;
        if (!r.ok) { importMsg(r.data.message || '导入失败', true); return; }
        if (r.data.jobId || r.data.running || r.data.background) { importMsg('已提交后台任务'); refreshImportStatus(); }
        else {
          importMsg('导入完成：新增 ' + (r.data.imported || 0) + ' 条 · 跳过 ' + (r.data.skipped || 0));
          setTimeout(function () { location.reload(); }, 1100);
        }
      })
      .catch(function () { btn.disabled = false; btn.textContent = t0; importMsg('上传失败', true); });
  };
  window.cancelExcel = function () {
    api('/api/admin/import/excel/jobs/cancel', 'POST').then(function () { refreshImportStatus(); });
  };
  if (new URL(location.href).searchParams.get('import') === '1') {
    var im = document.getElementById('importModal');
    if (im) { im.style.display = 'flex'; refreshImportStatus(); }
  }

  // ---------- Recognition task center ----------
  function taskLibOptions() {
    var src = document.getElementById('taskLibSource');
    var out = [];
    if (!src) return out;
    for (var i = 0; i < src.options.length; i++) {
      out.push({ id: Number(src.options[i].value), name: src.options[i].text });
    }
    return out;
  }
  function taskLibSelect(id, current) {
    var libs = taskLibOptions(), html = '';
    for (var i = 0; i < libs.length; i++) {
      html += '<option value="' + libs[i].id + '"' + (libs[i].id === current ? ' selected' : '') + '>' + esc(libs[i].name) + '</option>';
    }
    return '<select class="task-lib" onchange="changeTaskLibrary(this,' + id + ')" title="导入到哪个发布库">' + html + '</select>';
  }
  function taskStatus(t) {
    if (t.status === 'running') return { cls: 'sub', text: '识别中 ' + (t.doneCount || 0) + '/' + (t.itemCount || 0) };
    if (t.status === 'imported') return { cls: 'ai', text: '已导入' };
    if (t.status === 'failed') return { cls: 'manual', text: '失败' };
    return { cls: 'manual', text: '待导入' };
  }
  function taskWhen(t) {
    var d = new Date(t.createdAt || t.updatedAt || '');
    if (isNaN(d.getTime())) return '';
    function p(n) { return (n < 10 ? '0' : '') + n; }
    return (d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
  }
  // Row selection survives the 2.5s poll: ids are kept here and re-applied on render.
  var taskSel = {};
  function taskSelectedIds() {
    var out = [], boxes = document.querySelectorAll('#taskList .task-check');
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) out.push(Number(boxes[i].value));
    return out;
  }
  window.refreshTaskSel = function () {
    var ids = taskSelectedIds();
    var bar = document.getElementById('taskBulkBar');
    var cnt = document.getElementById('taskSelCount');
    if (cnt) cnt.textContent = String(ids.length);
    if (bar) bar.style.display = ids.length ? '' : 'none';
    var all = document.getElementById('taskCheckAll');
    if (!all) return;
    var boxes = document.querySelectorAll('#taskList .task-check:not(:disabled)');
    var on = 0;
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) on++;
    all.checked = boxes.length > 0 && on === boxes.length;
    all.indeterminate = on > 0 && on < boxes.length;
    all.disabled = boxes.length === 0;
  };
  window.clearTaskSel = function () {
    taskSel = {};
    var boxes = document.querySelectorAll('#taskList .task-check');
    for (var i = 0; i < boxes.length; i++) boxes[i].checked = false;
    window.refreshTaskSel();
  };
  window.toggleTaskAll = function (el) {
    var boxes = document.querySelectorAll('#taskList .task-check:not(:disabled)');
    for (var i = 0; i < boxes.length; i++) {
      boxes[i].checked = el.checked;
      taskSel[boxes[i].value] = el.checked;
    }
    window.refreshTaskSel();
  };
  window.renderTasks = function (list) {
    var box = document.getElementById('taskList');
    if (!box) return;
    if (!list || !list.length) {
      box.innerHTML = '<div class="sub-empty">还没有识别任务。点上方「下发导入任务」或到「发布管理 → 导入 → AI 接入」粘贴链接并提交即可创建。</div>';
      window.refreshTaskSel();
      return;
    }
    var rows = list.map(function (t) {
      var st = taskStatus(t);
      // The list endpoint only sends a short preview; the full rows come with the detail call
      var preview = t.preview || (t.items || []).slice(0, 2).map(function (x) { return x.title || x.url || ''; }).join(' / ');
      var importable = t.status === 'ready' || t.status === 'failed';
      return '<tr>' +
        '<td class="task-check-cell"><input type="checkbox" class="task-check" value="' + t.id + '"' +
          (importable ? '' : ' disabled') + (taskSel[t.id] ? ' checked' : '') +
          ' title="' + (importable ? '勾选后可批量导入' : '识别中或已导入的任务不能勾选') + '"></td>' +
        '<td style="white-space:nowrap">' + esc(taskWhen(t)) + '<br><span class="hint">#' + t.id + '</span></td>' +
        '<td><div class="task-preview-title">' + esc(preview || '（暂无内容）') + '</div>' +
          '<div class="hint task-preview-msg">' + esc(t.message || '') + '</div></td>' +
        '<td><span class="badge ' + st.cls + '">' + esc(st.text) + '</span></td>' +
        '<td style="white-space:nowrap">' + (t.itemCount || 0) + ' 条</td>' +
        '<td>' + taskLibSelect(t.id, t.libraryId || 0) + '</td>' +
        '<td class="row-actions">' +
          '<button onclick="openTaskPreview(' + t.id + ')" title="预览识别结果，可修改后导入">预览</button>' +
          '<button class="primary" onclick="importTaskRow(' + t.id + ')"' + (importable ? '' : ' disabled') +
            ' title="' + (importable ? '直接导入到所选发布库' : (t.status === 'imported' ? '该任务已导入' : '识别完成后再导入')) + '">导入</button>' +
          (t.status === 'running' ? '' : '<button onclick="retryTask(' + t.id + ')" title="按原文重新识别">重新识别</button>') +
          '<button class="danger" onclick="deleteTask(' + t.id + ')" title="删除任务">×</button>' +
        '</td>' +
      '</tr>';
    }).join('');
    box.innerHTML = '<div class="table-scroll"><table class="grid task-grid">' +
      '<colgroup><col style="width:30px"><col style="width:104px"><col><col style="width:104px"><col style="width:66px"><col style="width:150px"><col style="width:236px"></colgroup>' +
      '<thead><tr><th><input type="checkbox" id="taskCheckAll" onchange="toggleTaskAll(this)" title="全选可导入的任务"></th>' +
      '<th>创建时间</th><th>内容</th><th>状态</th><th>条数</th><th>导入到</th><th>操作</th></tr></thead>' +
      '<tbody>' + rows + '</tbody></table></div>';
    window.refreshTaskSel();
  };
  // Delegated: rows are re-rendered on every poll, per-row listeners would leak.
  document.addEventListener('change', function (e) {
    if (e.target && e.target.classList && e.target.classList.contains('task-check')) {
      taskSel[e.target.value] = e.target.checked;
      window.refreshTaskSel();
    }
  });

  // Direct import from the list: no preview round-trip (preview stays for editing).
  window.importTaskRow = function (id) {
    api('/api/admin/import/tasks/' + id + '/import', 'POST', {}).then(function (r) {
      if (!r.ok) { flash(r.data.message || '导入失败', true); return; }
      flash(r.data.message || '导入完成');
      loadTasks();
    });
  };
  window.batchImportTasks = function () {
    var ids = taskSelectedIds();
    if (!ids.length) { flash('请先勾选要导入的任务', true); return; }
    var btn = document.getElementById('taskBatchBtn');
    var t0 = btn.textContent;
    btn.disabled = true; btn.textContent = '导入中…';
    api('/api/admin/import/tasks/batch-import', 'POST', { ids: ids }).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok) { flash(r.data.message || '批量导入失败', true); return; }
      taskSel = {};
      flash(r.data.message || ('已导入 ' + ids.length + ' 个任务'));
      loadTasks();
    });
  };
  window.loadTasks = function () {
    if (!document.getElementById('taskList')) return;
    if (taskPollTimer) { clearTimeout(taskPollTimer); taskPollTimer = null; }
    api('/api/admin/import/tasks', 'GET').then(function (r) {
      if (!r.ok) {
        document.getElementById('taskList').innerHTML = '<div class="sub-empty">加载失败：' + esc(r.data.message || '未知错误') + '</div>';
        return;
      }
      var list = r.data || [];
      window.renderTasks(list);
      var total = document.getElementById('taskTotal');
      if (total) total.textContent = String(list.length);
      var running = list.some(function (t) { return t.status === 'running'; });
      if (running) taskPollTimer = setTimeout(window.loadTasks, 2500);
    }).catch(function (e) {
      var box = document.getElementById('taskList');
      if (box) box.innerHTML = '<div class="sub-empty">加载失败：' + esc(e.message || '网络异常') + '</div>';
    });
  };
  // Dispatch a task straight from the task center: same API as the AI-接入 tab,
  // but the library is chosen here (defaults to the default publish library).
  window.openTaskNew = function () {
    var m = document.getElementById('taskNewModal');
    if (!m) return;
    document.getElementById('taskNewText').value = '';
    var msg = document.getElementById('taskNewMsg');
    msg.style.display = 'none'; msg.textContent = '';
    var lib = Number(m.getAttribute('data-default-lib') || 0);
    var sel = document.getElementById('taskNewLib');
    if (sel && lib) sel.value = String(lib);
    m.style.display = 'flex';
    setTimeout(function () { document.getElementById('taskNewText').focus(); }, 30);
  };
  window.submitTaskFromCenter = function () {
    var text = (document.getElementById('taskNewText') || {}).value || '';
    var msg = document.getElementById('taskNewMsg');
    if (!text.trim()) {
      msg.textContent = '请先粘贴链接'; msg.className = 'msg err'; msg.style.display = ''; return;
    }
    var sel = document.getElementById('taskNewLib');
    var lib = sel ? Number(sel.value || 0) : 0;
    var btn = document.getElementById('taskNewBtn');
    var t0 = btn.textContent;
    btn.disabled = true; btn.textContent = '提交中…';
    api('/api/admin/import/tasks', 'POST', { text: text, libraryId: lib || null }).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok) {
        msg.textContent = r.data.message || '提交失败'; msg.className = 'msg err'; msg.style.display = ''; return;
      }
      closeModal('taskNewModal');
      flash('已下发识别任务 #' + r.data.id + '（' + (r.data.itemCount || 0) + ' 行）');
      bumpTaskBadge(1);
      loadTasks();
    });
  };

  window.changeTaskLibrary = function (sel, id) {
    var lib = Number(sel.value || 0);
    api('/api/admin/import/tasks/' + id, 'PUT', { libraryId: lib }).then(function (r) {
      if (!r.ok) { flash(r.data.message || '修改失败', true); loadTasks(); return; }
      flash('已改为导入「' + sel.options[sel.selectedIndex].text + '」');
      if (currentTask && currentTask.id === id) currentTask.libraryId = lib;
    }).catch(function () { flash('网络异常，请重试', true); });
  };
  window.deleteTask = function (id) {
    ask('删除识别任务', '任务 #' + id + ' 会被删除，已导入的链接不受影响。', 'delete', '', function () {
      api('/api/admin/import/tasks/' + id, 'DELETE').then(function (r) {
        if (!r.ok) { flash(r.data.message || '删除失败', true); return; }
        flash('任务已删除');
        loadTasks();
      });
    });
  };
  window.retryTask = function (id) {
    api('/api/admin/import/tasks/' + id + '/retry', 'POST').then(function (r) {
      if (!r.ok) { flash(r.data.message || '重新识别失败', true); return; }
      flash('已重新提交识别');
      loadTasks();
    });
  };

  // Task preview reuses the 新建链接 draft editor instead of a read-only view:
  // the admin can fix titles/summaries right here and import the edits.
  function resetTaskPreviewState() {
    currentTask = null;
    var def = document.getElementById('linkFootDefault'), task = document.getElementById('linkFootTask');
    if (def) def.style.display = '';
    if (task) task.style.display = 'none';
  }
  window.resetTaskPreviewState = resetTaskPreviewState;

  function fillDraftRows(items) {
    var body = document.getElementById('linkDraftsBody');
    body.innerHTML = '';
    (items || []).forEach(function (it) {
      window.addLinkDraft({
        linkType: it.linkType, title: it.title, url: it.url || it.rawText,
        groupName: it.groupName, platform: it.platform, tags: it.tags || [],
        version: it.version, remark: it.remark, summary: it.summary,
        extractCode: it.extractCode, expireAt: it.expireAt,
        subLinks: (it.subLinks || []).join(',')
      });
    });
    if (!items || !items.length) window.addLinkDraft();
  }
  window.openTaskPreview = function (id) {
    api('/api/admin/import/tasks/' + id, 'GET').then(function (r) {
      if (!r.ok) { flash(r.data.message || '任务不存在', true); return; }
      var t = r.data;
      currentTask = t;
      document.getElementById('linkModalTitle').textContent = '识别任务预览 · #' + t.id + '（' + (t.itemCount || 0) + ' 条）';
      document.getElementById('linkModalBox').className = 'modal wide';
      document.getElementById('linkFormSingle').style.display = 'none';
      document.getElementById('linkFormDrafts').style.display = '';
      fillDraftRows(t.items || []);
      document.getElementById('lfMsg').style.display = 'none';
      document.getElementById('linkFootDefault').style.display = 'none';
      document.getElementById('linkFootTask').style.display = '';
      var hint = document.getElementById('taskFootHint');
      if (hint) hint.textContent = t.message || '';
      var btn = document.getElementById('taskImportBtn');
      var lib = taskLibOptions().filter(function (x) { return x.id === (t.libraryId || 0); })[0];
      btn.textContent = '导入到「' + (lib ? lib.name : '默认发布库') + '」';
      btn.disabled = t.status === 'running';
      document.getElementById('linkModal').style.display = 'flex';
    });
  };

  // Reads the draft rows back into task items (same columns as 新建链接).
  function collectDraftItems() {
    var rows = document.querySelectorAll('#linkDraftsBody .link-draft'), list = [];
    for (var i = 0; i < rows.length; i++) {
      var row = rows[i];
      var v = function (cls) { var e = row.querySelector(cls); return e ? e.value.trim() : ''; };
      var title = v('.d-title'), url = v('.d-url');
      if (!title && !url) continue;
      list.push({
        rawText: url, url: url, title: title,
        linkType: v('.draft-type') || '普通网址',
        groupName: v('.d-group') || '未分类',
        platform: v('.d-platform'),
        tags: splitTags(v('.d-tags')),
        version: v('.d-version'), remark: v('.d-remark'),
        extractCode: v('.d-extract'), expireAt: v('.d-expire'),
        summary: v('.d-summary'),
        subLinks: (v('.d-sub') || '').split(/[\n\r,;，；]+/).map(function (s) { return s.trim(); }).filter(Boolean),
        recognized: true
      });
    }
    return list;
  }
  window.saveTaskEdits = function () {
    if (!currentTask) { show('lfMsg', '任务不存在，请重新打开'); return; }
    var items = collectDraftItems();
    if (!items.length) { show('lfMsg', '请至少保留一条链接'); return; }
    var btn = document.querySelector('#linkFootTask button:nth-of-type(2)');
    if (btn) { btn.disabled = true; btn.textContent = '保存中…'; }
    api('/api/admin/import/tasks/' + currentTask.id, 'PUT', { items: items }).then(function (r) {
      if (btn) { btn.disabled = false; btn.textContent = '保存修改'; }
      if (!r.ok) { show('lfMsg', r.data.message || '保存失败'); return; }
      flash('已保存 ' + items.length + ' 条识别结果');
      closeModal('linkModal');
      loadTasks();
    }).catch(function () {
      if (btn) { btn.disabled = false; btn.textContent = '保存修改'; }
      show('lfMsg', '保存失败');
    });
  };
  window.importTaskFromPreview = function () {
    if (!currentTask) { show('lfMsg', '任务不存在，请重新打开'); return; }
    var items = collectDraftItems();
    if (!items.length) { show('lfMsg', '请至少保留一条链接'); return; }
    var btn = document.getElementById('taskImportBtn');
    var t0 = btn.textContent;
    btn.disabled = true; btn.textContent = '导入中…';
    api('/api/admin/import/tasks/' + currentTask.id + '/import', 'POST', {
      libraryId: currentTask.libraryId || null, items: items
    }).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok) { show('lfMsg', r.data.message || '导入失败'); return; }
      flash(r.data.message || '导入完成');
      closeModal('linkModal');
      loadTasks();
    }).catch(function () {
      btn.disabled = false; btn.textContent = t0;
      show('lfMsg', '导入失败');
    });
  };
  if (document.getElementById('taskList')) {
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', loadTasks);
    else loadTasks();
  }

  // ---------- Data backup / restore ----------
  function fmtSize(n) {
    if (!n) return '0 B';
    if (n >= 1024 * 1024 * 1024) return (Math.round(n / 1073741824 * 10) / 10) + ' GB';
    if (n >= 1024 * 1024) return (Math.round(n / 1048576 * 10) / 10) + ' MB';
    if (n >= 1024) return Math.round(n / 1024) + ' KB';
    return n + ' B';
  }
  function renderBackups(d) {
    var box = document.getElementById('backupList');
    if (!box) return;
    var meta = document.getElementById('backupMeta');
    if (meta) meta.textContent = '目录 ' + (d.dir || '') + ' · ' + (d.engine === 'postgres' ? 'PostgreSQL' : 'SQLite');
    var items = d.items || [];
    if (!items.length) {
      box.innerHTML = '<div class="backup-empty">还没有备份。点右上角「立即备份」生成第一份。</div>';
      return;
    }
    var canRestore = !!d.canRestore;
    var rows = items.map(function (it) {
      return '<tr>' +
        '<td><span class="backup-name">' + esc(it.name) + '</span></td>' +
        '<td style="white-space:nowrap">' + esc(fmtSize(it.size)) + '</td>' +
        '<td style="white-space:nowrap">' + esc(fmtCheckTime(it.createdAt)) + '</td>' +
        '<td class="backup-row-actions">' +
          '<a class="link-btn" href="/api/admin/data/backups/' + encodeURIComponent(it.name) + '" download>下载</a>' +
          (canRestore ? '<button onclick="restoreBackup(\'' + esc(it.name) + '\')">恢复</button>' : '') +
          '<button class="danger" onclick="deleteBackup(\'' + esc(it.name) + '\')">删除</button>' +
        '</td>' +
      '</tr>';
    }).join('');
    box.innerHTML = '<div class="table-scroll"><table class="grid backup-grid">' +
      '<colgroup><col><col style="width:96px"><col style="width:150px"><col style="width:190px"></colgroup>' +
      '<thead><tr><th>备份文件</th><th>大小</th><th>创建时间</th><th>操作</th></tr></thead><tbody>' + rows + '</tbody></table></div>';
  }
  window.loadBackups = function () {
    if (!document.getElementById('backupList')) return;
    api('/api/admin/data/backups', 'GET').then(function (r) {
      if (!r.ok) {
        document.getElementById('backupList').innerHTML = '<div class="backup-empty">加载失败：' + esc(r.data.message || '未知错误') + '</div>';
        return;
      }
      renderBackups(r.data || {});
    }).catch(function () {
      document.getElementById('backupList').innerHTML = '<div class="backup-empty">加载失败：网络异常</div>';
    });
  };
  window.createBackup = function () {
    var btn = document.getElementById('backupNowBtn');
    var t0 = btn.textContent;
    btn.disabled = true; btn.textContent = '备份中…';
    api('/api/admin/data/backup', 'POST', {}).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok) { flash(r.data.message || '备份失败', true); return; }
      flash('已生成备份 ' + r.data.name);
      loadBackups();
    }).catch(function () { btn.disabled = false; btn.textContent = t0; flash('备份失败', true); });
  };
  window.deleteBackup = function (name) {
    ask('删除备份', '确定删除 ' + name + '？删除后无法找回。', 'delete', '', function () {
      api('/api/admin/data/backups/' + encodeURIComponent(name), 'DELETE').then(function (r) {
        if (!r.ok) { flash(r.data.message || '删除失败', true); return; }
        flash('备份已删除');
        loadBackups();
      });
    });
  };
  window.restoreBackup = function (name) {
    ask('恢复数据', '将用 ' + name + ' 覆盖当前数据库，恢复前会自动备份当前数据。\n\n请输入「恢复」二字确认：', 'rename', '', function () {
      var v = (document.getElementById('askValue').value || '').trim();
      if (v !== '恢复') { flash('确认文字不正确，已取消恢复', true); return; }
      flash('正在恢复，请勿操作…');
      api('/api/admin/data/restore', 'POST', { name: name, confirm: v }).then(function (r) {
        if (!r.ok) { flash(r.data.message || '恢复失败', true); return; }
        flash(r.data.message || '已恢复');
        loadBackups();
      }).catch(function () { flash('恢复失败', true); });
    });
  };
  if (document.getElementById('backupList')) {
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', loadBackups);
    else loadBackups();
  }

  // ---------- Link validity checks ----------
  var checkPage = 1, checkPageMax = 1, checkSel = {}, checkPollTimer = null, checkHadRun = false;
  function checkBadge(status, label) {
    var cls = status ? 'check-' + status : 'check-none';
    return '<span class="badge ' + cls + '">' + esc(label || '未检测') + '</span>';
  }
  function fmtCheckTime(v) {
    if (!v) return '';
    var d = new Date(v);
    if (isNaN(d.getTime())) return '';
    function p(n) { return (n < 10 ? '0' : '') + n; }
    return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
  }
  window.taskTab = function (pane) {
    var tabs = document.querySelectorAll('.task-tab');
    for (var i = 0; i < tabs.length; i++) {
      tabs[i].className = 'task-tab' + (tabs[i].getAttribute('data-pane') === pane ? ' on' : '');
    }
    var tasks = document.getElementById('taskPaneTasks');
    var checks = document.getElementById('taskPaneChecks');
    if (tasks) tasks.style.display = pane === 'tasks' ? '' : 'none';
    if (checks) checks.style.display = pane === 'checks' ? '' : 'none';
    if (pane === 'checks' && !checks.getAttribute('data-loaded')) {
      checks.setAttribute('data-loaded', '1');
      loadCheckSettings();
      loadChecks(1);
      pollCheckStatus();
    }
  };

  window.loadCheckSettings = function () {
    if (!document.getElementById('checkEnabled')) return;
    api('/api/admin/checks/settings', 'GET').then(function (r) {
      if (!r.ok) { flash(r.data.message || '读取检测设置失败', true); return; }
      var s = r.data || {};
      document.getElementById('checkEnabled').value = s.enabled ? '1' : '0';
      var sel = document.getElementById('checkInterval');
      var want = String(s.intervalHours || 24);
      var found = false;
      for (var i = 0; i < sel.options.length; i++) if (sel.options[i].value === want) found = true;
      if (!found) {
        var opt = document.createElement('option');
        opt.value = want; opt.textContent = '每 ' + want + ' 小时';
        sel.appendChild(opt);
      }
      sel.value = want;
      document.getElementById('checkNotify').checked = !!s.notify;
      document.getElementById('checkAiAuto').checked = !!s.aiAuto;
      var hint = document.getElementById('checkScheduleHint');
      var parts = [];
      if (s.lastRunAt) parts.push('上次运行 ' + fmtCheckTime(s.lastRunAt) + '（' + (s.lastRunStatus || '') + '）');
      if (s.enabled && s.nextRunAt) parts.push('下次约 ' + fmtCheckTime(s.nextRunAt));
      if (!s.enabled) parts.push('定时检测未开启');
      hint.textContent = parts.join(' · ');
    }).catch(function () { flash('读取检测设置失败', true); });
  };

  window.saveCheckSettings = function () {
    var btn = document.getElementById('checkSaveBtn');
    var t0 = btn.textContent;
    btn.disabled = true; btn.textContent = '保存中…';
    api('/api/admin/checks/settings', 'PUT', {
      enabled: document.getElementById('checkEnabled').value === '1',
      intervalHours: Number(document.getElementById('checkInterval').value || 24),
      notify: document.getElementById('checkNotify').checked,
      aiAuto: document.getElementById('checkAiAuto').checked
    }).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok) { flash(r.data.message || '保存失败', true); return; }
      flash('检测设置已保存');
      loadCheckSettings();
    }).catch(function () { btn.disabled = false; btn.textContent = t0; flash('保存失败', true); });
  };

  function checkSelectedIds() {
    var out = [], boxes = document.querySelectorAll('#checkList .check-row');
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) out.push(Number(boxes[i].value));
    return out;
  }
  function refreshCheckSel() {
    var groups = document.querySelectorAll('#checkList .check-group');
    for (var g = 0; g < groups.length; g++) {
      var all = groups[g].querySelector('.check-group-all');
      var boxes = groups[g].querySelectorAll('.check-row'), on = 0;
      if (!all) continue;
      for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) on++;
      all.checked = boxes.length > 0 && on === boxes.length;
      all.indeterminate = on > 0 && on < boxes.length;
    }
  }
  window.toggleCheckGroup = function (el) {
    var group = el.closest('.check-group');
    if (!group) return;
    var boxes = group.querySelectorAll('.check-row');
    for (var i = 0; i < boxes.length; i++) {
      boxes[i].checked = el.checked;
      checkSel[boxes[i].value] = el.checked;
    }
    refreshCheckSel();
  };

  window.loadChecks = function (page) {
    var list = document.getElementById('checkList');
    if (!list) return;
    checkPage = Math.max(1, page || 1);
    var st = (document.getElementById('checkFilter') || {}).value || '';
    var q = (document.getElementById('checkSearch') || {}).value || '';
    var lib = (document.getElementById('checkLibrary') || {}).value || '';
    var grouped = lib ? '0' : '1';
    api('/api/admin/checks?status=' + encodeURIComponent(st) + '&q=' + encodeURIComponent(q.trim()) +
        '&libraryId=' + encodeURIComponent(lib) + '&grouped=' + grouped +
        '&page=' + checkPage + '&size=50', 'GET').then(function (r) {
      if (!r.ok) { list.innerHTML = '<div class="sub-empty">加载失败：' + esc(r.data.message || '未知错误') + '</div>'; return; }
      renderChecks(r.data || {});
    }).catch(function () { list.innerHTML = '<div class="sub-empty">加载失败：网络异常</div>'; });
  };
  window.checkLibraryView = function (id) {
    var sel = document.getElementById('checkLibrary');
    if (!sel || !id) return;
    sel.value = String(id);
    loadChecks(1);
  };

  function renderChecks(d) {
    var list = document.getElementById('checkList');
    var items = d.items || [], groups = d.groups || [], counts = d.counts || {};
    var total = d.total || 0, size = d.pageSize || 50, grouped = !!d.grouped;
    checkPageMax = Math.max(1, Math.ceil(total / size));
    var summary = document.getElementById('checkSummary');
    if (summary) {
      summary.textContent = '共 ' + (counts.total || 0) + ' 条 · 有效 ' + (counts.ok || 0) +
        ' · 异常 ' + (counts.failed || 0) + ' · 未检测 ' + (counts.unchecked || 0) +
        (counts.unsupported ? ' · 不支持 ' + counts.unsupported : '');
    }
    var pager = document.getElementById('checkPager');
    if (pager) {
      pager.style.display = (!grouped && total > 0) ? '' : 'none';
      document.getElementById('checkPageInfo').textContent = checkPage + ' / ' + checkPageMax + '（' + total + ' 条）';
      document.getElementById('checkPrev').disabled = checkPage <= 1;
      document.getElementById('checkNext').disabled = checkPage >= checkPageMax;
    }
    if (!items.length && !groups.length) {
      list.innerHTML = '<div class="sub-empty">没有符合条件的链接。' + (total === 0 ? '可点「检测全部」先跑一轮。' : '') + '</div>';
      return;
    }
    // Compatibility with an older server during local upgrades: it has no groups field.
    if (!groups.length) groups = [{ libraryName: '当前结果', items: items }];
    var html = groups.map(function (group) {
      var groupItems = group.items || [];
      var groupTotal = group.total || groupItems.length;
      var groupFailed = group.failed || 0, groupUnchecked = group.unchecked || 0;
      var rows = groupItems.map(function (it) {
        var ai = it.ai ? '<div class="check-ai" title="' + esc(it.ai) + '">' + esc(it.ai) + '</div>' : '';
        var err = it.error ? '<div class="check-ai">' + esc(it.error) + '</div>' : '';
        var latency = it.latencyMs ? (it.latencyMs + ' ms') : '';
        var httpCode = it.http ? String(it.http) : '';
        var canAnalyze = it.status && it.status !== 'ok' && it.status !== 'unsupported' && it.status !== '';
        return '<tr>' +
          '<td class="task-check-cell"><input type="checkbox" class="check-row" value="' + it.id + '"' +
            (checkSel[it.id] ? ' checked' : '') + '></td>' +
          '<td><div class="task-preview-title">' + esc(it.title || '（无标题）') + '</div>' +
            '<a class="check-url" href="' + esc(it.url) + '" target="_blank" rel="noopener noreferrer" title="' + esc(it.url) + '">' + esc(it.url) + '</a>' +
            ai + err + '</td>' +
          '<td>' + checkBadge(it.status, it.statusLabel) + '</td>' +
          '<td style="white-space:nowrap">' + (httpCode ? 'HTTP ' + httpCode : '') + (latency ? '<br>' + latency : '') + '</td>' +
          '<td style="white-space:nowrap">' + esc(fmtCheckTime(it.checkedAt) || '—') + '</td>' +
          '<td class="row-actions">' +
            '<button onclick="runCheckOne(' + it.id + ')" title="只检测这一条">检测</button>' +
            '<button onclick="analyzeCheckOne(' + it.id + ')"' + (canAnalyze ? '' : ' disabled') +
              ' title="' + (canAnalyze ? '让 AI 分析异常原因并给出建议' : '仅异常行可分析') + '">AI</button>' +
          '</td>' +
        '</tr>';
      }).join('');
      var more = grouped && group.libraryId && groupTotal > groupItems.length
        ? '<button class="check-group-open" onclick="checkLibraryView(' + group.libraryId + ')">查看该库全部</button>' : '';
      return '<section class="check-group">' +
        '<div class="check-group-head">' +
          '<div class="check-group-title"><label><input type="checkbox" class="check-group-all" onchange="toggleCheckGroup(this)">' +
            '<strong>' + esc(group.libraryName || '未分配发布库') + '</strong></label>' +
            '<span class="check-group-stats">共 ' + groupTotal + ' 条 · 异常 ' + groupFailed + ' · 未检测 ' + groupUnchecked + '</span>' +
          '</div>' + more +
        '</div>' +
        '<div class="table-scroll"><table class="grid check-grid">' +
          '<colgroup><col style="width:30px"><col><col style="width:86px"><col style="width:92px"><col style="width:118px"><col style="width:120px"></colgroup>' +
          '<thead><tr><th></th><th>名称 / 链接</th><th>状态</th><th>HTTP / 耗时</th><th>检测时间</th><th>操作</th></tr></thead>' +
          '<tbody>' + rows + '</tbody></table></div>' +
        (grouped && groupTotal > groupItems.length ? '<div class="check-group-more">当前展示异常优先的前 ' + groupItems.length + ' 条</div>' : '') +
      '</section>';
    }).join('');
    list.innerHTML = '<div class="check-groups">' + html + '</div>';
    refreshCheckSel();
  }

  document.addEventListener('change', function (e) {
    if (e.target && e.target.classList && e.target.classList.contains('check-row')) {
      checkSel[e.target.value] = e.target.checked;
      refreshCheckSel();
    }
  });

  function startCheckPolling() {
    checkHadRun = true;
    if (checkPollTimer) { clearTimeout(checkPollTimer); checkPollTimer = null; }
    pollCheckStatus();
  }
  window.pollCheckStatus = function () {
    if (!document.getElementById('checkProgress')) return;
    api('/api/admin/checks/status', 'GET').then(function (r) {
      if (!r.ok) return;
      var s = r.data || {};
      var box = document.getElementById('checkProgress');
      if (s.running) {
        // A job may have been started from 发布管理 or another tab. Observe it here
        // too, so the list reloads when it finishes instead of keeping a stale page.
        checkHadRun = true;
        box.style.display = '';
        var pct = s.total > 0 ? Math.min(100, Math.round(s.done * 100 / s.total)) : 0;
        document.getElementById('checkBar').style.width = pct + '%';
        document.getElementById('checkProgressText').textContent =
          '检测中 ' + (s.done || 0) + '/' + (s.total || 0) + ' · 有效 ' + (s.ok || 0) + ' · 异常 ' + (s.failed || 0);
        checkPollTimer = setTimeout(pollCheckStatus, 1500);
        return;
      }
      box.style.display = 'none';
      if (s.finishedAt && checkHadRun) {
        checkHadRun = false;
        flash(s.message || '检测完成');
        loadChecks(checkPage);
        loadCheckSettings();
      }
    }).catch(function () {});
  };

  window.runChecks = function (scope) {
    var body = { scope: scope };
    if (scope === 'selected') {
      var ids = checkSelectedIds();
      if (!ids.length) { flash('请先勾选要检测的链接', true); return; }
      body.ids = ids;
    }
    api('/api/admin/checks/run', 'POST', body).then(function (r) {
      if (!r.ok) { flash(r.data.message || '启动检测失败', true); return; }
      flash('已开始检测 ' + (r.data.total || 0) + ' 条');
      startCheckPolling();
    });
  };
  window.runChecksSelected = function () { window.runChecks('selected'); };
  function resetStandaloneCheck(btn) {
    if (!btn) return;
    btn.disabled = false;
    btn.textContent = btn.getAttribute('data-label') || '检测';
  }
  function pollStandaloneCheck(btn) {
    api('/api/admin/checks/status', 'GET').then(function (r) {
      if (!r.ok) { resetStandaloneCheck(btn); flash('读取检测状态失败，请到任务中心查看', true); return; }
      var s = r.data || {};
      if (s.running) { setTimeout(function () { pollStandaloneCheck(btn); }, 1200); return; }
      resetStandaloneCheck(btn);
      if (btn) reloadSoon(s.message || '检测完成', 700);
      else flash(s.message || '检测完成');
    }).catch(function () {
      resetStandaloneCheck(btn);
      flash('检测已在后台执行，请稍后到任务中心查看结果');
    });
  }
  window.runCheckOne = function (id, btn) {
    if (btn) {
      btn.setAttribute('data-label', btn.textContent || '检测');
      btn.disabled = true;
      btn.textContent = '检测中…';
    }
    api('/api/admin/checks/run', 'POST', { ids: [id], scope: 'selected' }).then(function (r) {
      if (!r.ok) {
        resetStandaloneCheck(btn);
        flash(r.data.message || '启动检测失败', true);
        return;
      }
      if (document.getElementById('checkProgress')) { startCheckPolling(); return; }
      flash('已开始检测这条链接');
      pollStandaloneCheck(btn);
    }).catch(function () {
      resetStandaloneCheck(btn);
      flash('启动检测失败', true);
    });
  };
  window.cancelChecks = function () {
    api('/api/admin/checks/cancel', 'POST').then(function () { pollCheckStatus(); });
  };
  window.analyzeCheckOne = function (id) {
    api('/api/admin/checks/analyze', 'POST', { ids: [id] }).then(function (r) {
      if (!r.ok) { flash(r.data.message || 'AI 分析失败', true); return; }
      flash('AI 分析完成');
      loadChecks(checkPage);
    });
  };
  window.analyzeChecks = function () {
    var ids = checkSelectedIds();
    var body = ids.length ? { ids: ids } : {};
    var btnText = ids.length ? ('对选中的 ' + ids.length + ' 条做 AI 分析？') : '未勾选任何行，将对当前的异常链接做 AI 分析（最多 20 条），继续？';
    ask('AI 分析异常', btnText, 'confirm', '', function () {
      api('/api/admin/checks/analyze', 'POST', body).then(function (r) {
        if (!r.ok) { flash(r.data.message || 'AI 分析失败', true); return; }
        flash(r.data.message || 'AI 分析完成');
        loadChecks(checkPage);
      });
    });
  };

  // ---------- Dedupe ----------
  var dedupeState = null;
  window.openDedupe = function () {
    document.getElementById('dedupeSummary').style.display = 'none';
    document.getElementById('dedupeMsg').style.display = 'none';
    document.getElementById('dedupeConfirm').disabled = true;
    dedupeState = null;
    document.getElementById('dedupeModal').style.display = 'flex';
  };
  function dedupePayload(dryRun) {
    var all = document.getElementById('dedupeAll').checked;
    var lib = new URL(location.href).searchParams.get('lib');
    return { scope: all ? 'all' : 'lib', dryRun: dryRun, libraryId: all ? null : (lib ? Number(lib) : null) };
  }
  window.dedupePreview = function () {
    api('/api/admin/links/dedupe', 'POST', dedupePayload(true)).then(function (r) {
      if (!r.ok) { show('dedupeMsg', r.data.message || '预览失败'); return; }
      dedupeState = r.data;
      var d = r.data;
      var box = document.getElementById('dedupeSummary');
      box.style.display = '';
      var html = '扫描 ' + d.scanned + ' 条，' + d.groups + ' 组重复，可清理 ' + d.duplicates + ' 条';
      if (d.samples && d.samples.length) {
        html += '<ul>' + d.samples.slice(0, 8).map(function (s) {
          return '<li title="' + esc(s.url || '') + '">' + esc(s.url || '') + ' <b>×' + s.count + '</b></li>';
        }).join('') + '</ul>';
      }
      box.innerHTML = html;
      document.getElementById('dedupeConfirm').disabled = !(d.duplicates > 0);
    });
  };
  window.dedupeRun = function () {
    if (!dedupeState) return;
    var btn = document.getElementById('dedupeConfirm');
    btn.disabled = true; btn.textContent = '处理中…';
    api('/api/admin/links/dedupe', 'POST', dedupePayload(false)).then(function (r) {
      btn.textContent = '确认去重';
      if (r.ok) { closeModal('dedupeModal'); reloadSoon('已清理 ' + (r.data.removed || 0) + ' 条重复', 900); }
      else { btn.disabled = false; show('dedupeMsg', r.data.message || '去重失败'); }
    });
  };

  // ---------- Category management ----------
  // Clicking an option row filters the right link panel by that item; in-row checkboxes and buttons don't trigger navigation
  window.catPick = function (e, el) {
    if (!el) return;
    if (e && e.target && e.target.closest && e.target.closest('button, input, a')) return;
    var href = el.getAttribute('data-href');
    if (href) location.href = href;
  };
  function catSelected() {
    var out = [], boxes = document.querySelectorAll('.cat-check');
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) out.push(boxes[i].value);
    return out;
  }
  function refreshCatSel() {
    var n = catSelected().length;
    var bar = document.getElementById('catBatchBar');
    var hint = document.getElementById('catSelHint');
    if (hint) {
      if (bar) bar.style.display = n ? '' : 'none';
      hint.style.display = n ? '' : 'none';
      document.getElementById('catSelCount').textContent = String(n);
    }
    var all = document.getElementById('catCheckAll');
    if (!all) return;
    var boxes = document.querySelectorAll('.cat-check'), on = 0;
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) on++;
    all.checked = boxes.length > 0 && on === boxes.length;
    all.indeterminate = on > 0 && on < boxes.length;
  }
  var catAll = document.getElementById('catCheckAll');
  if (catAll) catAll.addEventListener('change', function () {
    var boxes = document.querySelectorAll('.cat-check');
    for (var i = 0; i < boxes.length; i++) {
      var item = boxes[i].closest('.category-item');
      if (!item || item.style.display !== 'none') boxes[i].checked = catAll.checked;
    }
    refreshCatSel();
  });
  document.addEventListener('change', function (e) {
    if (e.target && e.target.classList && e.target.classList.contains('cat-check')) {
      var item = e.target.closest('.category-item');
      if (item) {
        if (e.target.checked) item.classList.add('selected');
        else item.classList.remove('selected');
      }
      refreshCatSel();
    }
  });
  window.expandCat = function () {
    var extras = document.querySelectorAll('.category-item.cat-extra');
    for (var i = 0; i < extras.length; i++) extras[i].style.display = '';
    var btn = document.getElementById('catMore');
    if (btn) btn.style.display = 'none';
    var shown = document.getElementById('catShown');
    if (shown) shown.textContent = String(document.querySelectorAll('.category-item').length);
  };
  window.filterCat = function (kw) {
    var items = document.querySelectorAll('.category-item'), q = (kw || '').toLowerCase(), shown = 0;
    for (var i = 0; i < items.length; i++) {
      var name = (items[i].getAttribute('data-name') || '').toLowerCase();
      var hit = !q || name.indexOf(q) >= 0;
      items[i].style.display = hit ? '' : 'none';
      if (hit) shown++;
    }
    var el = document.getElementById('catShown');
    if (el) el.textContent = String(shown);
  };
  window.catClear = function () {
    var boxes = document.querySelectorAll('.cat-check');
    for (var i = 0; i < boxes.length; i++) { boxes[i].checked = false; var it = boxes[i].closest('.category-item'); if (it) it.classList.remove('selected'); }
    refreshCatSel();
  };
  function catKind() { return new URL(location.href).searchParams.get('kind') || 'group'; }
  window.openCatNew = function () {
    var modal = document.getElementById('catNewModal');
    if (!modal) return;
    var sel = document.getElementById('catNewKind');
    if (sel) sel.value = catKind();
    var input = document.getElementById('catNew');
    if (input) input.value = '';
    var msg = document.getElementById('catNewMsg');
    if (msg) msg.style.display = 'none';
    modal.style.display = 'flex';
    setTimeout(function () { if (input) input.focus(); }, 30);
  };
  // Toggle the inline option search next to the category chips
  window.toggleCatSearch = function () {
    var wrap = document.getElementById('catSearchWrap');
    if (!wrap) return;
    wrap.classList.toggle('open');
    if (wrap.classList.contains('open')) {
      var input = document.getElementById('catFilter');
      if (input) { input.focus(); }
    } else {
      var input2 = document.getElementById('catFilter');
      if (input2) { input2.value = ''; }
      if (typeof filterCat === 'function') filterCat('');
    }
  };
  window.catAdd = function () {
    var el = document.getElementById('catNew');
    var name = (el.value || '').trim();
    if (!name) { show('catNewMsg', '请输入名称'); return; }
    var sel = document.getElementById('catNewKind');
    var kind = sel && sel.value ? sel.value : catKind();
    api('/api/admin/categories/' + kind, 'POST', { name: name }).then(function (r) {
      if (!r.ok) { show('catNewMsg', r.data.message || '创建失败'); return; }
      closeModal('catNewModal');
      reloadSoon('已创建');
    });
  };
  window.catRename = function (btn) {
    var name = btn.closest('.category-item').getAttribute('data-name');
    ask('重命名', '将「' + name + '」重命名，已使用该选项的链接会同步更新。', 'rename', name, function (nn) {
      nn = (nn || '').trim();
      if (!nn || nn === name) return;
      api('/api/admin/categories/' + catKind(), 'PUT', { oldName: name, newName: nn }).then(function (r) {
        if (r.ok) reloadSoon('已重命名');
        else show('catMsg', r.data.message || '重命名失败');
      });
    });
  };
  window.catDel = function (btn) {
    var name = btn.closest('.category-item').getAttribute('data-name');
    var kind = catKind();
    function del(force) {
      var url = '/api/admin/categories/' + kind + '?name=' + encodeURIComponent(name) + (force ? '&force=1' : '');
      api(url, 'DELETE').then(function (r) {
        if (r.ok) { reloadSoon(force ? '已删除标签并解除关联' : '已删除'); return; }
        // Tag still in use: server replies 409 + inUse; after a second confirmation, delete again with force
        if (r.status === 409 && r.data && r.data.inUse) {
          ask('标签仍在使用',
            '「' + name + '」仍被 ' + r.data.inUse + ' 条链接使用。' +
            '继续删除会把这些链接上的该标签一并移除，且不可撤销。确定继续？',
            'delete', '', function () { del(true); });
          return;
        }
        show('catMsg', r.data.message || '删除失败');
      });
    }
    // Deleting group / platform / link type only removes dropdown candidates; link values are untouched. Tags affect associations, so the warning must be explicit
    var tip = kind === 'tag'
      ? '确定删除标签「' + name + '」？若仍被链接使用会再确认一次。'
      : '确定删除「' + name + '」？仍被链接使用的选项会被拒绝删除。';
    ask('删除选项', tip, 'delete', '', function () { del(false); });
  };
  window.catBatchDelete = function () {
    var names = catSelected();
    if (!names.length) return;
    ask('批量删除分类', '将删除选中的 ' + names.length + ' 项。仍被链接使用的会被跳过。', 'delete', '', function () {
      api('/api/admin/categories/' + catKind() + '/batch-delete', 'POST', { names: names }).then(function (r) {
        // The server returns name arrays (deleted / skipped), not counts:
        // joining the array directly would render as "Deleted music,movies items"
        if (r.ok) {
          var skipped = (r.data.skipped || []).length;
          reloadSoon('已删除 ' + ((r.data.deleted || []).length) + ' 项' +
            (skipped ? '，跳过 ' + skipped + ' 项（仍在用或已不存在）' : ''));
        }
        else show('catMsg', r.data.message || '批量删除失败');
      });
    });
  };
  window.normalizeTags = function () {
    ask('整理标签', '将同义标签合并为规范名，并清理组织名、域名、孤立数字等噪声标签；已关联链接会自动迁到规范标签。确定继续？', 'confirm', '', function () {
      api('/api/admin/categories/tags/normalize', 'POST', {}).then(function (r) {
        if (r.ok) reloadSoon(r.data.message || '标签已整理');
        else show('catMsg', r.data.message || '整理失败');
      });
    });
  };
  refreshCatSel();

  // ---------- Users ----------
  window.createUser = function () {
    var u = (document.getElementById('newUser').value || '').trim();
    var p = (document.getElementById('newPwd').value || '');
    if (!u || !p) { flash('用户名与密码都要填', true); return; }
    api('/api/auth/users', 'POST', { username: u, password: p }).then(function (r) {
      if (r.ok) reloadSoon('已创建');
      else flash(r.data.message || '创建失败', true);
    });
  };

  // ---------- LLM ----------
  var pfModels = [], pfActive = '';
  function renderChips() {
    var box = document.getElementById('pfModelChips');
    if (!box) return;
    if (!pfModels.length) {
      box.innerHTML = '<span class="hint" style="margin:0">还没有模型，在下方输入后点「添加模型」</span>';
      return;
    }
    box.innerHTML = '';
    pfModels.forEach(function (m) {
      var chip = document.createElement('span');
      chip.className = 'model-chip' + (m === pfActive ? ' on' : '');
      var name = document.createElement('span');
      name.className = 'chip-name';
      name.textContent = m;
      chip.appendChild(name);
      if (m === pfActive) {
        var tag = document.createElement('span');
        tag.className = 'chip-tag';
        tag.textContent = '当前';
        chip.appendChild(tag);
      }
      var x = document.createElement('button');
      x.type = 'button'; x.className = 'chip-x'; x.textContent = '×'; x.title = '删除';
      x.addEventListener('click', function (e) {
        e.stopPropagation();
        pfModels = pfModels.filter(function (v) { return v !== m; });
        if (pfActive === m) pfActive = pfModels[0] || '';
        renderChips();
      });
      chip.appendChild(x);
      chip.addEventListener('click', function () { pfActive = m; renderChips(); });
      box.appendChild(chip);
    });
  }
  window.addModel = function () {
    var input = document.getElementById('pfNewModel');
    var v = (input.value || '').trim();
    if (!v) return;
    if (pfModels.indexOf(v) < 0) pfModels.push(v);
    if (!pfActive) pfActive = v;
    input.value = '';
    renderChips();
  };
  var pfFetched = [];
  function setRetryDefaults() {
    document.getElementById('pfRetryPolicy').value = 'default';
    document.getElementById('pfMaxRetries').value = '8';
    var defaults = ['empty', 'rate_limit', 'server', 'timeout', 'network'];
    var boxes = document.querySelectorAll('.pf-retry');
    for (var i = 0; i < boxes.length; i++) boxes[i].checked = defaults.indexOf(boxes[i].value) >= 0;
  }
  window.openProvider = function (btn) {
    var isEdit = !!(btn && btn.getAttribute && btn.getAttribute('data-id'));
    document.getElementById('providerTitle').textContent = isEdit ? '编辑提供商' : '添加自定义提供商';
    document.getElementById('pfId').value = isEdit ? btn.getAttribute('data-id') : '0';
    document.getElementById('pfName').value = isEdit ? (btn.getAttribute('data-name') || '') : '';
    document.getElementById('pfKey').value = '';
    document.getElementById('pfKey').placeholder = isEdit && btn.getAttribute('data-haskey') === '1' ? '********' : 'sk-...';
    document.getElementById('pfProtocol').value = isEdit ? (btn.getAttribute('data-protocol') || 'openai') : 'openai';
    document.getElementById('pfEndpoint').value = isEdit ? (btn.getAttribute('data-endpoint') || '') : '';
    document.getElementById('pfKeyHint').style.display = isEdit && btn.getAttribute('data-haskey') === '1' ? '' : 'none';
    var ms = isEdit ? (btn.getAttribute('data-models') || '') : '';
    pfModels = ms ? ms.split(',').map(function (s) { return s.trim(); }).filter(Boolean) : [];
    pfActive = isEdit ? (btn.getAttribute('data-model') || '') : '';
    if (pfActive && pfModels.indexOf(pfActive) < 0) pfModels.push(pfActive);
    // Restore retry settings
    var policy = isEdit ? (btn.getAttribute('data-retrypolicy') || 'default') : 'default';
    document.getElementById('pfRetryPolicy').value = policy;
    document.getElementById('pfMaxRetries').value = isEdit ? (btn.getAttribute('data-maxretries') || '8') : '8';
    var retryOn = isEdit ? (btn.getAttribute('data-retryon') || '').split(',').filter(Boolean) : [];
    var boxes = document.querySelectorAll('.pf-retry');
    for (var i = 0; i < boxes.length; i++) boxes[i].checked = retryOn.indexOf(boxes[i].value) >= 0;
    document.getElementById('pfDefault').checked = !!(isEdit && btn.getAttribute('data-default') === '1');
    document.getElementById('pfPreset').value = '';
    pfFetched = [];
    document.getElementById('pfModelCatalog').style.display = 'none';
    document.getElementById('pfModelsMsg').style.display = 'none';
    renderChips();
    document.getElementById('pfMsg').style.display = 'none';
    document.getElementById('pfTestMsg').style.display = 'none';
    document.getElementById('providerModal').style.display = 'flex';
    revealSecrets(document.getElementById('providerModal'));
  };
  var PRESETS = {
    openai: { name: 'OpenAI', protocol: 'openai', endpoint: 'https://api.openai.com/v1', models: ['gpt-4o-mini', 'gpt-4o'], model: 'gpt-4o-mini' },
    anthropic: { name: 'Anthropic', protocol: 'anthropic', endpoint: 'https://api.anthropic.com', models: ['claude-3-5-sonnet-latest', 'claude-3-5-haiku-latest'], model: 'claude-3-5-sonnet-latest' },
    gemini: { name: 'Gemini', protocol: 'gemini', endpoint: 'https://generativelanguage.googleapis.com', models: ['gemini-1.5-flash', 'gemini-1.5-pro'], model: 'gemini-1.5-flash' },
    deepseek: { name: 'DeepSeek', protocol: 'openai', endpoint: 'https://api.deepseek.com/v1', models: ['deepseek-chat', 'deepseek-reasoner'], model: 'deepseek-chat' },
    qwen: { name: '通义千问', protocol: 'openai', endpoint: 'https://dashscope.aliyuncs.com/compatible-mode/v1', models: ['qwen-plus', 'qwen-turbo', 'qwen-max'], model: 'qwen-plus' },
    moonshot: { name: 'Kimi 月之暗面', protocol: 'openai', endpoint: 'https://api.moonshot.cn/v1', models: ['moonshot-v1-8k', 'moonshot-v1-32k'], model: 'moonshot-v1-8k' },
    zhipu: { name: '智谱 GLM', protocol: 'openai', endpoint: 'https://open.bigmodel.cn/api/paas/v4', models: ['glm-4-flash', 'glm-4-plus'], model: 'glm-4-flash' },
    siliconflow: { name: '硅基流动', protocol: 'openai', endpoint: 'https://api.siliconflow.cn/v1', models: ['Qwen/Qwen2.5-7B-Instruct'], model: 'Qwen/Qwen2.5-7B-Instruct' }
  };
  window.applyProviderPreset = function (v) {
    var p = PRESETS[v];
    if (!p) return;
    document.getElementById('pfName').value = p.name;
    document.getElementById('pfProtocol').value = p.protocol;
    document.getElementById('pfEndpoint').value = p.endpoint;
    pfModels = p.models.slice(); pfActive = p.model;
    document.getElementById('pfNewModel').value = '';
    renderChips();
  };
  function renderFetchedCatalog() {
    var box = document.getElementById('pfModelCatalog');
    if (!pfFetched.length) { box.style.display = 'none'; return; }
    box.style.display = '';
    document.getElementById('pfCatalogCount').textContent = '站点可用模型 ' + pfFetched.length;
    document.getElementById('pfCatalogList').innerHTML = pfFetched.map(function (m) {
      var added = pfModels.indexOf(m.id) >= 0;
      return '<div class="mc-row' + (added ? ' added' : '') + '" onclick="addFetchedModel(this)" data-id="' + esc(m.id) + '">' +
        '<span class="mc-id">' + esc(m.id) + '</span>' +
        (m.displayName && m.displayName !== m.id ? '<span class="mc-name">' + esc(m.displayName) + '</span>' : '') +
        '<span class="mc-op">' + (added ? '✓' : '+') + '</span></div>';
    }).join('');
  }
  window.addFetchedModel = function (el) {
    var id = el.getAttribute('data-id');
    if (pfModels.indexOf(id) < 0) { pfModels.push(id); if (!pfActive) pfActive = id; }
    renderChips(); renderFetchedCatalog();
  };
  window.addAllFetched = function () {
    pfFetched.forEach(function (m) { if (pfModels.indexOf(m.id) < 0) pfModels.push(m.id); });
    if (!pfActive && pfFetched.length) pfActive = pfFetched[0].id;
    renderChips(); renderFetchedCatalog();
  };
  window.saveProvider = function () {
    var id = Number(document.getElementById('pfId').value || 0);
    var retryOn = [], boxes = document.querySelectorAll('.pf-retry');
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) retryOn.push(boxes[i].value);
    var payload = {
      id: id,
      name: (document.getElementById('pfName').value || '').trim(),
      protocol: document.getElementById('pfProtocol').value,
      apiEndpoint: (document.getElementById('pfEndpoint').value || '').trim(),
      apiKey: document.getElementById('pfKey').value || '',
      model: pfActive,
      models: pfModels,
      retryPolicy: document.getElementById('pfRetryPolicy').value,
      maxRetries: Number(document.getElementById('pfMaxRetries').value || 8),
      retryOn: retryOn,
      isDefault: document.getElementById('pfDefault').checked
    };
    if (!payload.name) { show('pfMsg', '名称不能为空'); return; }
    var btn = document.getElementById('pfSaveBtn');
    btn.disabled = true; btn.textContent = '保存中…';
    api('/api/admin/llm/configs', 'POST', payload).then(function (r) {
      btn.disabled = false; btn.textContent = '保存';
      if (r.ok) { closeModal('providerModal'); reloadSoon('已保存'); }
      else show('pfMsg', r.data.message || '保存失败');
    }).catch(function () { btn.disabled = false; btn.textContent = '保存'; });
  };
  window.fetchModels = function () {
    var btn = document.getElementById('pfFetchBtn');
    btn.disabled = true; var t0 = btn.textContent; btn.textContent = '获取中…';
    api('/api/admin/llm/models', 'POST', {
      apiEndpoint: (document.getElementById('pfEndpoint').value || '').trim(),
      apiKey: document.getElementById('pfKey').value || '',
      protocol: document.getElementById('pfProtocol').value,
      id: Number(document.getElementById('pfId').value || 0)
    }).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok || !r.data.ok) { show('pfModelsMsg', (r.data && r.data.message) || '获取失败', true); return; }
      pfFetched = (r.data.models || []).filter(function (m) { return m.id; });
      renderFetchedCatalog();
      var el = document.getElementById('pfModelsMsg');
      el.className = 'msg';
      el.style.display = '';
      el.textContent = '已获取 ' + pfFetched.length + ' 个可用模型';
    }).catch(function () { btn.disabled = false; btn.textContent = t0; });
  };
  window.testProviderForm = function () {
    var btn = document.getElementById('pfTestBtn');
    btn.disabled = true; var t0 = btn.textContent; btn.textContent = '检测中…';
    api('/api/admin/llm/test', 'POST', {
      id: Number(document.getElementById('pfId').value || 0),
      apiEndpoint: (document.getElementById('pfEndpoint').value || '').trim(),
      apiKey: document.getElementById('pfKey').value || '',
      protocol: document.getElementById('pfProtocol').value,
      model: pfActive
    }).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      var el = document.getElementById('pfTestMsg');
      var ok = r.ok && r.data && r.data.ok;
      el.className = 'msg' + (ok ? '' : ' err');
      el.style.display = '';
      el.textContent = (ok ? '✓ ' : '✗ ') + ((r.data && r.data.message) || '') +
        (ok && r.data.latencyMs ? ' · ' + r.data.latencyMs + ' ms' : '');
    }).catch(function () { btn.disabled = false; btn.textContent = t0; });
  };
  window.testProvider = function (id) {
    api('/api/admin/llm/test', 'POST', { id: id }).then(function (r) {
      var el = document.getElementById('llmMsg');
      var ok = r.ok && r.data && r.data.ok;
      el.className = 'msg' + (ok ? '' : ' err');
      el.style.display = '';
      el.textContent = (ok ? '✓ ' : '✗ ') + ((r.data && r.data.message) || '') +
        (ok && r.data.latencyMs ? ' · ' + r.data.latencyMs + ' ms' : '');
    });
  };
  window.setDefaultProvider = function (id) {
    api('/api/admin/llm/configs/' + id + '/default', 'POST').then(function (r) {
      if (r.ok) reloadSoon('已设为默认'); else flash(r.data.message || '操作失败', true);
    });
  };
  window.switchModel = function (id, model) {
    api('/api/admin/llm/configs/' + id + '/model', 'POST', { model: model }).then(function (r) {
      if (r.ok) reloadSoon('已切换为 ' + model); else flash(r.data.message || '切换失败', true);
    });
  };
  window.delProvider = function (id) {
    ask('删除提供商', '确定删除这个提供商配置？已配置的密钥会一并删除。', 'delete', '', function () {
      api('/api/admin/llm/configs/' + id, 'DELETE').then(function (r) {
        if (r.ok) reloadSoon('已删除'); else flash(r.data.message || '删除失败', true);
      });
    });
  };

  // ---------- Account ----------
  var mfaSecretText = '';
  window.mfaStart = function () {
    api('/api/auth/mfa/setup', 'POST').then(function (r) {
      if (!r.ok || !r.data.secret) { show('mfaMsg', (r.data && r.data.message) || '获取密钥失败'); return; }
      mfaSecretText = r.data.secret;
      document.getElementById('mfaSecret').textContent = mfaSecretText;
      document.getElementById('mfaSetup').style.display = '';
      document.getElementById('mfaEnableBtn').style.display = 'none';
    });
  };
  window.mfaCancel = function () {
    document.getElementById('mfaSetup').style.display = 'none';
    document.getElementById('mfaEnableBtn').style.display = '';
  };
  window.copySecret = function () {
    if (!mfaSecretText) return;
    if (navigator.clipboard) navigator.clipboard.writeText(mfaSecretText).then(function () { flash('已复制密钥'); });
    else flash('请手动选中复制', true);
  };
  window.mfaConfirm = function () {
    var code = (document.getElementById('mfaCode').value || '').trim();
    if (!code) { show('mfaMsg', '请输入动态码'); return; }
    api('/api/auth/mfa/verify', 'POST', { code: code }).then(function (r) {
      if (r.ok) reloadSoon('MFA 已开启', 700);
      else show('mfaMsg', r.data.message || '验证失败');
    });
  };
  window.mfaDisable = function () {
    var code = (document.getElementById('mfaCodeOff').value || '').trim();
    var pwd = document.getElementById('mfaPwdOff').value || '';
    if (!code) { show('mfaMsg', '请输入当前动态码'); return; }
    if (!pwd) { show('mfaMsg', '请输入当前密码'); return; }
    api('/api/auth/mfa/disable', 'POST', { code: code, password: pwd }).then(function (r) {
      if (r.ok) reloadSoon('MFA 已关闭', 700);
      else show('mfaMsg', r.data.message || '关闭失败');
    });
  };
  window.exportPackage = function () {
    var pwd = document.getElementById('exportPwd').value || '';
    if (!pwd) { show('exportMsg', '请输入当前密码'); return; }
    var btn = document.getElementById('exportPkgBtn');
    btn.disabled = true; var t0 = btn.textContent; btn.textContent = '正在打包…';
    fetch('/api/admin/export/package', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': 'Bearer ' + token() },
      body: JSON.stringify({ password: pwd })
    }).then(function (resp) {
      btn.disabled = false; btn.textContent = t0;
      if (!resp.ok) {
        return resp.json().catch(function () { return {}; }).then(function (d) { show('exportMsg', d.message || '导出失败'); });
      }
      return resp.blob().then(function (blob) {
        var a = document.createElement('a');
        a.href = URL.createObjectURL(blob);
        a.download = 'durlinks-demo-export.zip';
        document.body.appendChild(a); a.click(); a.remove();
        setTimeout(function () { URL.revokeObjectURL(a.href); }, 4000);
      });
    }).catch(function () { btn.disabled = false; btn.textContent = t0; });
  };
  window.changePwd = function () {
    var o = document.getElementById('oldPwd').value || '';
    var n1 = document.getElementById('newPwd1').value || '';
    var n2 = document.getElementById('newPwd2').value || '';
    if (!o || !n1) { show('pwdMsg', '请填写完整'); return; }
    if (n1 !== n2) { show('pwdMsg', '两次新密码不一致'); return; }
    if (n1.length < 8) { show('pwdMsg', '新密码至少 8 位'); return; }
    var btn = document.getElementById('pwdBtn');
    btn.disabled = true; btn.textContent = '保存中…';
    api('/api/auth/password', 'POST', { currentPassword: o, newPassword: n1 }).then(function (r) {
      if (r.ok) {
        show('pwdMsg', '密码已修改，请重新登录');
        setTimeout(logout, 1100);
      } else {
        btn.disabled = false; btn.textContent = '保存';
        show('pwdMsg', r.data.message || '修改失败');
      }
    }).catch(function () { btn.disabled = false; btn.textContent = '保存'; });
  };
  // ---------- Link table: drag column borders to resize columns ----------
  (function initLinkColumnResize() {
    var table = document.querySelector('.links-grid');
    if (!table) return;
    var cols = table.querySelectorAll('colgroup col');
    var heads = table.querySelectorAll('thead th');
    if (!cols.length || cols.length !== heads.length) return;

    var STORE_KEY = 'durlinks_link_col_widths';
    var defaults = [], i;
    for (i = 0; i < heads.length; i++) defaults.push(Math.round(heads[i].getBoundingClientRect().width));

    function findHandle(target) {
      while (target && target !== table) {
        if (target.classList && target.classList.contains('col-resizer')) return target;
        target = target.parentNode;
      }
      return null;
    }
    function widthsNow() {
      var out = [];
      for (var j = 0; j < heads.length; j++) out.push(Math.round(heads[j].getBoundingClientRect().width));
      return out;
    }
    function applyWidths(list) {
      for (var j = 0; j < cols.length; j++) {
        if (list[j] > 0) cols[j].style.width = list[j] + 'px';
      }
    }

    for (i = 0; i < heads.length; i++) {
      var grip = document.createElement('span');
      grip.className = 'col-resizer';
      grip.setAttribute('data-idx', String(i));
      grip.title = '拖动调整列宽，双击恢复默认';
      heads[i].appendChild(grip);
    }

    try {
      var saved = JSON.parse(localStorage.getItem(STORE_KEY) || 'null');
      if (Array.isArray(saved) && saved.length === cols.length) applyWidths(saved);
    } catch (e) {}

    var drag = null;
    table.addEventListener('mousedown', function (e) {
      var handle = findHandle(e.target);
      if (!handle) return;
      e.preventDefault();
      var idx = Number(handle.getAttribute('data-idx'));
      drag = { idx: idx, startX: e.clientX, startWidth: Math.round(heads[idx].getBoundingClientRect().width), widths: widthsNow() };
      document.body.classList.add('col-resizing');
      heads[idx].classList.add('resizing');
    });
    document.addEventListener('mousemove', function (e) {
      if (!drag) return;
      var min = drag.idx === 0 ? 28 : (drag.idx === cols.length - 1 ? 90 : 48);
      drag.widths[drag.idx] = Math.max(min, drag.startWidth + e.clientX - drag.startX);
      applyWidths(drag.widths);
    });
    document.addEventListener('mouseup', function () {
      if (!drag) return;
      try { localStorage.setItem(STORE_KEY, JSON.stringify(drag.widths)); } catch (e) {}
      document.body.classList.remove('col-resizing');
      heads[drag.idx].classList.remove('resizing');
      drag = null;
    });
    table.addEventListener('dblclick', function (e) {
      if (!findHandle(e.target)) return;
      e.preventDefault();
      applyWidths(defaults);
      try { localStorage.removeItem(STORE_KEY); } catch (err) {}
    });
  })();

  // ---------- Autofill hardening ----------
  // All admin tabs live in the same DOM, so Chrome pairs the "Create User" password box with the nearest text box
  // above it as a login form; "Filter options" then gets treated as the username field and pops a saved account/password dropdown.
  // Add autofill-disabling markers to all inputs here, and clear fake browser-written values on the first paint.
  (function hardenAutofill() {
    var TEXTUAL = { text: 1, search: 1, url: 1, tel: 1, email: 1, number: 1 };

    function harden(el) {
      if (!el || el.nodeName !== 'INPUT') return;
      var type = (el.getAttribute('type') || 'text').toLowerCase();
      if (type === 'checkbox' || type === 'radio' || type === 'file' || type === 'hidden' ||
        type === 'submit' || type === 'button' || type === 'reset') return;
      // Password fields (including data-secret inputs kept as text inside modals): force new-password.
      // Neither the TEXTUAL branch (which would set off) nor current-password — the latter makes Chrome
      // believe "this page has a login password field", so focusing any text box pops saved credentials.
      if (el.hasAttribute('data-secret') || type === 'password') {
        el.setAttribute('autocomplete', 'new-password');
        el.setAttribute('data-lpignore', 'true');
        el.setAttribute('data-1p-ignore', 'true');
        el.setAttribute('data-bwignore', 'true');
        return;
      }
      if (!TEXTUAL[type]) return;
      // Search/filter inputs use one-time-code: the only autocomplete value Chrome / Edge won't use to fill
      // account credentials (off is long ignored by password managers); desktop never shows a code UI because of it.
      var searchish = el.id === 'catFilter' || el.id === 'catNew' || el.id === 'searchInput' || type === 'search';
      el.setAttribute('autocomplete', searchish ? 'one-time-code' : 'off');
      el.setAttribute('data-lpignore', 'true');
      el.setAttribute('data-1p-ignore', 'true');
      el.setAttribute('data-bwignore', 'true');
      el.setAttribute('data-form-type', 'other');
      el.setAttribute('autocorrect', 'off');
      el.setAttribute('autocapitalize', 'off');
      el.setAttribute('spellcheck', 'false');
      // Filter/search boxes are not form fields: with a name attribute Chrome treats them as fillable form items
      // and pops saved credentials on focus. Matches the publish-management search box (which never had a name in
      // the template); this is an extra guard in case a name is added back to the template later.
      if (el.id === 'catFilter' || el.id === 'catNew') el.removeAttribute('name');
    }

    function sweep() {
      var list = document.querySelectorAll('input');
      for (var i = 0; i < list.length; i++) harden(list[i]);
    }

    // These inputs are empty by default in HTML; any non-empty value is browser autofill and gets cleared
    function dropFakeFill() {
      var ids = ['catFilter', 'catNew'];
      for (var i = 0; i < ids.length; i++) {
        var el = document.getElementById(ids[i]);
        if (!el || el.getAttribute('data-touched') === '1') continue;
        if (el.getAttribute('value') === null && el.value !== '') {
          el.value = '';
          if (el.id === 'catFilter' && typeof window.filterCat === 'function') window.filterCat('');
        }
      }
    }

    function markTouched(e) {
      if (e.target && e.target.setAttribute && e.target.nodeName === 'INPUT') {
        e.target.setAttribute('data-touched', '1');
      }
    }

    function start() {
      sweep();
      dropFakeFill();
      setTimeout(function () { sweep(); dropFakeFill(); }, 350);
      document.addEventListener('keydown', markTouched, true);
      document.addEventListener('pointerdown', markTouched, true);
      document.addEventListener('input', markTouched, true);
    }

    if (document.readyState === 'loading') {
      document.addEventListener('DOMContentLoaded', start);
    } else {
      start();
    }

    // Modal inputs are inserted dynamically; markers are applied afterwards
    if (window.MutationObserver) {
      var mo = new MutationObserver(function (records) {
        for (var i = 0; i < records.length; i++) {
          var nodes = records[i].addedNodes;
          for (var j = 0; j < nodes.length; j++) {
            var n = nodes[j];
            if (!n || n.nodeType !== 1) continue;
            if (n.nodeName === 'INPUT') {
              harden(n);
            } else if (n.querySelectorAll) {
              var inner = n.querySelectorAll('input');
              for (var k = 0; k < inner.length; k++) harden(inner[k]);
            }
          }
        }
      });
      mo.observe(document.documentElement, { childList: true, subtree: true });
    }
  })();

  // ---------- Submissions: view by submission ID (batch) / IP allow-deny lists / submission ranking ----------
  var subState = 0, subPage = 1, subSize = 20, subCurrent = 0, subCurrentStatus = 0;

  function subApi(path, method, body) {
    return api(path, method, body).then(function (r) {
      if (!r.ok) throw new Error((r.data && r.data.message) || '请求失败');
      return r.data;
    });
  }

  function stateBadge(s) {
    var cls = s === 1 ? 'ok' : s === 2 ? 'no' : s === 3 ? 'part' : 'wait';
    var text = s === 1 ? '已通过' : s === 2 ? '已拒绝' : s === 3 ? '部分通过' : '待审核';
    return '<span class="sub-state ' + cls + '">' + text + '</span>';
  }

  window.loadBatches = function () {
    var list = document.getElementById('subBatchList');
    var line = document.getElementById('subTotalLine');
    if (!list) return;
    list.innerHTML = '<div class="sub-empty">正在加载…</div>';
    subApi('/api/admin/submissions/batches?state=' + subState + '&page=' + subPage + '&size=' + subSize, 'GET')
      .then(function (d) {
        var items = d.items || [], total = d.total || 0;
        if (line) line.textContent = '共 ' + total + ' 次投稿 · 第 ' + d.page + ' 页';
        // Tab counts use "submission batches" to stay consistent with the list rows (the sidebar badge still shows pending item counts)
        if (d.counts) {
          var m = { 0: 'subCount0', 1: 'subCount1', 2: 'subCount2', 3: 'subCount3' };
          for (var k in m) {
            var el = document.getElementById(m[k]);
            if (el) el.textContent = String(d.counts[k] || 0);
          }
        }
        if (!items.length) {
          list.innerHTML = '<div class="sub-empty">还没有投稿。</div>';
          var pg0 = document.getElementById('subBatchPager');
          if (pg0) pg0.style.display = 'none';
          return;
        }
        var html = '<div class="table-scroll"><table class="grid sub-batch"><colgroup>' +
          '<col style="width:9%"><col style="width:11%"><col style="width:13%"><col style="width:7%">' +
          '<col style="width:26%"><col style="width:11%"><col style="width:9%"><col style="width:14%"></colgroup>' +
          '<thead><tr><th>投稿ID</th><th>提交时间</th><th>提交 IP</th><th>条数</th><th>内容</th>' +
          '<th>发布库</th><th>状态</th><th>操作</th></tr></thead><tbody>';
        for (var i = 0; i < items.length; i++) {
          var b = items[i];
          html += '<tr>' +
            '<td class="nowrap"><b>' + esc(b.code) + '</b></td>' +
            '<td class="nowrap">' + esc(b.createdAt) + '</td>' +
            '<td class="nowrap">' + esc(b.ip) + '</td>' +
            '<td>' + b.itemCount + '</td>' +
            '<td><div class="sub-title">' + esc(b.preview || '') + '</div></td>' +
            '<td>' + esc(b.libraryName || '') + '</td>' +
            '<td>' + stateBadge(b.status) + '</td>' +
            '<td class="row-actions"><button onclick="openBatch(' + b.id + ')">查看</button>' +
            (b.status === 0 ? '<button onclick="decideBatchId(' + b.id + ',1)">通过</button>' +
              '<button class="danger" onclick="decideBatchId(' + b.id + ',0)">拒绝</button>' : '') +
            '</td></tr>';
        }
        html += '</tbody></table></div>';
        list.innerHTML = html;
        renderBatchPager(total, d.page);
      })
      .catch(function (e) {
        list.innerHTML = '<div class="sub-empty">' + esc(e.message) + '</div>';
      });
  };

  function renderBatchPager(total, page) {
    var pg = document.getElementById('subBatchPager');
    if (!pg) return;
    var max = Math.max(1, Math.ceil(total / subSize));
    if (total <= subSize) { pg.style.display = 'none'; return; }
    pg.style.display = '';
    pg.innerHTML = '<span class="total-line" style="margin:0">第 ' + page + ' / ' + max + ' 页</span>' +
      '<span class="pager-btns">' +
      '<button onclick="gotoBatchPage(1)"' + (page <= 1 ? ' disabled' : '') + '>«</button>' +
      '<button onclick="gotoBatchPage(' + (page - 1) + ')"' + (page <= 1 ? ' disabled' : '') + '>上一页</button>' +
      '<button onclick="gotoBatchPage(' + (page + 1) + ')"' + (page >= max ? ' disabled' : '') + '>下一页</button>' +
      '<button onclick="gotoBatchPage(' + max + ')"' + (page >= max ? ' disabled' : '') + '>»</button></span>';
  }

  window.gotoBatchPage = function (p) {
    subPage = Math.max(1, p);
    loadBatches();
  };

  window.openBatch = function (id) {
    subCurrent = id;
    var body = document.getElementById('subBatchBody');
    var title = document.getElementById('subBatchTitle');
    var modal = document.getElementById('subBatchModal');
    if (!body || !modal) return;
    title.textContent = '投稿明细 ' + (id > 0 ? '#' + id : '');
    body.innerHTML = '<div class="sub-empty">正在加载…</div>';
    modal.style.display = 'flex';
    subApi('/api/admin/submissions/batches/' + id, 'GET')
      .then(function (d) {
        var b = d.batch, items = d.items || [];
        subCurrentStatus = b.status;
        title.textContent = '投稿 ' + b.code + ' · ' + b.ip + ' · ' + b.createdAt;
        var html = '<div class="batch-meta">' +
          '<span>投稿ID <b>' + esc(b.code) + '</b></span>' +
          '<span>提交 IP <b>' + esc(b.ip) + '</b></span>' +
          '<span>条数 <b>' + b.itemCount + '</b></span>' +
          '<span>发布库 <b>' + esc(b.libraryName || '') + '</b></span>' +
          '<span>' + stateBadge(b.status) + '</span></div>';
        for (var i = 0; i < items.length; i++) {
          var it = items[i];
          html += '<div class="batch-item">' +
            '<div class="batch-item-head"><b>' + (i + 1) + '. ' + esc(it.title) + '</b>' + stateBadge(it.state) + '</div>' +
            '<div class="batch-item-grid">' +
            '<div><label>链接形式</label><div>' + esc(it.linkType) + '</div></div>' +
            '<div><label>分组</label><div>' + esc(it.groupName) + '</div></div>' +
            '<div><label>平台</label><div>' + esc(it.platform || '—') + '</div></div>' +
            '<div><label>版本</label><div>' + esc(it.version || '—') + '</div></div>' +
            '<div class="span2"><label>URL</label><div><a href="' + esc(it.url) + '" target="_blank" rel="noopener noreferrer">' + esc(it.url) + '</a></div></div>' +
            '<div class="span2"><label>备注</label><div>' + esc(it.remark || '—') + '</div></div>' +
            '<div class="span2"><label>标签</label><div>' + (it.tags && it.tags.length ? it.tags.map(function (t) { return '<span class="sub-tag">#' + esc(t) + '</span>'; }).join(' ') : '—') + '</div></div>' +
            '<div class="span2"><label>附属链接</label><div>' + (it.subLinks && it.subLinks.length ? it.subLinks.map(function (u) { return '<div><a href="' + esc(u) + '" target="_blank" rel="noopener noreferrer">' + esc(u) + '</a></div>'; }).join('') : '—') + '</div></div>' +
            '</div></div>';
        }
        body.innerHTML = html;
        var canAct = b.status === 0;
        document.getElementById('subBatchApprove').style.display = canAct ? '' : 'none';
        document.getElementById('subBatchReject').style.display = canAct ? '' : 'none';
      })
      .catch(function (e) {
        body.innerHTML = '<div class="sub-empty">' + esc(e.message) + '</div>';
      });
  };

  function decideBatchReq(id, approve) {
    return subApi('/api/admin/submissions/batches/' + id + (approve ? '/approve' : '/reject'), 'POST')
      .then(function (d) {
        flash(approve ? '已通过 ' + (d.affected || 0) + ' 条' : '已拒绝 ' + (d.affected || 0) + ' 条');
        closeModal('subBatchModal');
        loadBatches();
      })
      .catch(function (e) { flash(e.message, true); });
  }

  window.decideBatch = function (approve) {
    if (!subCurrent) return;
    decideBatchReq(subCurrent, !!approve);
  };
  window.decideBatchId = function (id, approve) {
    decideBatchReq(id, !!approve);
  };

  // ---------- IP allow / deny lists and ranking ----------
  window.saveIpRule = function () {
    var ip = (document.getElementById('ipRuleIp').value || '').trim();
    var kind = Number(document.getElementById('ipRuleKind').value || 1);
    var note = (document.getElementById('ipRuleNote').value || '').trim();
    if (!ip) { flash('请填写 IP', true); return; }
    subApi('/api/admin/submissions/ips', 'POST', { ip: ip, kind: kind, note: note })
      .then(function () {
        document.getElementById('ipRuleIp').value = '';
        document.getElementById('ipRuleNote').value = '';
        flash('已保存 ' + ip);
        loadIpStats(document.getElementById('ipOnlyWhite').checked);
      })
      .catch(function (e) { flash(e.message, true); });
  };

  window.removeIpRule = function (ip) {
    subApi('/api/admin/submissions/ips/' + encodeURIComponent(ip), 'DELETE')
      .then(function () { flash('已移除 ' + ip); loadIpStats(document.getElementById('ipOnlyWhite').checked); })
      .catch(function (e) { flash(e.message, true); });
  };

  window.loadIpStats = function (onlyWhite) {
    var statBox = document.getElementById('ipStatList');
    var ruleBox = document.getElementById('ipRuleList');
    if (!statBox) return;
    statBox.innerHTML = '<div class="sub-empty">正在加载…</div>';
    subApi('/api/admin/submissions/ips?onlyWhite=' + (onlyWhite ? 1 : 0) + '&limit=200', 'GET')
      .then(function (d) {
        var rules = d.rules || [], stats = d.stats || [];
        if (ruleBox) {
          if (!rules.length) {
            ruleBox.innerHTML = '<div class="sub-empty" style="padding:12px">还没有设置任何 IP 规则。</div>';
          } else {
            var rh = '<div class="ip-rule-head"><span>IP</span><span>类型</span><span>备注</span><span>操作</span></div>';
            for (var i = 0; i < rules.length; i++) {
              var r = rules[i];
              rh += '<div class="ip-rule-row"><span>' + esc(r.IP) + '</span>' +
                '<span>' + (r.Kind === 1 ? '<span class="sub-state ok">白名单</span>' : '<span class="sub-state no">黑名单</span>') + '</span>' +
                '<span>' + esc(r.Note || '—') + '</span>' +
                '<span class="row-actions"><button onclick="removeIpRule(\'' + esc(r.IP) + '\')">移除</button></span></div>';
            }
            ruleBox.innerHTML = rh;
          }
        }
        if (!stats.length) {
          statBox.innerHTML = '<div class="sub-empty">' + (onlyWhite ? '还没有白名单 IP 的投稿记录。' : '还没有投稿记录。') + '</div>';
          return;
        }
        var h = '<div class="table-scroll"><table class="grid sub-batch"><colgroup>' +
          '<col style="width:5%"><col style="width:26%"><col style="width:12%"><col style="width:10%">' +
          '<col style="width:10%"><col style="width:15%"><col style="width:22%"></colgroup>' +
          '<thead><tr><th>#</th><th>IP</th><th>投稿次数</th><th>链接条数</th><th>标记</th><th>最近提交</th><th>备注</th></tr></thead><tbody>';
        for (var j = 0; j < stats.length; j++) {
          var s = stats[j];
          h += '<tr><td>' + (j + 1) + '</td><td><b>' + esc(s.ip) + '</b></td>' +
            '<td>' + s.batches + '</td><td>' + s.items + '</td>' +
            '<td>' + (s.kind === 1 ? '<span class="sub-state ok">白名单</span>' : s.kind === 2 ? '<span class="sub-state no">黑名单</span>' : '—') + '</td>' +
            '<td class="nowrap">' + esc(s.lastAt) + '</td>' +
            '<td>' + esc(s.note || '—') + '</td></tr>';
        }
        h += '</tbody></table></div>';
        statBox.innerHTML = h;
      })
      .catch(function (e) {
        statBox.innerHTML = '<div class="sub-empty">' + esc(e.message) + '</div>';
      });
  };

  window.initSubmissions = function () {
    var list = document.getElementById('subBatchList');
    if (!list) return;
    var tabs = document.getElementById('subTabs');
    if (tabs) {
      tabs.addEventListener('click', function (e) {
        var b = e.target.closest ? e.target.closest('button[data-tab]') : null;
        if (!b) return;
        Array.prototype.forEach.call(tabs.querySelectorAll('button'), function (x) { x.classList.remove('on'); });
        b.classList.add('on');
        var tab = b.getAttribute('data-tab');
        var batchPane = document.getElementById('subBatchPane');
        var ipPane = document.getElementById('subIpPane');
        if (tab === 'ips') {
          batchPane.style.display = 'none';
          ipPane.style.display = '';
          document.getElementById('subTotalLine').textContent = '';
          loadIpStats(document.getElementById('ipOnlyWhite').checked);
          return;
        }
        batchPane.style.display = '';
        ipPane.style.display = 'none';
        subState = Number(tab);
        subPage = 1;
        loadBatches();
      });
    }
    loadBatches();
  };
  if (document.getElementById('subBatchList')) {
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', initSubmissions);
    else initSubmissions();
  }

  // ---------- Notification channels (DingTalk / email) ----------
  function notifyEl(id) { return document.getElementById(id); }
  function notifyVal(id) { var e = notifyEl(id); return e ? e.value.trim() : ''; }
  function notifyOn(id) { var e = notifyEl(id); return !!(e && e.checked); }

  window.loadNotify = function () {
    if (!notifyEl('notifyPanel')) return;
    subApi('/api/admin/notify', 'GET')
      .then(function (d) {
        notifyEl('dingEnabled').checked = !!d.dingEnabled;
        notifyEl('dingWebhook').value = d.dingWebhook || '';
        notifyEl('dingSecret').value = d.dingSecret || '';
        notifyEl('mailEnabled').checked = !!d.mailEnabled;
        notifyEl('smtpHost').value = d.smtpHost || '';
        notifyEl('smtpPort').value = d.smtpPort || 465;
        notifyEl('smtpUser').value = d.smtpUser || '';
        notifyEl('smtpPassword').value = d.smtpPassword || '';
        notifyEl('mailFrom').value = d.mailFrom || '';
        notifyEl('mailTo').value = d.mailTo || '';
        notifyEl('smtpUseTls').checked = !!d.useTls;
        notifyEl('notifyTemplate').value = d.template || '';
      })
      .catch(function (e) { flash(e.message, true); });
  };

  window.saveNotify = function () {
    var payload = {
      dingEnabled: notifyOn('dingEnabled'),
      dingWebhook: notifyVal('dingWebhook'),
      dingSecret: notifyVal('dingSecret'),
      mailEnabled: notifyOn('mailEnabled'),
      smtpHost: notifyVal('smtpHost'),
      smtpPort: Number(notifyVal('smtpPort') || 0),
      smtpUser: notifyVal('smtpUser'),
      smtpPassword: notifyVal('smtpPassword'),
      mailFrom: notifyVal('mailFrom'),
      mailTo: notifyVal('mailTo'),
      useTls: notifyOn('smtpUseTls'),
      template: notifyVal('notifyTemplate')
    };
    subApi('/api/admin/notify', 'PUT', payload)
      .then(function (d) {
        flash('通知设置已保存');
        // Backfill from the response; password fields become masks, avoiding saving plaintext as a new password next time
        notifyEl('smtpPassword').value = d.smtpPassword || '';
        notifyEl('dingSecret').value = d.dingSecret || '';
      })
      .catch(function (e) { flash(e.message, true); });
  };

  window.testNotify = function () {
    subApi('/api/admin/notify/test', 'POST')
      .then(function () { flash('测试通知已发送，请查看钉钉 / 邮箱'); })
      .catch(function (e) { flash(e.message, true); });
  };

  if (notifyEl('notifyPanel')) {
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', loadNotify);
    else loadNotify();
  }

  // ---------- Site icons (favicon) ----------
  // Saving a link resolves its favicon in the background, so a reload right after the
  // save can still show the letter badge. A couple of short polls swap the placeholder
  // for the image once it lands. Nothing here changes existing behaviour: if the image
  // fails to load, onerror removes it and the letter badge stays exactly as before.
  (function () {
    function iconRows() {
      var rows = document.querySelectorAll('.publish-links-grid tr[data-link-id]');
      var out = [];
      for (var i = 0; i < rows.length; i++) {
        if (rows[i].querySelector('.cell-icon[data-icon-pending="1"]')) {
          out.push(Number(rows[i].getAttribute('data-link-id')));
        }
      }
      return out;
    }
    function paint(tr, iconUrl) {
      var badge = tr.querySelector('.cell-icon');
      if (!badge || badge.querySelector('.cell-favicon')) return;
      var img = document.createElement('img');
      img.className = 'cell-favicon';
      img.alt = '';
      img.loading = 'lazy';
      img.referrerPolicy = 'no-referrer';
      img.onerror = function () { img.remove(); };
      img.src = iconUrl;
      badge.appendChild(img);
      badge.setAttribute('data-icon-pending', '0');
      badge.setAttribute('title', '站点图标');
    }
    function pollPendingIcons() {
      var ids = iconRows();
      if (!ids.length) return;
      api('/api/admin/link-icons?ids=' + ids.join(','), 'GET').then(function (r) {
        if (!r.ok) return;
        var items = (r.data && r.data.items) || [];
        for (var i = 0; i < items.length; i++) {
          var it = items[i];
          if (!it || !it.iconUrl) continue;
          var tr = document.querySelector('.publish-links-grid tr[data-link-id="' + it.id + '"]');
          if (tr) paint(tr, it.iconUrl);
        }
      });
    }
    window.pollPendingIcons = pollPendingIcons;
    if (document.querySelector('.publish-links-grid')) {
      // Most sites answer within the first beat; the later passes cover slow hosts and
      // the case where the first attempt timed out.
      var delays = [800, 2500, 6000, 12000];
      for (var i = 0; i < delays.length; i++) setTimeout(pollPendingIcons, delays[i]);
    }

    var iconTimer = null;
    function pollIconJob() {
      var bar = document.getElementById('iconProgress');
      fetch('/api/admin/link-icons/status', { headers: { 'Authorization': 'Bearer ' + token() } })
        .then(function (r) { return r.json(); })
        .then(function (s) {
          if (bar) {
            bar.style.display = '';
            bar.textContent = s.done + '/' + s.total + '  ✓' + s.ok + '  ✗' + s.failed + (s.message ? '  ' + s.message : '');
          }
          if (s.running) {
            iconTimer = setTimeout(pollIconJob, 1200);
            return;
          }
          iconTimer = null;
          if (s.done > 0) setTimeout(function () { location.reload(); }, 900);
        })
        .catch(function () { iconTimer = null; });
    }
    // Back-fills existing rows: the table selection wins, otherwise the 200 least
    // recently attempted links (hosts are cached, so a big library is cheap).
    window.startIconBackfill = function () {
      var ids = selectedIds();
      var payload = ids.length ? { ids: ids, scope: 'selected' } : { scope: 'all', limit: 200 };
      api('/api/admin/link-icons/run', 'POST', payload).then(function (r) {
        if (!r.ok) { flash(r.data.message || '补图标启动失败', true); return; }
        pollIconJob();
      });
    };
    if (document.getElementById('iconProgress')) {
      fetch('/api/admin/link-icons/status', { headers: { 'Authorization': 'Bearer ' + token() } })
        .then(function (r) { return r.json(); })
        .then(function (s) { if (s.running) pollIconJob(); })
        .catch(function () {});
    }
  })();
})();
