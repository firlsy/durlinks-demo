// Admin console frontend script: SSR pages + a few fetch interactions (the .NET version's code-behind equivalent)
//
// API 调用约定（D5）：新代码统一用 subApi(path, method, body)—— api() 的薄包装，
// 失败时抛错，调用方只写 .then + .catch。老代码仍有直接调 api() 后手工判断
// r.ok 的写法（LLM / 用户 / 检测等节），随手改只做改动小、风险低的，不大面积重构。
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

  // apiResult turns a fetch Response into the {ok, status, data} shape every
  // admin call uses: 401 logs out and throws, a JSON body is parsed, anything
  // else becomes a readable message. Every admin API answers JSON
  // (writeOK/writeJSON/writeErr); a 2xx with a non-JSON body (e.g. a proxy
  // error page served as 200) is a failure, not a success — otherwise
  // importExcel would report a false "导入完成". An empty body is the one
  // exception: the single-category DELETE answers 204 No Content, so an
  // empty body keeps r.ok and data stays {}.
  function apiResult(r) {
    if (r.status === 401) {
      var err = new Error('登录已失效');
      err.authFailed = true;
      logout();
      throw err;
    }
    return r.text().then(function (raw) {
      if (!raw) {
        var emptyData = {};
        if (!r.ok) emptyData = { message: httpFailureMessage(r.status, '') };
        return { ok: r.ok, status: r.status, data: emptyData };
      }
      var data;
      try { data = JSON.parse(raw); }
      catch (e) {
        return { ok: false, status: r.status, data: { message: httpFailureMessage(r.status, raw) } };
      }
      return { ok: r.ok, status: r.status, data: data };
    });
  }

  // apiNetworkError is the shared catch for api()/apiForm()/apiBlob():
  // 401 has already triggered navigation; hand control back to the caller to stop the flow. Other failures
  // (offline, DNS, timeout) are turned into a "failure result" instead of a rejection — otherwise the
  // button-restoration code in the caller's .then never runs and the UI stays stuck on "Saving...".
  function apiNetworkError(e) {
    if (e && e.authFailed) throw e;
    return { ok: false, status: 0, data: { message: '网络异常，未能连上服务端（' + (e && e.message ? e.message : '请求被中断') + '）' } };
  }

  function api(path, method, body) {
    return fetch(path, {
      method: method,
      headers: { 'Content-Type': 'application/json', 'Authorization': 'Bearer ' + token() },
      body: body === undefined ? null : JSON.stringify(body)
    }).then(apiResult).catch(apiNetworkError);
  }

  // apiForm(path, formData): like api() but for multipart FormData bodies
  // (Excel / package imports). No Content-Type header: the browser sets the
  // multipart boundary itself. Same {ok, status, data} shape as api().
  function apiForm(path, formData) {
    return fetch(path, {
      method: 'POST',
      headers: { 'Authorization': 'Bearer ' + token() },
      body: formData
    }).then(apiResult).catch(apiNetworkError);
  }

  // apiBlob(path, body): like api() but for endpoints that answer with a file
  // (package export). On success returns {ok: true, status, blob}; on failure
  // the same {ok: false, status, data} shape as api().
  function apiBlob(path, body) {
    return fetch(path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': 'Bearer ' + token() },
      body: JSON.stringify(body)
    }).then(function (r) {
      // 401 goes through apiResult so the logout+throw logic lives in one place.
      if (r.status === 401) return apiResult(r);
      if (!r.ok) return apiResult(r);
      return r.blob().then(function (blob) { return { ok: true, status: r.status, blob: blob }; });
    }).catch(apiNetworkError);
  }

  // pollJobStatus(path, intervalMs, onStatus, onError): repeatedly GETs a JSON
  // status endpoint until onStatus(status) returns false. Uses api() so 401
  // handling (logout) and network-error handling match every other admin call;
  // the three status pollers below used to hand-roll fetch + setTimeout each.
  // onError is optional and runs once when a poll fails (e.g. to re-enable a
  // button); without it a failed poll just stops silently, as before.
  function pollJobStatus(path, intervalMs, onStatus, onError) {
    api(path, 'GET').then(function (r) {
      if (!r.ok) { if (onError) onError(r); return; }
      if (onStatus(r.data)) setTimeout(function () { pollJobStatus(path, intervalMs, onStatus, onError); }, intervalMs);
    }).catch(function (e) { if (onError) onError(e); });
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
    // An empty-cleanup delete runs in 1000-item chunks; closing (and
    // reopening, which resets the scan state) mid-delete would silently
    // abandon the remaining chunks. Keep the modal open until it finishes.
    if (id === 'catManageModal' && typeof catEmptyState !== 'undefined' &&
        catEmptyState.busy && catEmptyState.busyKind === 'delete') {
      return;
    }
    var m = document.getElementById(id);
    if (m) m.style.display = 'none';
    // Leaving the link editor by any path (取消 / ×) ends a submission
    // review edit; a stale subEditId would hijack the next plain save.
    if (id === 'linkModal') subEditId = 0;
    // Closing the review dialog by hand ends an in-place 去审核 session
    // (finishInPlaceReview clears the flag itself before closing).
    if (id === 'subBatchModal') subReviewInPlace = false;
    // Empty-scan cleanup stays in the modal so several kinds can be cleaned
    // in one session; closing it reloads once so the left list catches up.
    if (id === 'catManageModal' && catEmptyDirty) {
      catEmptyDirty = false;
      reloadSoon('分类已更新');
    }
    // The one-time API-token plaintext must not linger in the DOM
    // after its modal closes (Esc / × / button all land here).
    if (id === 'apiTokenModal') {
      var plain = document.getElementById('apiTokenPlain');
      if (plain) plain.textContent = '';
    }
    if (id === 'askModal' && askHandler) {
      // Dismissed via × / 取消 — the confirm button clears the handler
      // first, so reaching here means the user declined.
      var cancel = askCancelHandler; askHandler = null; askCancelHandler = null;
      if (cancel) cancel();
    }
    hideSecrets();
  };

  // Modals only close via the top-right ×, each modal's own "Cancel" button, or Esc (top-most only).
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
    // The chevron icon flips via CSS on the container's folded class; the
    // button itself never moves and its content is never rewritten.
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
  window.applySrc = function (v) { window.applyFilter('importSource', v); };
  window.applySize = function (v) { withParam('size', v, true); };
  window.applyPage = function (v) { withParam('page', v, false); };

  // Checkbox selection
  // 三个列表（发布/分组页、任务中心、检测面板）判断「哪些勾上了」和同步「全选框三态」
  // 的规则完全一样，只有选择器不同，所以放在这里各写一次。
  function checkedIds(sel) {
    var out = [], boxes = document.querySelectorAll(sel);
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) out.push(Number(boxes[i].value));
    return out;
  }
  // checkedValues is the string-valued twin of checkedIds: category values are
  // names, not numbers, so Number() must not be applied to them (D10).
  function checkedValues(sel) {
    var out = [], boxes = document.querySelectorAll(sel);
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) out.push(boxes[i].value);
    return out;
  }
  function syncTriState(all, boxes) {
    if (!all) return;
    var on = 0;
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) on++;
    all.checked = boxes.length > 0 && on === boxes.length;
    all.indeterminate = on > 0 && on < boxes.length;
  }

  // ---------- Shared cross-page checkbox selection: makePageSel ----------
  // 共享选择器：链接检测、投稿管理、任务中心三个 JS 渲染列表的批量勾选语义
  // 统一成跨页保留，共用这一个工厂，不再各写一份映射。
  //   · 选择状态存在内存映射（id -> true）里，不读当页 DOM：翻页、轮询重渲染
  //     后勾选不丢；批量操作取 ids() 的全部 id（含其他页的）；
  //   · 换筛选 / 换搜索词 / 换发布库（即结果集变了）时清空：旧勾选属于另一组
  //     结果，留着会被批量操作悄悄带走。各视图在加载前把当前筛选拼成签名
  //     传给 clearIfFilterChanged()，签名变了就清空；翻页、轮询重载时签名
  //     不变，勾选保留；改每页条数只换分页不换结果集，同样保留；
  //   · 手动清除：各视图的“清除勾选 / 清除选择 / 取消选择”按钮调 clear()，
  //     并把当页复选框同步取消勾选；
  //   · 批量执行成功后清空：本轮已消费，避免误点重跑；失败不清空；
  //   · 超限：各视图批量执行前按自己的上限（检测每轮 500、投稿批量审核每批
  //     100、任务批量导入 100）弹确认框，文案与检测现有写法一致，确认后只发
  //     前 M 条（见 overLimitText / first）——投稿与任务的后端对超限是直接
  //     400 拒绝，不截断，所以前端必须先截断再发；
  //   · 全选框只管当页可见行（toggleAll），三态由各视图的 refresh 按当页
  //     勾选同步（syncTriState）。
  // 发布管理主列表（.row-check）不在此列：它翻页/筛选都走整页刷新
  // （location.href），内存映射活不过一次跳转，仍用下面的当页 DOM 读取
  // （checkedIds / selectedIds），语义保持“仅当页”不变。
  // opts.idOf(box): 从复选框取 id，默认读 value；投稿列表的复选框用
  // data-subid 存 id，建工厂时传入。
  function makePageSel(opts) {
    opts = opts || {};
    var idOf = opts.idOf || function (b) { return Number(b.value); };
    var map = {};
    var sig = '';
    function ids() {
      var out = [];
      for (var k in map) if (map[k]) out.push(Number(k));
      out.sort(function (a, b) { return a - b; });
      return out;
    }
    function set(id, on) {
      if (on) map[id] = true;
      else delete map[id];
    }
    return {
      ids: ids,
      count: function () { return ids().length; },
      has: function (id) { return !!map[id]; },
      set: set,
      toggleOne: set,
      toggleAll: function (boxes, on) {
        for (var i = 0; i < boxes.length; i++) {
          boxes[i].checked = !!on;
          set(idOf(boxes[i]), !!on);
        }
      },
      drop: function (id) { delete map[id]; },
      clear: function () { map = {}; },
      // 结果集签名变了就清空并返回 true；不变返回 false（翻页/轮询走这里）。
      clearIfFilterChanged: function (newSig) {
        if (newSig === sig) return false;
        sig = newSig;
        map = {};
        return true;
      },
      first: function (n) { return ids().slice(0, n); },
      // 超限确认框文案，与检测 runChecks('selected') 的现有写法一致：
      // “已选 N 条，本轮最多检测前 500 条（按编号顺序），其余 M 条本次不检测，
      // 需再勾选跑下一轮。继续？”
      overLimitText: function (n, limit, unit, verb) {
        return '已选 ' + n + ' ' + unit + '，本轮最多' + verb + '前 ' + limit + ' ' + unit +
          '（按编号顺序），其余 ' + (n - limit) + ' ' + unit + '本次不' + verb + '，需再勾选跑下一轮。继续？';
      }
    };
  }
  function selectedIds() { return checkedIds('.row-check'); }
  function refreshSel() {
    var ids = selectedIds();
    var el = document.getElementById('selCount');
    if (el) el.textContent = String(ids.length);
    var scope = document.getElementById('enrichScope');
    if (scope) scope.textContent = ids.length ? ('✦ AI 补料（已选 ' + ids.length + ' 条）') : '✦ AI 补料';
    var checkBtn = document.getElementById('batchCheckBtn');
    if (checkBtn && !checkBtn.getAttribute('data-running')) {
      checkBtn.disabled = !ids.length;
      checkBtn.textContent = ids.length ? ('检测（' + ids.length + '）') : '检测';
    }
    syncTriState(document.getElementById('checkAll'), document.querySelectorAll('.row-check'));
  }
  function bindCheckAll() {
    var checkAll = document.getElementById('checkAll');
    if (!checkAll || checkAll.dataset.bound) return;
    checkAll.dataset.bound = '1';
    checkAll.addEventListener('change', function () {
      var boxes = document.querySelectorAll('.row-check');
      for (var i = 0; i < boxes.length; i++) boxes[i].checked = checkAll.checked;
      refreshSel();
    });
  }
  bindCheckAll();
  document.addEventListener('change', function (e) {
    if (e.target && e.target.classList && e.target.classList.contains('row-check')) refreshSel();
  });
  refreshSel();


  // ---------- Operation undo bar (30s, server token) ----------
  // Batch ops reload the list, so the token is stashed in
  // sessionStorage with its expiry and the bar reappears after the
  // reload with the remaining countdown.
  var undoTimer = null;
  function clearUndoStash() { try { sessionStorage.removeItem('durlinks_undo'); } catch (e) {} }
  window.showUndo = function (undo) {
    if (!undo || !undo.token) return;
    var expiresAt = Date.now() + (undo.expiresIn || 30) * 1000;
    try { sessionStorage.setItem('durlinks_undo', JSON.stringify({ token: undo.token, label: undo.label || '已操作', expiresAt: expiresAt })); } catch (e) {}
    renderUndoBar(undo.token, undo.label || '已操作', expiresAt);
  };
  function renderUndoBar(token, label, expiresAt) {
    var bar = document.getElementById('undoBar');
    if (!bar) {
      bar = document.createElement('div');
      bar.id = 'undoBar';
      bar.className = 'undo-bar';
      document.body.appendChild(bar);
    }
    bar.innerHTML = '';
    var text = document.createElement('span');
    var btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'undo-btn';
    btn.textContent = '撤销';
    var close = document.createElement('button');
    close.type = 'button';
    close.className = 'undo-close';
    close.textContent = '×';
    close.title = '关闭';
    bar.appendChild(text);
    bar.appendChild(btn);
    bar.appendChild(close);
    bar.hidden = false;
    clearInterval(undoTimer);
    var tick = function () {
      var left = Math.ceil((expiresAt - Date.now()) / 1000);
      if (left <= 0) { bar.hidden = true; clearInterval(undoTimer); clearUndoStash(); return; }
      text.textContent = label + '（' + left + ' 秒内可撤销）';
    };
    tick();
    undoTimer = setInterval(tick, 500);
    close.onclick = function () { bar.hidden = true; clearInterval(undoTimer); clearUndoStash(); };
    btn.onclick = function () {
      btn.disabled = true;
      api('/api/admin/links/undo', 'POST', { token: token }).then(function (r) {
        clearUndoStash();
        bar.hidden = true;
        clearInterval(undoTimer);
        if (r.ok) {
          var msg = '已撤销，恢复 ' + (r.data.restored || 0) + ' 条';
          if (r.data.skipped) msg += '（' + r.data.skipped + ' 条已被改动，跳过）';
          reloadSoon(msg);
        } else flash(r.data.message || '撤销失败', true);
      }).catch(function () { btn.disabled = false; flash('撤销失败', true); });
    };
  }
  (function restoreUndoBar() {
    try {
      var raw = sessionStorage.getItem('durlinks_undo');
      if (!raw) return;
      var u = JSON.parse(raw);
      if (u && u.token && u.expiresAt > Date.now()) renderUndoBar(u.token, u.label, u.expiresAt);
      else clearUndoStash();
    } catch (e) {}
  })();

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
      if (r.ok) {
        var n = (r.data.affected == null ? ids.length : r.data.affected);
        var skipped = r.data.skippedPending || 0;
        var skippedHidden = r.data.skippedSiteHidden || 0;
        var missing = ids.length - n - skipped - skippedHidden;
        var extra = '';
        if (skipped) extra += '（其中 ' + skipped + ' 条待审核，未操作）';
        if (skippedHidden) extra += '（其中 ' + skippedHidden + ' 条在全站隐藏库，未操作）';
        if (missing > 0) extra += '（其余 ' + missing + ' 条不存在或已删除）';
        showUndo(r.data.undo); reloadSoon('已' + (hide ? '隐藏' : '显示') + ' ' + n + ' 条' + extra);
      } else flash(r.data.message || '操作失败', true);
    });
  };
  // AI 补料行「检测」：对勾选链接做服务端批量检测，复用任务中心的
  // scope=selected 队列（上限 500 条，超限确认后只发前 500 条）。
  // 反馈与单条检测一致：按钮转「检测中…」，轮询到任务结束自动刷新列表；
  // 排队/去重命中时闪任务中心同款提示。
  window.batchCheckSelected = function (btn) {
    var ids = needSel(); if (!ids) return;
    var submit = function (sendIds) {
      if (btn) {
        btn.setAttribute('data-label', '检测');
        btn.setAttribute('data-running', '1');
        btn.disabled = true;
        btn.textContent = '检测中…';
      }
      var done = function () {
        if (btn) btn.removeAttribute('data-running');
        resetStandaloneCheck(btn);
        refreshSel();
      };
      api('/api/admin/checks/run', 'POST', { ids: sendIds, scope: 'selected', source: 'server' }).then(function (r) {
        if (!r.ok) { done(); flash(r.data.message || '启动检测失败', true); return; }
        var t = r.data || {};
        if (t.deduplicated) {
          flash('已有相同检测任务在进行中（已检测 ' + (t.done || 0) + '/' + (t.total || 0) + ' 条），未重复创建');
        } else if (t.status === 'queued' && (t.queuePosition || 0) > 1) {
          flash('已提交检测任务，排队第 ' + t.queuePosition + ' 位，共 ' + (t.total || 0) + ' 条，可在任务中心查看');
        } else {
          flash('已开始检测选中的 ' + (t.total || sendIds.length) + ' 条');
        }
        // pollStandaloneCheck resets the button and reloads the list when
        // this task leaves the queue; clear the running marker first so
        // refreshSel can re-enable the button after the reset.
        if (btn) btn.removeAttribute('data-running');
        pollStandaloneCheck(btn, t.id);
      }).catch(function () { done(); flash('启动检测失败', true); });
    };
    if (ids.length > 500) {
      ask('检测选中', '已选 ' + ids.length + ' 条，本轮最多检测前 500 条（按编号顺序），其余 ' +
        (ids.length - 500) + ' 条本次不检测，需再勾选跑下一轮。继续？', 'confirm', '',
        function () { submit(ids.slice(0, 500)); });
      return;
    }
    submit(ids);
  };
  window.batchDel = function () {
    var ids = needSel(); if (!ids) return;
    ask('批量删除', '将删除选中的 ' + ids.length + ' 条链接（软删除，界面不再展示）。', 'delete', '', function () {
      api('/api/admin/links/batch', 'DELETE', { ids: ids }).then(function (r) {
        if (r.ok) {
          var n = (r.data.affected == null ? ids.length : r.data.affected);
          var sh = r.data.skippedSiteHidden || 0; showUndo(r.data.undo); reloadSoon('已删除 ' + n + ' 条' + (sh ? '（其中 ' + sh + ' 条在全站隐藏库，未操作）' : '') + (n + sh < ids.length ? '（其余 ' + (ids.length - n - sh) + ' 条不存在或已删除）' : ''));
        } else flash(r.data.message || '删除失败', true);
      });
    });
  };
  // Batch star / unstar (F round): idempotent on the server — rows
  // already in the target state come back as `unchanged` and keep
  // their StarredAt / manual position.
  window.batchStar = function (star) {
    var ids = needSel(); if (!ids) return;
    api('/api/admin/links/batch/star', 'POST', { ids: ids, starred: star }).then(function (r) {
      if (r.ok) {
        var n = r.data.affected || 0;
        var unchanged = r.data.unchanged || 0;
        var sh = r.data.skippedSiteHidden || 0;
        var extra = '';
        if (unchanged) extra += '（其中 ' + unchanged + ' 条已是' + (star ? '精选' : '非精选') + '，未改动）';
        if (sh) extra += '（其中 ' + sh + ' 条在全站隐藏库，未操作）';
        var missing = ids.length - n - unchanged - sh;
        if (missing > 0) extra += '（其余 ' + missing + ' 条不存在或已删除）';
        showUndo(r.data.undo); reloadSoon('已' + (star ? '加入精选 ' : '取消精选 ') + n + ' 条' + extra);
      } else flash(r.data.message || '操作失败', true);
    });
  };
  // P3-2 (global review 2026-12-10): copy is not idempotent — a double
  // click would duplicate every selected link. One in-flight flag covers
  // both buttons (move is idempotent, but sharing the guard is harmless).
  var transferBusy = false;
  window.transfer = function (isCopy) {
    if (transferBusy) return;
    var ids = needSel(); if (!ids) return;
    var sel = document.getElementById('targetLib');
    var target = sel ? Number(sel.value) : 0;
    if (!target) { flash('请选择目标发布库', true); return; }
    transferBusy = true;
    api('/api/admin/links/' + (isCopy ? 'copy' : 'move'), 'POST', { ids: ids, targetLibraryId: target })
      .then(function (r) {
        if (r.ok) { var sh2 = r.data.skippedSiteHidden || 0; var sp2 = r.data.skippedPending || 0; showUndo(r.data.undo); reloadSoon('已' + (isCopy ? '复制' : '移动') + ' ' + (r.data.affected || r.data.copied || r.data.moved || 0) + ' 条' + (sp2 ? '（其中 ' + sp2 + ' 条待审核，未操作）' : '') + (sh2 ? '（其中 ' + sh2 + ' 条在全站隐藏库，未操作）' : '')); }
        else { transferBusy = false; flash(r.data.message || '操作失败', true); }
      });
  };

  // ---------- Link table: 操作 column 更多 ▾ dropdown ----------
  // The menu stays inside its row (so moveStarred/setStar keep working
  // through btn.closest('tr')) but is position:fixed, so the table's
  // scroll container and the sticky columns never clip it. One menu at
  // a time; it closes on outside click, Esc, any scroll/resize, and
  // after an item is chosen.
  var opsOpen = null; // { btn, menu, td }
  function closeOpsMenu(refocus) {
    if (!opsOpen) return;
    opsOpen.menu.hidden = true;
    opsOpen.btn.setAttribute('aria-expanded', 'false');
    if (opsOpen.td) opsOpen.td.classList.remove('ops-open');
    if (refocus) opsOpen.btn.focus();
    opsOpen = null;
  }
  function placeOpsMenu(btn, menu) {
    var r = btn.getBoundingClientRect();
    var w = menu.offsetWidth, h = menu.offsetHeight;
    var left = Math.max(8, Math.min(r.right - w, window.innerWidth - w - 8));
    var top = r.bottom + 4;
    if (top + h > window.innerHeight - 8) top = Math.max(8, r.top - h - 4);
    menu.style.left = left + 'px';
    menu.style.top = top + 'px';
  }
  window.toggleOpsMenu = function (btn) {
    var menu = btn.parentNode.querySelector('.ops-menu');
    if (!menu) return;
    if (opsOpen && opsOpen.menu === menu) { closeOpsMenu(false); return; }
    closeOpsMenu(false);
    menu.hidden = false;
    placeOpsMenu(btn, menu);
    btn.setAttribute('aria-expanded', 'true');
    // The sticky td is a stacking context: without lifting it, later
    // rows' sticky 编辑/操作 cells paint over the fixed menu.
    var td = btn.closest ? btn.closest('td') : null;
    if (td) td.classList.add('ops-open');
    opsOpen = { btn: btn, menu: menu, td: td };
    var first = menu.querySelector('button:not([disabled])');
    if (first) first.focus({ preventScroll: true });
  };
  document.addEventListener('mousedown', function (e) {
    if (opsOpen && !opsOpen.btn.parentNode.contains(e.target)) closeOpsMenu(false);
  });
  document.addEventListener('keydown', function (e) {
    if (!opsOpen) return;
    if (e.key === 'Escape') { closeOpsMenu(true); return; }
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
    var items = opsOpen.menu.querySelectorAll('button:not([disabled])');
    if (!items.length) return;
    e.preventDefault();
    var idx = Array.prototype.indexOf.call(items, document.activeElement);
    idx = e.key === 'ArrowDown'
      ? (idx + 1) % items.length
      : (idx <= 0 ? items.length - 1 : idx - 1);
    items[idx].focus({ preventScroll: true });
  });
  // Capture phase: scrolling the table container (not just the page)
  // must close the fixed menu before it detaches from its button.
  window.addEventListener('scroll', function () { closeOpsMenu(false); }, true);
  window.addEventListener('resize', function () { closeOpsMenu(false); });
  document.addEventListener('click', function (e) {
    if (!opsOpen) return;
    var item = e.target.closest ? e.target.closest('.ops-menu button') : null;
    if (item && opsOpen.menu.contains(item)) closeOpsMenu(false);
  });

  // Pending-submission rows (publish/featured/categories 更多 menu):
  // open that link's submission batch review dialog in place on the
  // current page (the modal is rendered globally), highlighting the
  // link itself — no jump to 前端管理. Deciding there closes the
  // dialog and syncs the list behind it without a reload (see
  // subReviewInPlace). A pending row without a batch number (legacy
  // data) still lands on the review list.
  window.goReview = function (batchId, linkId) {
    if (batchId > 0 && document.getElementById('subBatchModal')) {
      openBatch(batchId, linkId, true);
      return;
    }
    go('/console?view=submissions');
  };

  // 更多 menu 标记可用/标记失效 + 工具栏批量 (publish/featured/
  // categories): same manual-ok endpoints as the task-center check
  // list, but rows are updated in place — menu label, 人工可用 badge,
  // 检测 badge, dead-row styling and the 自动隐藏 state — instead of
  // reloading the page.
  function applyManualOkRow(tr, id, marked, d) {
    d = d || {};
    if (!tr) return;
    var btn = tr.querySelector('.ops-menu .manual-ok-btn');
    if (btn) {
      btn.setAttribute('data-manual-ok', marked ? '1' : '0');
      btn.textContent = marked ? '标记失效' : '标记可用';
      btn.title = marked ? '标记失效：取消人工标记，恢复以检测结果判定'
        : '人工标记可用：检测误判时标记后检测结果不再改变状态';
    }
    var nameCell = tr.querySelector('.cell-name');
    var badge = nameCell ? nameCell.querySelector('.badge.manual-ok') : null;
    if (marked && nameCell && !badge) {
      badge = document.createElement('span');
      badge.className = 'badge manual-ok';
      badge.textContent = '人工可用';
      var parts = [];
      if (d.manualOkBy) parts.push('标记人 ' + d.manualOkBy);
      if (d.manualOkAt) parts.push(fmtCheckTime(d.manualOkAt) || d.manualOkAt);
      badge.title = '人工标记可用：检测结果不再改变状态' + (parts.length ? ' · ' + parts.join(' · ') : '');
      var anchor = nameCell.querySelector('.badge.content-changed') || nameCell.querySelector('.cell-title');
      if (anchor && anchor.nextSibling) nameCell.insertBefore(badge, anchor.nextSibling);
      else nameCell.appendChild(badge);
    } else if (!marked && badge) {
      badge.remove();
    }
    var checkBadgeEl = tr.querySelector('.publish-check-cell .badge');
    if (checkBadgeEl) {
      var labels = { '': '未检测', ok: '有效', broken: '失效', blocked: '受限', warn: '异常', unreachable: '无法访问', timeout: '超时', unsupported: '不支持' };
      var st = d.checkStatus != null ? d.checkStatus : (marked ? 'ok' : '');
      checkBadgeEl.className = 'badge ' + (st ? 'check-' + st : 'check-none');
      checkBadgeEl.textContent = labels[st] || st;
      checkBadgeEl.title = '';
    }
    if (marked) {
      tr.classList.remove('row-dead', 'row-autohidden');
      tr.removeAttribute('title');
      var stateCell = tr.querySelector('.link-state-cell');
      if (stateCell && stateCell.textContent === '自动隐藏') {
        stateCell.textContent = d.isHidden ? '已隐藏' : '可见';
      }
      var hideBtn = tr.querySelector('.ops-menu .hide-btn');
      if (hideBtn) {
        hideBtn.textContent = d.isHidden ? '显示' : '隐藏';
        hideBtn.setAttribute('onclick', 'setHidden(' + id + ',' + (d.isHidden ? 'false' : 'true') + ')');
      }
    }
  }
  window.toggleManualOkMenu = function (id, btn) {
    if (!btn || btn.disabled) return;
    var on = btn.getAttribute('data-manual-ok') !== '1';
    btn.disabled = true;
    api('/api/admin/links/' + id + '/manual-ok', 'POST', { manualOk: on }).then(function (r) {
      btn.disabled = false;
      if (!r.ok) { flash(r.data.message || '操作失败', true); return; }
      var d = r.data || {};
      var marked = !!d.manualOk;
      flash(marked ? '已标记为人工可用，检测结果不再改变其状态' : '已取消人工可用标记，恢复以检测结果为准');
      applyManualOkRow(btn.closest ? btn.closest('tr') : null, id, marked, d);
    }).catch(function () { btn.disabled = false; flash('操作失败，请重试', true); });
  };
  // Toolbar batch: reuses the task-center batch endpoint (cap 1000,
  // over-limit confirms then sends the first 1000, same as there).
  // The server returns each eligible row's post-state; only those
  // rows flip in place, so site-hidden-library skips and missing ids
  // keep their real state. Counts come from the server
  // (affected/unchanged/skipped), like batchStar's flash.
  var batchManualOkBusy = false;
  window.batchManualOkMenu = function (on) {
    if (batchManualOkBusy) return;
    var ids = needSel(); if (!ids) return;
    var submit = function (sendIds) {
      batchManualOkBusy = true;
      api('/api/admin/links/batch/manual-ok', 'POST', { ids: sendIds, manualOk: !!on }).then(function (r) {
        batchManualOkBusy = false;
        if (!r.ok) { flash(r.data.message || '操作失败', true); return; }
        var d = r.data || {};
        var affected = d.affected || 0, unchanged = d.unchanged || 0, skipped = d.skippedSiteHidden || 0;
        var missing = sendIds.length - affected - unchanged - skipped;
        if (Array.isArray(d.rows)) {
          d.rows.forEach(function (row) {
            var tr = document.querySelector('tr[data-link-id="' + row.id + '"]');
            if (tr) applyManualOkRow(tr, row.id, !!row.manualOk, row);
          });
        } else {
          sendIds.forEach(function (id) {
            var tr = document.querySelector('tr[data-link-id="' + id + '"]');
            if (tr) applyManualOkRow(tr, id, !!on, {});
          });
        }
        flash('已批量' + (on ? '标记可用' : '标记失效') + '：生效 ' + affected + ' 条，未改动 ' +
          unchanged + ' 条（已是' + (on ? '人工可用' : '未标记') + '），跳过 ' + skipped + ' 条（全站隐藏库）' +
          (missing > 0 ? '，其余 ' + missing + ' 条不存在或已删除' : ''));
      }).catch(function () { batchManualOkBusy = false; flash('操作失败，请重试', true); });
    };
    if (ids.length > 1000) {
      ask(on ? '批量标记可用' : '批量标记失效',
        '已选 ' + ids.length + ' 条，本轮最多' + (on ? '标记' : '标记失效') + '前 1000 条（按编号顺序），其余 ' +
        (ids.length - 1000) + ' 条本次不处理，需再勾选跑下一轮。继续？',
        'confirm', '', function () { submit(ids.slice(0, 1000)); });
      return;
    }
    submit(ids);
  };

  window.setHidden = function (id, hide) {
    api('/api/admin/links/' + id + '/hidden', 'PATCH', { hidden: hide }).then(function (r) {
      if (r.ok) { showUndo(r.data.undo); reloadSoon(hide ? '已隐藏' : '已显示'); } else flash(r.data.message || '操作失败', true);
    });
  };

  // Featured channel (Phase 6 item 3 star): toggle the star in place. The
  // button carries its own state in data-starred, so a double-click while
  // the request is in flight is dropped (btn.disabled) and the row never
  // needs a reload — unlike setHidden above, which still reloads.
  window.setStar = function (id, btn) {
    if (!btn || btn.disabled) return;
    var starred = btn.getAttribute('data-starred') !== '1';
    btn.disabled = true;
    api('/api/admin/links/' + id + '/star', 'POST', { starred: starred }).then(function (r) {
      btn.disabled = false;
      if (r.ok) {
        // Trust the server's answer, not the pre-request guess: if another
        // session changed the star in between, the row must show the truth.
        var nowStarred = (r.data && typeof r.data.isStarred === 'boolean') ? r.data.isStarred : starred;
        btn.setAttribute('data-starred', nowStarred ? '1' : '0');
        if (nowStarred) btn.classList.add('on'); else btn.classList.remove('on');
        btn.textContent = nowStarred ? '★ 精选' : '☆ 精选';
        btn.title = nowStarred ? '取消精选' : '加入精选';
        // Keep the ★ before the link name in sync without a reload.
        var row = btn.closest ? btn.closest('tr') : null;
        var titleEl = row ? row.querySelector('.cell-title') : null;
        if (titleEl) {
          var mark = titleEl.querySelector('.star-mark');
          if (nowStarred && !mark) {
            mark = document.createElement('span');
            mark.className = 'star-mark';
            mark.title = '精选';
            mark.textContent = '★';
            titleEl.insertBefore(mark, titleEl.firstChild);
          } else if (!nowStarred && mark) mark.remove();
        }
        showUndo(r.data.undo); flash(nowStarred ? '已加入精选' : '已取消精选');
        // On the featured view, an unstar drops the row from this list at
        // once: the view only lists starred links, so the row no longer
        // belongs here. Keep the count badge and the pager total in sync;
        // when the list empties, reload so the SSR empty state shows
        // instead of a bare table.
        if (!nowStarred) {
          var u = null;
          try { u = new URL(location.href); } catch (e) { /* old browser: keep the row */ }
          if (u && u.searchParams.get('view') === 'featured') {
            var tr = btn.closest ? btn.closest('tr') : null;
            if (tr) {
              tr.remove();
              var badge = document.querySelector('.panel-title .badge');
              if (badge) {
                var n = parseInt(badge.textContent, 10);
                if (!isNaN(n) && n > 0) badge.textContent = String(n - 1);
              }
              var totalLine = document.querySelector('.total-line');
              if (totalLine) {
                var m = totalLine.textContent.match(/共\s*(\d+)\s*条/);
                if (m) {
                  var tn = parseInt(m[1], 10);
                  if (!isNaN(tn) && tn > 0) totalLine.textContent = totalLine.textContent.replace(m[0], '共 ' + (tn - 1) + ' 条');
                }
              }
              if (!document.querySelector('.links-grid tbody tr')) location.reload();
            }
          }
        }
      } else flash(r.data.message || '操作失败', true);
    }).catch(function () { btn.disabled = false; });
  };

  // Manual featured order (F round): swap the row with its neighbour
  // on this page, then persist the page's relative order; the server
  // merges it into the global order (other pages keep their slots)
  // and renumbers. A failed save reloads so the page never shows an
  // order the server did not accept.
  var starOrderBusy = false;
  window.moveStarred = function (id, dir, btn) {
    if (starOrderBusy) return;
    var tr = btn && btn.closest ? btn.closest('tr') : null;
    if (!tr) return;
    var sib = dir < 0 ? tr.previousElementSibling : tr.nextElementSibling;
    if (!sib) { flash(dir < 0 ? '已在本页最前' : '已在本页最后'); return; }
    if (dir < 0) tr.parentNode.insertBefore(tr, sib);
    else tr.parentNode.insertBefore(sib, tr);
    var rows = tr.parentNode.querySelectorAll('tr[data-link-id]');
    var ids = [];
    for (var i = 0; i < rows.length; i++) ids.push(Number(rows[i].getAttribute('data-link-id')));
    starOrderBusy = true;
    api('/api/admin/links/featured/order', 'POST', { ids: ids }).then(function (r) {
      starOrderBusy = false;
      if (r.ok) flash('精选顺序已保存');
      else { flash(r.data.message || '排序保存失败', true); setTimeout(function () { location.reload(); }, 900); }
    }).catch(function () { starOrderBusy = false; location.reload(); });
  };

  // ---------- Featured channel: add links from any library ----------
  // Set when the dialog actually starred something, so closing it without
  // adding anything does not throw away the scroll position with a needless
  // reload — and when something was added, the reload drops the page
  // parameter: a new star lands on page 1 by StarredAt order, or at the
  // end of the manual order once one exists (review P3-1, F round).
  var featuredAdded = false;
  window.openFeaturedAdd = function () {
    var m = document.getElementById('featuredAddModal');
    if (!m) return;
    var box = document.getElementById('featuredAddResults');
    if (box) box.innerHTML = '<div class="sub-empty">输入关键词搜索全部发布库的链接</div>';
    var input = document.getElementById('featuredAddSearch');
    if (input) input.value = '';
    m.style.display = '';
    if (input) input.focus();
  };

  // Closing the add dialog reloads the list only if a link was starred from
  // it, so the new row is visible immediately instead of only after a
  // manual refresh.
  window.closeFeaturedAdd = function () {
    closeModal('featuredAddModal');
    if (!featuredAdded) return;
    featuredAdded = false;
    var u = null;
    try { u = new URL(location.href); } catch (e) { /* old browser: plain reload */ }
    if (u) {
      u.searchParams.delete('page');
      location.href = u.toString();
    } else location.reload();
  };

  // Status text for a candidate row, mirroring the list's status column:
  // a hidden or pending candidate will not reach the public featured tab,
  // and the admin should see that before starring it (logic S4).
  function featuredStatus(it) {
    if (it.submissionState === 1) return '待审核';
    if (it.isHidden) return '已隐藏';
    if (it.libraryId == null) return '无发布库';
    if (it.libraryVisible === false) return '库不可见';
    return '可见';
  }

  // Search responses can arrive out of order when the user types fast:
  // only the latest search may paint (review P3-4).
  var featSearchSeq = 0;
  window.searchFeaturedCandidates = function () {
    var box = document.getElementById('featuredAddResults');
    if (!box) return;
    var input = document.getElementById('featuredAddSearch');
    var q = input ? input.value.trim() : '';
    if (!q) {
      box.innerHTML = '<div class="sub-empty">输入关键词搜索全部发布库的链接</div>';
      if (input) input.focus();
      return;
    }
    var btn = document.querySelector('#featuredAddModal .search-btn');
    var seq = ++featSearchSeq;
    if (btn) btn.disabled = true;
    box.innerHTML = '<div class="sub-empty">正在搜索…</div>';
    api('/api/admin/links?q=' + encodeURIComponent(q) + '&pageSize=20', 'GET').then(function (r) {
      if (btn) btn.disabled = false;
      if (seq !== featSearchSeq) return;
      if (!r.ok) { box.innerHTML = '<div class="sub-empty">搜索失败，请重试</div>'; return; }
      var items = (r.data && r.data.items) || [];
      var total = (r.data && r.data.total) || 0;
      if (!items.length) { box.innerHTML = '<div class="sub-empty">没有匹配的链接</div>'; return; }
      var html = '';
      // The search is capped at 20 rows: say so when more matched, or the
      // 21st link looks un-addable with no explanation (logic S3).
      if (total > items.length) html += '<div class="sub-empty">共 ' + total + ' 条，仅显示前 ' + items.length + ' 条，细化关键词查看更多</div>';
      for (var i = 0; i < items.length; i++) {
        var it = items[i];
        var lib = it.libraryName ? ' · ' + esc(it.libraryName) : '';
        var st = featuredStatus(it);
        html += '<div style="display:flex;gap:12px;align-items:center;padding:10px 4px;border-bottom:1px solid #f1f5f9">' +
          '<div style="flex:1;min-width:0"><div style="font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap">' + esc(it.title) + '</div>' +
          '<div style="color:#64748b;font-size:12px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap">' + esc(it.url) + lib + '</div></div>' +
          '<span style="color:#64748b;font-size:12px;white-space:nowrap">' + esc(st) + '</span>';
        if (it.isStarred) html += '<button disabled title="已在精选频道">★ 已精选</button>';
        else html += '<button onclick="addFeatured(' + it.id + ',this)">☆ 加入精选</button>';
        html += '</div>';
      }
      box.innerHTML = html;
    }).catch(function () {
      if (btn) btn.disabled = false;
      if (seq !== featSearchSeq) return;
      box.innerHTML = '<div class="sub-empty">搜索失败，请重试</div>';
    });
  };

  window.addFeatured = function (id, btn) {
    if (!btn || btn.disabled) return;
    btn.disabled = true;
    api('/api/admin/links/' + id + '/star', 'POST', { starred: true }).then(function (r) {
      if (r.ok) {
        btn.textContent = '★ 已精选';
        btn.title = '已在精选频道';
        featuredAdded = true;
        flash('已加入精选');
      } else {
        btn.disabled = false;
        flash(r.data.message || '操作失败', true);
      }
    }).catch(function () { btn.disabled = false; flash('操作失败', true); });
  };

  // ---------- Featured channel: manage dialog (all starred, reorder/unstar) ----------
  var featuredManageItems = [], featuredManageChanged = false, featuredManageBusy = false;
  window.openFeaturedManage = function () {
    var m = document.getElementById('featuredManageModal');
    if (!m) return;
    var input = document.getElementById('featuredManageSearch');
    if (input) input.value = '';
    m.style.display = '';
    loadFeaturedManage();
    if (input) input.focus();
  };
  window.closeFeaturedManage = function () {
    closeModal('featuredManageModal');
    if (!featuredManageChanged) return;
    featuredManageChanged = false;
    location.reload(); // list + badges re-render from SSR truth
  };
  function loadFeaturedManage() {
    var box = document.getElementById('featuredManageList');
    if (box) box.innerHTML = '<div class="sub-empty">正在加载精选…</div>';
    api('/api/admin/links?featured=1&page=1&pageSize=1000', 'GET').then(function (r) {
      if (!r.ok) { if (box) box.innerHTML = '<div class="sub-empty">加载失败，请重试</div>'; return; }
      featuredManageItems = (r.data && r.data.items) || [];
      renderFeaturedManage();
    }).catch(function () {
      if (box) box.innerHTML = '<div class="sub-empty">加载失败，请重试</div>';
    });
  }
  window.renderFeaturedManage = function () {
    var box = document.getElementById('featuredManageList');
    if (!box) return;
    var q = ((document.getElementById('featuredManageSearch') || {}).value || '').trim().toLowerCase();
    var count = document.getElementById('featuredManageCount');
    if (count) count.textContent = '共 ' + featuredManageItems.length + ' 条';
    var hint = document.getElementById('featuredManageHint');
    if (hint) hint.textContent = q ? '搜索过滤中，排序已禁用；清除搜索后可调整顺序' : '上移/下移调整精选顺序，立即保存';
    var rows = featuredManageItems.map(function (it, idx) { return { it: it, idx: idx }; })
      .filter(function (x) {
        if (!q) return true;
        return [x.it.title, x.it.groupName, x.it.libraryName, x.it.url].join(' ').toLowerCase().indexOf(q) >= 0;
      });
    if (!rows.length) {
      box.innerHTML = '<div class="sub-empty">' + (q ? '没有匹配的精选链接' : '还没有精选链接') + '</div>';
      syncFeaturedManageBatch();
      return;
    }
    box.innerHTML = rows.map(function (x) {
      var it = x.it;
      var meta = [it.groupName, it.libraryName].filter(Boolean).join(' · ');
      return '<div class="feat-manage-row" data-id="' + it.id + '">' +
        '<input type="checkbox" class="feat-manage-check" value="' + it.id + '" onchange="syncFeaturedManageBatch()" aria-label="勾选 ' + esc(it.title) + '">' +
        '<div class="feat-manage-main"><div class="feat-manage-title"><span class="star-mark" title="精选">★</span>' + esc(it.title) + '</div>' +
        '<div class="feat-manage-meta">' + esc(meta || '—') + '</div></div>' +
        '<button onclick="moveFeaturedManage(' + x.idx + ',-1)"' + (q || x.idx === 0 ? ' disabled' : '') + ' title="上移">↑</button>' +
        '<button onclick="moveFeaturedManage(' + x.idx + ',1)"' + (q || x.idx === featuredManageItems.length - 1 ? ' disabled' : '') + ' title="下移">↓</button>' +
        '<button class="danger" onclick="unstarFeaturedManage(' + it.id + ')">取消精选</button></div>';
    }).join('');
    syncFeaturedManageBatch();
  };
  window.syncFeaturedManageBatch = function () {
    var n = document.querySelectorAll('.feat-manage-check:checked').length;
    var btn = document.getElementById('featuredManageBatchBtn');
    if (btn) { btn.disabled = n === 0; btn.textContent = n ? '批量取消精选（' + n + '）' : '批量取消精选'; }
  };
  window.moveFeaturedManage = function (idx, dir) {
    if (featuredManageBusy) return;
    var j = idx + dir;
    if (j < 0 || j >= featuredManageItems.length) return;
    var tmp = featuredManageItems[idx];
    featuredManageItems[idx] = featuredManageItems[j];
    featuredManageItems[j] = tmp;
    renderFeaturedManage();
    featuredManageBusy = true;
    api('/api/admin/links/featured/order', 'POST', { ids: featuredManageItems.map(function (it) { return it.id; }) })
      .then(function (r) {
        featuredManageBusy = false;
        if (r.ok) { featuredManageChanged = true; flash('精选顺序已保存'); }
        else { flash(r.data.message || '排序保存失败', true); loadFeaturedManage(); }
      }).catch(function () { featuredManageBusy = false; loadFeaturedManage(); });
  };
  window.unstarFeaturedManage = function (id) {
    api('/api/admin/links/' + id + '/star', 'POST', { starred: false }).then(function (r) {
      if (!r.ok) { flash(r.data.message || '操作失败', true); return; }
      featuredManageChanged = true;
      featuredManageItems = featuredManageItems.filter(function (it) { return it.id !== id; });
      renderFeaturedManage();
      flash('已取消精选');
    });
  };
  window.batchUnstarFeatured = function () {
    var ids = Array.prototype.map.call(document.querySelectorAll('.feat-manage-check:checked'),
      function (c) { return Number(c.value); });
    if (!ids.length) return;
    ask('批量取消精选', '将取消勾选的 ' + ids.length + ' 条链接的精选，链接本身保留。', 'delete', '', function () {
      api('/api/admin/links/batch/star', 'POST', { ids: ids, starred: false }).then(function (r) {
        if (!r.ok) { flash(r.data.message || '操作失败', true); return; }
        featuredManageChanged = true;
        var drop = {};
        ids.forEach(function (id) { drop[id] = true; });
        featuredManageItems = featuredManageItems.filter(function (it) { return !drop[it.id]; });
        renderFeaturedManage();
        flash('已取消 ' + ((r.data && r.data.affected) || ids.length) + ' 条精选');
      });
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
        if (r.ok) { showUndo(r.data.undo); reloadSoon('已删除'); } else flash(r.data.message || '删除失败', true);
      });
    });
  };
  window.enrichOne = function (id) {
    flash('AI 补料中…');
    api('/api/admin/ai/enrich/' + id, 'POST').then(function (r) {
      if (!r.ok) { flash(r.data.message || '补料失败', true); return; }
      // memoryPoint comes back only when the AI draft actually filled
      // the empty column (an existing human note is never overwritten);
      // backfill the open editor for this link so it shows immediately.
      var filled = '';
      if (r.data.memoryPoint) {
        filled = '，记忆点已填';
        var lfId = document.getElementById('lfId');
        var lfMemory = document.getElementById('lfMemoryPoint');
        if (lfId && lfMemory && Number(lfId.value || 0) === id && !lfMemory.value.trim()) {
          lfMemory.value = r.data.memoryPoint;
        }
      }
      reloadSoon('补料完成：' + ((r.data.tags || []).join('、') || '无标签') + filled);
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
  // Unified modal close rule (product requirement): Esc closes, the × /
  // Cancel button closes, clicking the blank backdrop does NOT close.
  // Esc closes only the top-most open modal, through that modal's own ×
  // button so special closers (featured add/manage reload, manage-
  // libraries, ask cancel callback, empty-cleanup busy guard) behave
  // exactly as a × click. All masks share one z-index, so DOM order is
  // paint order and the last visible mask is on top (askModal is last
  // in the template, linkModal sits after the submission batch modal).
  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape' || e.isComposing) return;
    // Inner popups eat the first Esc: the ops menu and multi-select
    // dropdowns have their own Escape handling; don't also close the
    // modal underneath them.
    if (document.querySelector('.ops-menu:not([hidden])')) return;
    var menus = document.querySelectorAll('.multi-menu.open');
    if (menus.length) {
      for (var i = 0; i < menus.length; i++) menus[i].classList.remove('open');
      return;
    }
    var masks = document.querySelectorAll('.modal-mask');
    for (var j = masks.length - 1; j >= 0; j--) {
      if (masks[j].style.display === 'none') continue;
      var x = masks[j].querySelector('.modal-x');
      if (x) x.click(); else closeModal(masks[j].id);
      return;
    }
    closeEnrichHelp();
    closeFilterPanel();
    closeCatLinkFilterPanel();
  });

  // ---------- Filter popover (publish toolbar) ----------
  function closeFilterPanel() {
    var panel = document.getElementById('filterPanel');
    var btn = document.getElementById('filterBtn');
    if (!panel || !btn) return;
    panel.classList.remove('open');
    btn.setAttribute('aria-expanded', 'false');
  }
  window.toggleFilterPanel = function (e) {
    if (e && e.stopPropagation) e.stopPropagation();
    var panel = document.getElementById('filterPanel');
    var btn = document.getElementById('filterBtn');
    if (!panel || !btn) return;
    var show = !panel.classList.contains('open');
    panel.classList.toggle('open', show);
    btn.setAttribute('aria-expanded', show ? 'true' : 'false');
  };
  // Show how many of the four filters are active on the button ("筛选 · 2");
  // computed once on load from the selects' current values (a change reloads the page).
  function updateFilterCount() {
    var panel = document.getElementById('filterPanel');
    var badge = document.getElementById('filterCount');
    if (!panel || !badge) return;
    var n = 0;
    var sels = panel.querySelectorAll('select');
    for (var i = 0; i < sels.length; i++) { if (sels[i].value) n++; }
    badge.textContent = n ? ' · ' + n : '';
    badge.hidden = !n;
  }
  document.addEventListener('click', function (e) {
    var wrap = document.querySelector('.filter-wrap');
    if (wrap && !wrap.contains(e.target)) closeFilterPanel();
  });
  updateFilterCount();

  // ---------- Batch AI enrichment ----------
  function pollEnrich() {
    var bar = document.getElementById('enrichProgress');
    var startBtn = document.getElementById('enrichStart');
    var cancelBtn = document.getElementById('enrichCancel');
    pollJobStatus('/api/admin/ai/enrich/batch/status', 1200, function (s) {
      if (bar) {
        bar.style.display = '';
        bar.textContent = (s.selected ? '已选 ' + s.selected + ' · ' : '') +
          s.processed + '/' + s.total + '  ✓' + s.succeeded + '  ✗' + s.failed + '  ⊘' + s.skipped +
          (s.message ? '  ' + s.message : '') +
          ((s.selected && s.total < s.selected) ? '（差额 ' + (s.selected - s.total) + ' 条未处理：待审核/已删除/全站隐藏库，或「仅缺失」模式下已有摘要与标签）' : '');
      }
      if (cancelBtn) cancelBtn.style.display = s.running ? '' : 'none';
      if (startBtn) startBtn.disabled = !!s.running;
      if (!s.running && s.processed > 0) setTimeout(function () { location.reload(); }, 900);
      return !!s.running;
    }, function () { if (startBtn) startBtn.disabled = false; });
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
    api('/api/admin/ai/enrich/batch/status', 'GET').then(function (r) {
      if (r.ok && r.data.running) pollEnrich();
    }).catch(function () {});
  }

  // ---------- Generic confirmation modal ----------
  var askHandler = null;
  var askCancelHandler = null;
  function ask(title, message, kind, value, onConfirm, onCancel) {
    document.getElementById('askTitle').textContent = title;
    document.getElementById('askMessage').textContent = message;
    document.getElementById('askRenameBox').style.display = kind === 'rename' ? '' : 'none';
    var srcBox = document.getElementById('askSourceBox');
    if (srcBox) srcBox.style.display = 'none';
    var input = document.getElementById('askValue');
    input.value = value || '';
    var btn = document.getElementById('askConfirm');
    btn.className = kind === 'delete' ? 'danger-solid' : 'primary';
    btn.textContent = '确认';
    askHandler = onConfirm;
    // L2 (global logic 2026-12-10): callers that must act on a dismissal
    // (e.g. a replace prompt whose promise has to resolve either way) pass
    // onCancel; it runs when the modal is closed via × / 取消, not via 确认.
    askCancelHandler = onCancel || null;
    document.getElementById('askModal').style.display = 'flex';
    if (kind === 'rename') setTimeout(function () { input.focus(); input.select(); }, 30);
  }
  window.ask = ask;
  // 检测提交专用确认框：与 ask 共用一个 modal，但多一个检测来源下拉
  // （服务器 / 本地浏览器，默认服务器）。确认时把选中的来源传给 onConfirm。
  // fixedSource (e.g. 'server' for the grey-link re-check, whose verdicts
  // only a server probe can overturn) hides the source picker and pins it.
  window.askCheckRun = function (title, message, onConfirm, fixedSource) {
    document.getElementById('askTitle').textContent = title;
    document.getElementById('askMessage').textContent = message;
    document.getElementById('askRenameBox').style.display = 'none';
    var srcBox = document.getElementById('askSourceBox');
    if (srcBox) srcBox.style.display = fixedSource ? 'none' : '';
    // https 管理端下浏览器源对 http:// 目标会被混合内容拦截而系统性判
    // 不通（审查 A P2-3 / B P3-9）：只在 https 时显示这句提示，不改探测逻辑。
    var httpsHint = document.getElementById('askSourceHttpsHint');
    if (httpsHint) httpsHint.style.display = location.protocol === 'https:' && !fixedSource ? '' : 'none';
    var sel = document.getElementById('askSource');
    if (sel) sel.value = fixedSource || 'server';
    var btn = document.getElementById('askConfirm');
    btn.className = 'primary';
    btn.textContent = '确认';
    askHandler = function () { onConfirm(fixedSource || (sel ? sel.value : 'server')); };
    askCancelHandler = null;
    document.getElementById('askModal').style.display = 'flex';
  };
  var askConfirmBtn = document.getElementById('askConfirm');
  if (askConfirmBtn) askConfirmBtn.addEventListener('click', function () {
    var fn = askHandler; askHandler = null; askCancelHandler = null;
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
    document.getElementById('libDelWarn').textContent = '将删除发布库「' + name + '」及其下 ' + count + ' 条链接（软删除，界面上不可恢复）；其中待审核投稿将被直接拒绝，不再进入审核队列。';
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
      if (r.ok) {
        closeModal('libDelModal');
        var note = '已删除，连带软删除 ' + (r.data.deletedLinks || 0) + ' 条链接';
        if (r.data.rejectedPending) note += '，其中待审核投稿拒绝 ' + r.data.rejectedPending + ' 条';
        reloadSoon(note, 900);
      }
      else show('libDelMsg', r.data.message || '删除失败');
    });
  };
  window.toggleChannel = function (id, isWeb) {
    api('/api/admin/libraries', 'GET')
      .then(function (r) {
        if (!r.ok) { flash(r.data.message || '加载失败', true); return; }
        var list = Array.isArray(r.data) ? r.data : [];
        var lib = list.filter(function (x) { return String(x.id) === String(id); })[0];
        if (!lib) { flash('发布库不存在', true); return; }
        api('/api/admin/libraries/' + id, 'PUT', {
          name: lib.name,
          description: lib.description || '',
          visibleOnWeb: isWeb ? !lib.visibleOnWeb : lib.visibleOnWeb,
          visibleOnClient: isWeb ? lib.visibleOnClient : !lib.visibleOnClient
        }).then(function (r) {
          if (r.ok) flash('已切换'); else flash(r.data.message || '切换失败', true);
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
      el.disabled = false;
      if (r.ok) {
        // In place, no reload (the dialog stays put): the endpoint only
        // touches site-visible libraries, so mirror that on the rows.
        var rows = document.querySelectorAll('#libOrderList .lib-order-item');
        for (var i = 0; i < rows.length; i++) {
          if (rows[i].getAttribute('data-site-hidden') === 'true') continue;
          rows[i].setAttribute(isWeb ? 'data-web' : 'data-client', String(want));
          var pill = rows[i].querySelector('.ch-pill[data-ch="' + (isWeb ? 'web' : 'client') + '"]');
          if (pill) pill.className = 'ch-pill ' + (want ? 'on' : 'off');
        }
        syncLibManageSummary();
        flash((r.data && r.data.message) || '已更新全部可见发布库');
      } else { flash((r.data && r.data.message) || '切换失败', true); }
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
      visibleOnClient: row.getAttribute('data-client') === 'true',
      isSiteHidden: row.getAttribute('data-site-hidden') === 'true'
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
        syncLibManageSummary();
      } else {
        flash((r.data && r.data.message) || '切换失败', true);
      }
    }).catch(function () { btn.disabled = false; flash('网络异常，请重试', true); });
  };

  // Recompute the dialog's own summary bits (hidden-count hint and the
  // 全部发布库 aggregate channel pills) from the rows, after any in-place
  // toggle. Aggregate state mirrors channelState() in webadmin.go and only
  // counts site-visible libraries.
  function syncLibManageSummary() {
    var rows = document.querySelectorAll('#libOrderList .lib-order-item');
    var hiddenLibs = 0, hiddenLinks = 0, visible = 0, webOn = 0, clientOn = 0;
    for (var i = 0; i < rows.length; i++) {
      if (rows[i].getAttribute('data-site-hidden') === 'true') {
        hiddenLibs++;
        hiddenLinks += Number(rows[i].getAttribute('data-count') || 0);
      } else {
        visible++;
        if (rows[i].getAttribute('data-web') === 'true') webOn++;
        if (rows[i].getAttribute('data-client') === 'true') clientOn++;
      }
    }
    var hint = document.getElementById('libSiteHiddenHint');
    if (hint) {
      hint.style.display = hiddenLibs ? '' : 'none';
      hint.textContent = '当前全站隐藏 ' + hiddenLibs + ' 个发布库、' + hiddenLinks + ' 条链接（不计入看板统计）。';
    }
    var pills = document.querySelectorAll('.lib-manage-all .ch-pill');
    var states = [
      !visible || webOn === 0 ? 'off' : (webOn === visible ? 'on' : 'mixed'),
      !visible || clientOn === 0 ? 'off' : (clientOn === visible ? 'on' : 'mixed')
    ];
    for (var j = 0; j < pills.length && j < 2; j++) {
      pills[j].className = 'ch-pill ' + states[j];
      pills[j].setAttribute('data-state', states[j]);
      pills[j].disabled = !visible;
    }
  }

  // Refresh the list page behind the dialog (sidebar cards/counts, link
  // table, toolbar) without a page reload: fetch the same SSR page and swap
  // only the list region (.publish-layout on publish/categories, the
  // .links-column panel on featured), so the open dialog's DOM is never
  // touched and there is no white flash. Scroll positions are preserved
  // and the few element-bound listeners inside the swapped region are
  // rebound. The sidebar 前端管理 badge is synced from the fetched page
  // too (in-place review decisions change the pending count).
  function refreshPublishBackground(url) {
    var sel = document.querySelector('.publish-layout') ? '.publish-layout' : '.links-column';
    var cur = document.querySelector(sel);
    if (!cur) return Promise.resolve(false);
    return fetch(url, {
      credentials: 'same-origin',
      headers: { 'Authorization': 'Bearer ' + token() }
    }).then(function (r) {
      if (!r.ok) throw new Error('HTTP ' + r.status);
      return r.text();
    }).then(function (html) {
      var doc = new DOMParser().parseFromString(html, 'text/html');
      var next = doc.querySelector(sel);
      if (!next) return false;
      var winY = window.scrollY;
      var scrolls = {};
      ['.lib-list', '.table-wrap', '.table-scroll'].forEach(function (s) {
        var el = cur.querySelector(s);
        if (el) scrolls[s] = [el.scrollTop, el.scrollLeft];
      });
      cur.replaceWith(document.importNode(next, true));
      var fresh = document.querySelector(sel);
      var navOld = document.getElementById('frontNavCount');
      var navNew = doc.getElementById('frontNavCount');
      if (navOld && navNew) {
        navOld.textContent = navNew.textContent;
        navOld.title = navNew.title;
        navOld.style.display = navNew.style.display;
      } else if (navOld && !navNew) {
        navOld.style.display = 'none';
      }
      Object.keys(scrolls).forEach(function (sel) {
        var el = fresh && fresh.querySelector(sel);
        if (el) { el.scrollTop = scrolls[sel][0]; el.scrollLeft = scrolls[sel][1]; }
      });
      window.scrollTo(window.scrollX, winY);
      bindCheckAll();
      bindLibListDrag();
      bindColResizer();
      refreshSel();
      try { history.replaceState(null, '', url); } catch (e) { }
      return true;
    }).catch(function () { return false; });
  }

  window.libManageSiteToggle = function (btn) {
    var row = libRow(btn);
    if (!row) return;
    var payload = libRowPayload(row);
    payload.isSiteHidden = !payload.isSiteHidden;
    if (!payload.name) { flash('发布库名称缺失，请刷新后重试', true); return; }
    btn.disabled = true;
    api('/api/admin/libraries/' + row.getAttribute('data-id'), 'PUT', payload).then(function (r) {
      if (!r.ok) {
        btn.disabled = false;
        flash((r.data && r.data.message) || '切换失败', true);
        return;
      }
      // Update the row in place and keep the dialog open; the page behind
      // it is synced without a reload (no flash, no reopen).
      row.setAttribute('data-site-hidden', String(payload.isSiteHidden));
      row.classList.toggle('site-hidden', payload.isSiteHidden);
      btn.className = 'ch-pill site-pill ' + (payload.isSiteHidden ? 'off' : 'on');
      btn.textContent = payload.isSiteHidden ? '已隐藏' : '全站显示';
      syncLibManageSummary();
      var u = new URL(location.href);
      if (payload.isSiteHidden && u.searchParams.get('lib') === row.getAttribute('data-id')) {
        u.searchParams.delete('lib');
        u.searchParams.delete('page');
      }
      refreshPublishBackground(u.toString()).then(function (ok) {
        btn.disabled = false;
        flash(payload.isSiteHidden ? '已全站隐藏「' + payload.name + '」' : '已全站显示「' + payload.name + '」');
        if (!ok) flash('已切换，背景列表未能同步，关闭弹窗后刷新页面查看', true);
      });
    }).catch(function () { btn.disabled = false; flash('网络异常，请重试', true); });
  };

  // ---------- Library ordering ----------
  // Drag by the grip on the card's left: saved on drop, reloaded to restore on failure
  function bindLibListDrag() {
    var list = document.querySelector('.lib-list');
    if (!list || list.dataset.bound) return;
    list.dataset.bound = '1';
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
  }
  bindLibListDrag();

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
  // opts.hash (multi-value fields: tags/group/platform): pasted text splits on
  // newlines and '#', and typing '#' commits the current entry like Enter. Only
  // fresh input is split this way — set() and chip editing keep existing values
  // verbatim, so a stored value containing '#' survives. opts.label names the
  // field in the interior-space reminder.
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
    var hash = !!opts.hash;
    var fieldLabel = opts.label || '标签';
    var input = root.querySelector('.multi-input');
    var menu = root.querySelector('.multi-menu');
    var chips = root.querySelector('.multi-chips');
    var ph = input ? input.placeholder : '';
    // Narrow cells (draft rows) override the "click to change" hint with a short
    // symbol, otherwise the text is clipped to an unreadable two characters.
    var filledHint = root.getAttribute('data-hint') || (max === 1 ? '点击更换' : '继续添加…');
    var values = [];
    // Multi-value fields: a value whose interior contains a space (e.g. "阿里 云CDT") is
    // kept exactly as entered — never split on spaces or rewritten — but the chip
    // is highlighted and named in a hint under the box so it is not missed.
    var spaceHint = null;
    if (hash) {
      spaceHint = document.createElement('div');
      spaceHint.className = 'multi-space-hint';
      spaceHint.style.display = 'none';
      root.appendChild(spaceHint);
    }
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
    // Fresh typed/pasted input only: tags additionally split on '#'/'＃', so
    // "开源 #工具#效率", "#开源 #工具", "#阿里云CDT#运维面板#Docker" (no spaces
    // needed, '#' itself never lands in a name) and one-tag-per-line pastes all
    // land as chips. A pasted "标签：" / "分组：" / "Tags:" label prefix is dropped.
    function splitInput(s) {
      if (!hash) return splitList(s);
      return String(s || '')
        .replace(/(^|[\n\r])\s*(?:标签|分组|平台|tags?|groups?|platforms?)\s*[:：]\s*/gi, '$1')
        .split(/[,;，；\n\r#＃]/).map(clean).filter(Boolean);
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
        c.className = 'multi-chip' + (i === editing ? ' editing' : '') + (i === armed ? ' armed' : '') +
          (hash && /\s/.test(v) ? ' has-space' : '');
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
        c.title = (hash && /\s/.test(v)) ? '该' + fieldLabel + '内部含空格（未做修改），点击编辑，× 删除' : '点击编辑，× 删除';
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
      if (spaceHint) {
        var spaced = values.filter(function (v) { return /\s/.test(v); });
        spaceHint.textContent = spaced.length
          ? '提醒：' + fieldLabel + '「' + spaced.join('」、「') + '」内部含空格，未做修改，可点击该' + fieldLabel + '编辑。' : '';
        spaceHint.style.display = spaced.length ? '' : 'none';
      }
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
      if (hash) kw = kw.replace(/[#＃]/g, '').trim();
      var all = options();
      var matched = all.filter(function (v) { return !kw || v.toLowerCase().indexOf(kw) >= 0; });
      // Picked values stay listed (ticked): an existing entry can be clicked again to
      // un-pick it, instead of having to delete and retype the whole thing.
      var picked = matched.filter(function (v) { return values.indexOf(v) >= 0; });
      var fresh = matched.filter(function (v) { return values.indexOf(v) < 0; });
      var typedParts = splitInput(input.value || '');
      var typed = typedParts.join('、');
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
    function addParts(parts) {
      var next = values.slice();
      (parts || []).forEach(function (p) { if (p && next.indexOf(p) < 0) next.push(p); });
      if (next.length !== values.length) commit(next);
      else if (menu.classList.contains('open')) renderMenu();
    }
    function addTyped() {
      var parts = splitInput(input.value);
      if (!parts.length) return;
      input.value = '';
      addParts(parts);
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
    input.addEventListener('input', function (e) {
      if (armed >= 0) { armed = -1; renderChips(); }
      // '#' that slipped past keydown (some IMEs / autofill): everything before the
      // last separator is finished entries, the tail stays as the in-progress one.
      if (hash && !isComposing(e) && /[#＃]/.test(input.value)) {
        var segs = input.value.split(/[#＃]/);
        input.value = segs.pop();
        addParts(splitInput(segs.join('#')));
      }
      renderMenu();
    });
    // Pasting a tag list (one per line, or '#'-separated) lands as chips in one go,
    // merged with whatever was already typed around the caret.
    input.addEventListener('paste', function (e) {
      if (!hash) return;
      var text = '';
      try { text = (e.clipboardData || window.clipboardData).getData('text'); } catch (err) {}
      if (!text || !/[\n\r#＃]/.test(text)) return;   // plain single tag: normal paste
      e.preventDefault();
      var start = input.selectionStart == null ? input.value.length : input.selectionStart;
      var end = input.selectionEnd == null ? start : input.selectionEnd;
      var full = input.value.slice(0, start) + text + input.value.slice(end);
      input.value = '';
      addParts(splitInput(full));
      input.focus();
      renderMenu();
    });
    input.addEventListener('keydown', function (e) {
      if (isComposing(e)) return;   // never eat the Enter that accepts an IME candidate
      if (e.key === 'Enter') { e.preventDefault(); addTyped(); }
      else if (hash && (e.key === '#' || e.key === '＃')) {
        // '#' confirms the current tag and starts the next; a leading '#' (hashtag
        // style) is just swallowed. Commas keep their old meaning (split on Enter).
        e.preventDefault();
        if (clean(input.value)) addTyped(); else input.value = '';
      }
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
    group: createMulti(document.getElementById('msGroup'), 'cat-group-list', document.getElementById('lfGroup'), { hash: true, label: '分组' }),
    platform: createMulti(document.getElementById('msPlatform'), 'cat-platform-list', document.getElementById('lfPlatform'), { hash: true, label: '平台' }),
    tags: createMulti(document.getElementById('msTags'), 'cat-tag-list', document.getElementById('lfTags'), { hash: true, label: '标签' })
  };

  // Multi-selects in draft rows: each row's .multi[data-list] pairs with its in-row hidden input
  function initRowMultis(row) {
    var list = row.querySelectorAll('.multi[data-list]');
    for (var i = 0; i < list.length; i++) {
      var m = list[i];
      var hidden = m.querySelector('input[type=hidden]');
      var max = Number(m.getAttribute('data-max') || 0);
      var labels = { 'cat-tag-list': '标签', 'cat-group-list': '分组', 'cat-platform-list': '平台' };
      var api = createMulti(m, m.getAttribute('data-list'), hidden,
        { max: max, hash: max !== 1, label: labels[m.getAttribute('data-list')] });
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
    function ta(cls, ph, title, val, attrs) {
      return '<textarea class="' + cls + ' d-auto" rows="1" placeholder="' + ph + '" title="' + title + '"' +
        (attrs || '') + ' autocomplete="off" spellcheck="false">' + esc(val || '') + '</textarea>';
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
      (opt.reason ? '<div class="draft-reason">' + esc(opt.reason) + '</div>' : '') +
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
      // Memory point (E round): admin-only note, its own full-width row
      // so the draft columns above keep their widths. Shared by 新建链接
      // and the recognition-task preview (AI draft lands in opt).
      '<div class="draft-memory"><span class="draft-spacer"></span>' +
        '<span class="draft-net-label">记忆点</span>' +
        ta('d-memory', '仅管理员可见的一句话记忆提示/内部备注，可留空（≤500 字）', '记忆点/内部备注（仅管理员可见，前台不显示）', opt.memoryPoint, ' maxlength="500"') + '</div>' +
      '<div class="draft-netdisk" style="display:none"><span class="draft-spacer"></span>' +
        '<span class="draft-net-label">网盘提取码</span><input class="d-extract" name="draft-extract" placeholder="提取码" title="提取码（导入模板第 6 列）" value="' + esc(opt.extractCode || '') + '"' + AF + '>' +
        '<span class="draft-net-label">网盘过期时间</span><input class="d-expire" name="draft-expire" placeholder="2026-12-31" title="网盘过期时间（导入模板第 7 列）" value="' + esc(opt.expireAt || '') + '"' + AF + '></div>' +
    '</div>';
  }
  function esc(s) { return String(s == null ? '' : s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#39;'); }
  // escJs is for values interpolated into a single-quoted JS string inside an
  // onclick="fn('…')" attribute. esc() alone is NOT enough there: the browser
  // decodes &#39; back to ' before the handler is parsed as JS, so a value
  // like a');alert(1);// would break out. Backslash-escape for JS first,
  // then HTML-escape for the attribute (leaving ' alone so \' survives).
  function escJs(s) {
    return String(s == null ? '' : s)
      .replace(/\\/g, '\\\\').replace(/'/g, "\\'")
      .replace(/\r/g, '\\r').replace(/\n/g, '\\n')
      .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
  }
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
      summary: v('.d-summary'), memoryPoint: v('.d-memory')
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
    subEditId = 0;
    lfManualOkInitial = null;
    document.getElementById('lfSaveApprove').style.display = 'none';
    document.getElementById('lfSave').className = 'primary';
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
    hideLinkCheckHistory();
    document.getElementById('linkModal').style.display = 'flex';
  };

  // copyText(text, onDone): clipboard API with a textarea fallback for older
  // browsers / non-secure contexts, where navigator.clipboard is absent.
  // onDone runs after a successful copy either way.
  function copyText(text, onDone) {
    function fallback() {
      var ta = document.createElement('textarea');
      ta.value = text; ta.style.position = 'fixed'; ta.style.opacity = '0';
      document.body.appendChild(ta); ta.select();
      try { document.execCommand('copy'); } catch (e) {}
      document.body.removeChild(ta);
    }
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(onDone, function () { fallback(); onDone(); });
    } else { fallback(); onDone(); }
  }

  // URL cell: click copies the link instead of navigating (the name already jumps).
  window.copyLink = function (btn) {
    var url = btn && btn.getAttribute('data-url');
    if (!url) return;
    function done() {
      if (window.flash) window.flash('已复制链接');
      if (btn) {
        btn.classList.add('copied');
        setTimeout(function () { btn.classList.remove('copied'); }, 1200);
      }
    }
    copyText(url, done);
  };

  // openLinkEdit(id, subEdit): with subEdit the editor is editing a pending
  // submission from the review dialog — the footer gains 保存并通过 and
  // saving goes through saveSubEdit instead of the page-reloading saveLink.
  window.openLinkEdit = function (id, subEdit) {
    api('/api/admin/links?page=1&pageSize=1&id=' + id, 'GET')
      .then(function (r) {
        // P2-1: only clear the review-edit target when this load is still
        // the latest one — a stale request failing after a newer edit
        // opened must not detach the editor now on screen.
        if (!r.ok) { if (subEditId === id) subEditId = 0; flash(r.data.message || '加载失败', true); return; }
        var paged = r.data;
        var l = (paged.items || [])[0];
        if (!l) { if (subEditId === id) subEditId = 0; flash('链接不存在', true); return; }
        // 投稿审核编辑：已有 AI 识别结果时预填到表单（原填优先、空缺
        // 用 AI 补，见 subEditPrefill），在 AI 基础上改而不是从原文案
        // 重填。普通编辑不走这里。
        if (subEdit) l = subEditPrefill(l);
        // P2-1: the save target follows the form actually loaded, not the
        // last edit button clicked. Rapidly clicking 编辑 on two entries
        // can return the loads out of order; without this, A's values
        // would be PUT into B. A plain edit also clears any stale
        // review-edit target here.
        subEditId = subEdit ? l.id : 0;
        if (typeof resetTaskPreviewState === 'function') resetTaskPreviewState();
        document.getElementById('linkModalTitle').textContent = subEdit ? '编辑投稿链接' : '编辑链接';
        document.getElementById('lfSaveApprove').style.display = subEdit ? '' : 'none';
        document.getElementById('lfSave').className = subEdit ? '' : 'primary';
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
        document.getElementById('lfMemoryPoint').value = l.memoryPoint || '';
        // 人工可用开关按 manualOkAt 回填，普通编辑与投稿审核编辑都
        // 展示（待审核行也可预先背书，通过后保留）。记下回填值：
        // linkFormPayload 只在开关相对回填值真的被拨动时才带
        // manualOk，未拨动省略字段——否则保存时恒带 manualOk=true，
        // 改 URL 自动清标记会被这个回声值绕过、旧背书跟到新地址。
        lfManualOkInitial = !!l.manualOkAt;
        document.getElementById('lfManualOk').checked = lfManualOkInitial;
        document.getElementById('lfManualOkRow').style.display = '';
        document.getElementById('lfSubLinks').value = (l.subLinks || []).map(function (s) { return s.url; }).join('\n');
        document.getElementById('lfMsg').style.display = 'none';
        toggleNetdiskRow();
        document.getElementById('linkModal').style.display = 'flex';
        loadLinkCheckHistory(l.id);
      })
      .catch(function () { if (subEditId === id) subEditId = 0; flash('加载链接失败，请重试', true); });
  };

  function splitTags(s) { return (s || '').split(/[,;，；]/).map(function (x) { return x.trim(); }).filter(Boolean); }
  // Sub links: newline / comma / semicolon all count as separators, converted into the backend's [{url,title}] format
  function splitSubLinks(s) {
    return (s || '').split(/[\n\r,;，；]+/).map(function (x) { return x.trim(); }).filter(Boolean)
      .map(function (u) { return { url: u, title: null }; });
  }
  // Phase 3 replace prompt: creating a link whose URL already exists as an
  // auto-hidden failed row comes back 409 auto_hidden_exists. Ask once
  // whether to replace that row with the new content; a confirmed resend
  // carries replaceId (the row the prompt named). A declined prompt keeps
  // the old row untouched.
  function postLinkWithReplace(item) {
    return api('/api/admin/links', 'POST', item).then(function (r) {
      if (r.ok || r.status !== 409 || !r.data || r.data.code !== 'auto_hidden_exists' || !r.data.existingId) return r;
      // L2 (global logic 2026-12-10): the replace prompt uses the custom
      // ask() modal like every other confirmation. The promise resolves
      // either way — confirm retries with replaceId, dismiss returns the
      // same "已取消" result the old confirm() path produced.
      return new Promise(function (resolve) {
        ask('替换自动隐藏链接', (r.data.message || '该链接已被自动隐藏') + '\n\n确定用新内容替换它吗？旧链接的检测记录将被清空，链接恢复可见。', 'confirm', '', function () {
          var retry = {};
          for (var k in item) retry[k] = item[k];
          // A blank memory point in the create form means "not
          // provided", not "clear it": omit the field on replace so
          // the old row's personal note survives (backend nil =
          // preserve; clearing is done from the edit form).
          if (!String(retry.memoryPoint || '').trim()) delete retry.memoryPoint;
          retry.replaceId = r.data.existingId;
          api('/api/admin/links', 'POST', retry).then(resolve);
        }, function () {
          resolve({ ok: false, status: 409, data: { code: 'auto_hidden_exists', message: '已取消，未替换原链接' } });
        });
      });
    });
  }

  // linkFormPayload reads the single-link editor form into the PUT/POST
  // body. Shared by saveLink and the submission-review edit (saveSubEdit)
  // so both save exactly the same fields with the same empty fallbacks.
  function linkFormPayload() {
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
      memoryPoint: (document.getElementById('lfMemoryPoint').value || '').trim(),
      subLinks: splitSubLinks(document.getElementById('lfSubLinks').value),
      tags: splitTags(document.getElementById('lfTags').value)
    };
    // 人工可用开关仅在用户实际拨动（相对打开表单时的回填值有
    // 变化）时才随保存带上；未拨动省略字段，后端 *bool 为 nil
    // 即不改动标记，改 URL 时后端自动清除标记的语义才在 UI
    // 路径生效。拨动后又拨回原值同样省略（净变化为零）。
    // lfManualOkInitial 为 null 是新建/未回填状态，不带字段。
    var mokRow = document.getElementById('lfManualOkRow');
    if (mokRow && mokRow.style.display !== 'none' && lfManualOkInitial !== null) {
      var mokChecked = !!document.getElementById('lfManualOk').checked;
      if (mokChecked !== lfManualOkInitial) payload.manualOk = mokChecked;
    }
    return payload;
  }

  window.saveLink = function () {
    // A submission-review edit saves in place (no page reload, the review
    // dialog stays open behind the editor).
    if (subEditId > 0) { saveSubEdit(false); return; }
    // Commit any chip whose inline editor is still open, so a partially edited entry is
    // saved as edited instead of silently falling back to the previous value.
    flushMultis(document.getElementById('linkModal'));
    var id = Number(document.getElementById('lfId').value || 0);
    var draftsMode = document.getElementById('linkFormDrafts').style.display !== 'none';
    var lib = Number(new URL(location.href).searchParams.get('lib') || 0);
    var payload = linkFormPayload();
    if (id > 0 || !draftsMode) {
      if (!payload.url) { show('lfMsg', 'URL 不能为空'); return; }
      // Only creation assigns a library; if editing sent lib=0, the backend would fall back to the first library
      // in the "All" view, silently relocating the link with a single save.
      if (id === 0) payload.libraryId = lib;
      var p = id > 0 ? api('/api/admin/links/' + id, 'PUT', payload) : postLinkWithReplace(payload);
      p.then(function (r) {
        if (r.ok) {
          closeModal('linkModal');
          // G2: exact/variant duplicate hint rides in message; keep
          // it on screen a little longer than a plain save flash.
          if (r.data && r.data.suspectedDuplicateCount) reloadSoon(r.data.message || '已保存', 3600);
          else reloadSoon('已保存');
        }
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
        summary: rv('.d-summary'), memoryPoint: rv('.d-memory'),
        subLinks: splitSubLinks(rv('.d-sub')),
        tags: splitTags(rv('.d-tags'))
      });
    }
    if (!list.length) { show('lfMsg', '请至少填写一条链接'); return; }
    var btn = document.querySelector('#linkModal .modal-foot .primary');
    btn.disabled = true; btn.textContent = '保存中…';
    var chain = Promise.resolve();
    list.forEach(function (item) {
      chain = chain.then(function () {
        // Batch drafts go through the same replace prompt: a 409 asks
        // once per item, and a declined prompt counts the item as failed
        // (the old auto-hidden row stays untouched).
        return postLinkWithReplace(item).then(function (r) {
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


  // ---------- Import dry-run （预演） ----------
  // Every import entry first asks the server for a dry-run diff
  // (?dryRun=1 / dryRun:true), zero writes. The admin confirms, then
  // the same request runs for real; cancelling writes nothing.
  // Count semantics: 将新增 + 重复跳过 + 失败/跳过行 accounts for the
  // total. replaceableCount is a subset of skipped (可替换自动隐藏，
  // confirmed separately after the import) and
  // suspectedDuplicateCount a subset of imported, so both render as
  // subordinate 其中 lines below the main numbers — never as
  // parallel cells that would add up past the total. dryReportText
  // (the confirm-dialog form) uses the same wording.
  var pendingImportRun = null;
  function dryReportHTML(d) {
    var cells = [
      ['将新增', d.imported || 0, 'ok'],
      ['重复跳过', d.skipped || 0, ''],
      ['失败/跳过行', (d.failed || 0) + (d.skippedNonHTTP || 0) + (d.skippedInvalid || 0), (d.failed ? 'err' : '')]
    ];
    if (d.librariesCreated) cells.push(['将新建发布库', d.librariesCreated, '']);
    var html = '<div class="dry-report"><div class="dry-title">导入预演报告（尚未写入）' +
      (d.total ? '<span>共 ' + d.total + ' 条</span>' : '') + '</div><div class="dry-nums">' +
      cells.map(function (c) {
        return '<div class="dry-num ' + c[2] + '"><b>' + c[1] + '</b><span>' + c[0] + '</span></div>';
      }).join('') + '</div>';
    var subs = [];
    if (d.replaceableCount) subs.push('其中可替换自动隐藏 ' + d.replaceableCount + ' 条（导入后另行确认）');
    if (d.suspectedDuplicateCount) subs.push('疑似变体 ' + d.suspectedDuplicateCount + ' 条（包含在将新增中）');
    if (subs.length) html += '<div class="dry-fails">' + subs.join('；') + '</div>';
    var fails = d.failures || [];
    if (fails.length) {
      html += '<div class="dry-fails">' + fails.slice(0, 20).map(function (f) {
        return '<div>' + (f.row ? '第' + f.row + '行 ' : '') + esc(f.title || f.url || '') + '：' + esc(f.reason || '') + '</div>';
      }).join('') + '</div>';
    }
    html += '<div class="btn-row"><button class="primary" onclick="confirmPendingImport()">确认导入</button>' +
      '<button type="button" onclick="cancelPendingImport()">取消</button></div></div>';
    return html;
  }
  function showDryReport(boxId, d, run) {
    var box = document.getElementById(boxId);
    if (!box) { run(); return; }
    pendingImportRun = run;
    box.innerHTML = dryReportHTML(d);
    box.style.display = '';
    box.scrollIntoView({ block: 'nearest' });
  }
  window.confirmPendingImport = function () {
    var run = pendingImportRun;
    pendingImportRun = null;
    ['importDryReport', 'pkgDryReport'].forEach(function (id) {
      var b = document.getElementById(id); if (b) b.style.display = 'none';
    });
    if (run) run();
  };
  window.cancelPendingImport = function () {
    pendingImportRun = null;
    ['importDryReport', 'pkgDryReport'].forEach(function (id) {
      var b = document.getElementById(id); if (b) b.style.display = 'none';
    });
    importMsg('已取消预演，未写入任何数据');
  };
  function dryReportText(d) {
    // Same main/subordinate split as dryReportHTML: replaceable is
    // part of skipped, suspected part of imported.
    var t = '将新增 ' + (d.imported || 0) + ' 条，重复跳过 ' + (d.skipped || 0) +
      ' 条，失败 ' + (d.failed || 0) + ' 条。';
    var subs = [];
    if (d.replaceableCount) subs.push('其中可替换自动隐藏 ' + d.replaceableCount + ' 条（导入后另行确认）');
    if (d.suspectedDuplicateCount) subs.push('疑似变体 ' + d.suspectedDuplicateCount + ' 条（包含在将新增中）');
    if (subs.length) t += '\n' + subs.join('；') + '。';
    var fails = (d.failures || []).slice(0, 5);
    if (fails.length) t += '\n' + fails.map(function (f) { return '· ' + (f.title || f.url || '') + '：' + (f.reason || ''); }).join('\n');
    return t + '\n\n确认导入吗？取消则不写入任何数据。';
  }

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
    var tb = document.getElementById('tabBookmark');
    if (tb) tb.style.display = tab === 'bookmark' ? '' : 'none';
    var to = document.getElementById('tabOpml');
    if (to) to.style.display = tab === 'opml' ? '' : 'none';
  };
  // G2 suspected-duplicate note for import reports (hint only: the
  // rows were imported as usual).
  function suspectedNoteText(d) {
    var n = (d && d.suspectedDuplicateCount) || 0;
    if (!n) return '';
    var first = (d.suspectedDuplicates || [])[0];
    var s = '；疑似重复 ' + n + ' 条（URL 变体，已照常导入）';
    if (first) s += '，如「' + (first.title || first.url || '') + '」与已有「' + (first.existingTitle || '') + '」疑似同一链接';
    return s;
  }
  function importMsg(text, isErr) {
    var el = document.getElementById('importMsg');
    if (!el) return;
    if (!text) { el.style.display = 'none'; return; }
    el.textContent = text;
    el.className = 'msg' + (isErr ? ' err' : '');
    el.style.display = '';
  }
  // The last finished job's status sticks around (the status endpoint
  // returns it on every modal open), so the replace offer is keyed by
  // finishedAt: one prompt per finished job, not one per modal open.
  var excelReplaceOfferedAt = null;
  function refreshImportStatus() {
    var box = document.getElementById('excelProgress');
    if (!box) return;
    pollJobStatus('/api/admin/import/excel/jobs/status', 1000, function (s) {
      if (s.running) {
        box.style.display = '';
        var line = document.getElementById('excelLine');
        if (line) line.textContent = '已扫描 ' + s.processed + ' 行 · 已入库 ' + s.imported + ' 条';
        var bar = document.getElementById('excelBar');
        if (bar) bar.style.width = (s.processed > 0 ? Math.min(100, Math.round(s.processed * 100 / Math.max(1, s.total || s.processed))) : 0) + '%';
      } else {
        box.style.display = 'none';
        if (s.message) importMsg(s.message, s.failed > 0);
        // Phase 3: the finished job may carry auto-hidden rows the
        // import skipped — offer the replace once per finished job.
        if (s.replaceable && s.replaceable.length && s.finishedAt && s.finishedAt !== excelReplaceOfferedAt) {
          excelReplaceOfferedAt = s.finishedAt;
          offerReplaceImport(s.replaceable);
        }
      }
      return !!s.running;
    });
  }
  // Recognition runs as a background task now: submitting writes the text to the
  // server and closes the modal. The task center polls it, previews the rows with
  // the same draft editor as 新建链接, and imports into the chosen library.
  var currentTask = null;
  var taskPollTimer = null, recogTaskPollTimer = null;
  // Clears the search box; when a query was active, also reloads the unfiltered list.
  // The id is optional: the publish box is 'searchInput', the featured box
  // is 'featuredSearchInput' — without the fallback the featured × button
  // silently did nothing (featured-admin review P1-1 / logic S1).
  window.clearSearch = function (id) {
    var input = document.getElementById(id || 'searchInput') || document.getElementById('featuredSearchInput');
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
    var lib = new URL(location.href).searchParams.get('lib');
    var big = input.files[0].size > 10 * 1024 * 1024;
    var ep = '/api/admin/import/excel' + (big ? '/jobs' : '') + (lib ? '?libraryId=' + lib : '');
    var btn = document.getElementById('excelBtn');
    var t0 = btn.textContent;
    var makeFd = function () { var fd = new FormData(); fd.append('file', input.files[0]); return fd; };
    btn.disabled = true; btn.textContent = '预演中…';
    apiForm(ep + (ep.indexOf('?') >= 0 ? '&' : '?') + 'dryRun=1', makeFd()).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok || !r.data.dryRun) { importMsg(r.data.message || '预演失败', true); return; }
      importMsg('');
      showDryReport('importDryReport', r.data, function () {
        btn.disabled = true; btn.textContent = '上传中…';
        apiForm(ep, makeFd()).then(function (r2) {
          btn.disabled = false; btn.textContent = t0;
          if (!r2.ok) { importMsg(r2.data.message || '导入失败', true); return; }
          if (r2.data.started === undefined && r2.data.imported === undefined) { importMsg('导入失败：服务端返回异常', true); return; }
          if (r2.data.started) { importMsg('已提交后台任务'); refreshImportStatus(); }
          else {
            importMsg('导入完成：新增 ' + (r2.data.imported || 0) + ' 条 · 跳过 ' + (r2.data.skipped || 0) + suspectedNoteText(r2.data));
            offerReplaceImport(r2.data.replaceable, function () { setTimeout(function () { location.reload(); }, 1100); });
          }
        }).catch(function () { btn.disabled = false; btn.textContent = t0; importMsg('上传失败', true); });
      });
    }).catch(function () { btn.disabled = false; btn.textContent = t0; importMsg('预演失败，请重试', true); });
  };
  window.showImportFile = function (input, hintId) {
    var hint = document.getElementById(hintId);
    if (!hint) return;
    if (!input.files || !input.files.length) { hint.style.display = 'none'; return; }
    var f = input.files[0];
    hint.textContent = '已选择：' + f.name + '（' + (Math.round(f.size / 102.4) / 10) + ' KB）';
    hint.style.display = '';
  };
  // Bookmark HTML / OPML import: synchronous like the small-Excel path,
  // target library is the import modal's (site-hidden libraries are
  // never offered there and the server rejects them regardless).
  window.importBookmarkFile = function (kind) {
    var input = document.getElementById(kind === 'opml' ? 'opmlFile' : 'bookmarkFile');
    if (!input || !input.files || !input.files.length) { importMsg('请选择文件', true); return; }
    if (input.files[0].size > 20 * 1024 * 1024) { importMsg('文件不能超过 20MB', true); return; }
    var modal = document.getElementById('importModal');
    var lib = Number((modal && modal.getAttribute('data-lib')) || 0);
    var ep = '/api/admin/import/' + (kind === 'opml' ? 'opml' : 'bookmarks') + (lib ? '?libraryId=' + lib : '');
    var btn = document.getElementById(kind === 'opml' ? 'opmlBtn' : 'bookmarkBtn');
    var t0 = btn.textContent;
    var makeFd = function () { var fd = new FormData(); fd.append('file', input.files[0]); return fd; };
    btn.disabled = true; btn.textContent = '预演中…';
    apiForm(ep + (ep.indexOf('?') >= 0 ? '&' : '?') + 'dryRun=1', makeFd()).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok || !r.data.dryRun) { importMsg(r.data.message || '预演失败', true); return; }
      importMsg('');
      showDryReport('importDryReport', r.data, function () {
        btn.disabled = true; btn.textContent = '导入中…';
        apiForm(ep, makeFd()).then(function (r2) {
          btn.disabled = false; btn.textContent = t0;
          if (!r2.ok) { importMsg(r2.data.message || '导入失败', true); return; }
          if (r2.data.imported === undefined) { importMsg('导入失败：服务端返回异常', true); return; }
          importMsg(r2.data.message || ('导入完成：新增 ' + (r2.data.imported || 0) + ' 条'));
          offerReplaceImport(r2.data.replaceable, function () { setTimeout(function () { location.reload(); }, 1600); });
        }).catch(function () { btn.disabled = false; btn.textContent = t0; importMsg('上传失败', true); });
      });
    }).catch(function () { btn.disabled = false; btn.textContent = t0; importMsg('预演失败，请重试', true); });
  };
  window.exportOpml = function () {
    var lib = new URL(location.href).searchParams.get('lib');
    location.href = '/api/admin/export/opml' + (lib ? '?libraryId=' + encodeURIComponent(lib) : '');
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
    // Legacy NULL-library task (or target since hidden/deleted): show an
    // explicit placeholder instead of silently displaying the first
    // library while the import would still target none.
    var known = libs.some(function (x) { return x.id === current; });
    if (!known) html += '<option value="0" selected disabled>未分配，请改选</option>';
    for (var i = 0; i < libs.length; i++) {
      html += '<option value="' + libs[i].id + '"' + (libs[i].id === current ? ' selected' : '') + '>' + esc(libs[i].name) + '</option>';
    }
    return '<select class="task-lib" onchange="changeTaskLibrary(this,' + id + ')" title="导入到哪个发布库">' + html + '</select>';
  }
  function taskHasTarget(t) {
    return taskLibOptions().some(function (x) { return x.id === (t.libraryId || 0); });
  }
  function taskStatus(t) {
    if (t.status === 'importing') return { cls: 'sub', text: '导入中' };
    if (t.status === 'running') return { cls: 'sub', text: '识别中 ' + (t.doneCount || 0) + '/' + (t.itemCount || 0) };
    if (t.status === 'imported') return { cls: 'ai', text: '已导入' };
    if (t.status === 'cancelled') return { cls: 'muted', text: '已取消' };
    if (t.status === 'failed') return { cls: 'manual', text: '失败' };
    return { cls: 'manual', text: '待导入' };
  }
  function taskWhen(t) {
    var d = new Date(t.createdAt || t.updatedAt || '');
    if (isNaN(d.getTime())) return '';
    function p(n) { return (n < 10 ? '0' : '') + n; }
    return (d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
  }
  function fmtTaskTime(iso) {
    var d = new Date(iso || '');
    if (isNaN(d.getTime())) return '';
    function p(n) { return (n < 10 ? '0' : '') + n; }
    return (d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
  }
  // List state: page/filter/search survive the 2.5s poll (the toolbar lives
  // outside #taskList, so re-renders never wipe what the admin typed).
  var taskPage = 1, taskPageSize = 20, taskCounts = null, taskSearchTimer = null;
  // "待处理" = running + ready: the same definition as the sidebar badge
  // (webadmin.go TaskOpen: Status IN ('running','ready')).
  function taskPendingCount(c) { c = c || {}; return (c.running || 0) + (c.ready || 0); }
  // The sub-line under the title: useful info only, never a repeat of the
  // 条数 column ("已导入 1 条" used to duplicate it). Nothing useful -> no line.
  function taskSubLine(t) {
    if (t.status === 'failed') return t.message || '识别失败';
    if (t.status === 'imported') return t.updatedAt ? '导入于 ' + fmtTaskTime(t.updatedAt) : (t.message || '');
    if (t.status === 'cancelled') return t.message || '已取消导入';
    if (t.status === 'running') return (t.message && t.message !== '识别中…') ? t.message : '';
    return t.message || '';
  }
  // Default import target (toolbar select): persisted per browser. It sets the
  // default for newly dispatched tasks and, via apply-default-library, moves
  // every task the admin never pointed elsewhere (see taskLibOverrides).
  var TASK_DEFAULT_LIB_KEY = 'durlinks_task_default_lib';
  var TASK_LIB_OVERRIDE_KEY = 'durlinks_task_lib_override';
  function taskDefaultLib() {
    var v = null;
    try { v = window.localStorage.getItem(TASK_DEFAULT_LIB_KEY); } catch (e) {}
    if (v) return Number(v) || 0;
    var m = document.getElementById('taskNewModal');
    return m ? Number(m.getAttribute('data-default-lib') || 0) : 0;
  }
  // Per-row overrides: task ids whose target the admin picked by hand in the
  // row select. Those rows never follow a default change.
  function taskLibOverrides() {
    try { return JSON.parse(window.localStorage.getItem(TASK_LIB_OVERRIDE_KEY) || '{}') || {}; } catch (e) { return {}; }
  }
  function saveTaskLibOverrides(map) {
    try { window.localStorage.setItem(TASK_LIB_OVERRIDE_KEY, JSON.stringify(map)); } catch (e) {}
  }
  function initTaskDefaultLib() {
    var sel = document.getElementById('taskDefaultLib');
    if (!sel) return;
    var libs = taskLibOptions();
    sel.innerHTML = libs.map(function (l) { return '<option value="' + l.id + '">' + esc(l.name) + '</option>'; }).join('');
    var cur = taskDefaultLib();
    if (libs.some(function (l) { return l.id === cur; })) sel.value = String(cur);
    else if (libs.length) {
      // Stored default was site-hidden (or deleted): fall back to the
      // first visible library and write it back so new tasks do not
      // keep targeting the hidden one.
      sel.value = String(libs[0].id);
      try { window.localStorage.setItem(TASK_DEFAULT_LIB_KEY, String(libs[0].id)); } catch (e) {}
      var m = document.getElementById('taskNewModal');
      if (m) m.setAttribute('data-default-lib', String(libs[0].id));
    }
  }
  window.changeTaskDefaultLib = function () {
    var sel = document.getElementById('taskDefaultLib');
    if (!sel) return;
    var lib = Number(sel.value || 0);
    if (!(lib > 0)) return;
    try { window.localStorage.setItem(TASK_DEFAULT_LIB_KEY, String(lib)); } catch (e) {}
    var m = document.getElementById('taskNewModal');
    if (m) m.setAttribute('data-default-lib', String(lib));
    var name = sel.options[sel.selectedIndex] ? sel.options[sel.selectedIndex].text : '';
    var overrides = taskLibOverrides();
    var exclude = Object.keys(overrides).map(function (k) { return Number(k); }).filter(function (n) { return n > 0; });
    api('/api/admin/import/tasks/apply-default-library', 'POST', { libraryId: lib, excludeIds: exclude }).then(function (r) {
      if (!r.ok) { flash(r.data.message || '修改默认目标失败', true); loadTasks(); return; }
      flash('默认导入目标已改为「' + name + '」，' + (r.data.updated || 0) + ' 个任务跟随更新');
      loadTasks();
    });
  };
  // Row selection survives the 2.5s poll: ids are kept here and re-applied on render.
  var taskSel = makePageSel();
  function taskSelectedIds() { return taskSel.ids(); }
  window.refreshTaskSel = function () {
    // Count from taskSel, not from the DOM: with paging, selected rows on other
    // pages are not in the document but still count toward the batch.
    var ids = taskSelectedIds();
    var bar = document.getElementById('taskBulkBar');
    var cnt = document.getElementById('taskSelCount');
    if (cnt) cnt.textContent = String(ids.length);
    // The bulk bar is always visible; with nothing selected the button is disabled.
    if (bar) bar.style.display = '';
    var btn = document.getElementById('taskBatchBtn');
    if (btn) btn.disabled = ids.length === 0;
    var boxes = document.querySelectorAll('#taskList .task-check:not(:disabled)');
    var all = document.getElementById('taskCheckAll');
    syncTriState(all, boxes);
    if (all) all.disabled = boxes.length === 0;
  };
  window.clearTaskSel = function () {
    taskSel.clear();
    var boxes = document.querySelectorAll('#taskList .task-check');
    for (var i = 0; i < boxes.length; i++) boxes[i].checked = false;
    var rows = document.querySelectorAll('#taskList tr.task-sel');
    for (var j = 0; j < rows.length; j++) rows[j].classList.remove('task-sel');
    window.refreshTaskSel();
  };
  window.toggleTaskAll = function (el) {
    var boxes = document.querySelectorAll('#taskList .task-check:not(:disabled)');
    taskSel.toggleAll(boxes, el.checked);
    for (var i = 0; i < boxes.length; i++) {
      var tr = boxes[i].closest ? boxes[i].closest('tr') : null;
      if (tr) tr.classList.toggle('task-sel', !!el.checked);
    }
    window.refreshTaskSel();
  };
  // One row of the recognition task list, shared by the task center and the
  // publish toolbar's modal. selectable=false (modal) disables the checkbox:
  // batch import lives in the task center, and a modal checkbox that looks
  // checked but never counts toward the batch bar would be a lie.
  function taskRowHtml(t, selectable) {
    var st = taskStatus(t);
    // The list endpoint only sends a short preview; the full rows come with the detail call
    var preview = t.preview || (t.items || []).slice(0, 2).map(function (x) { return x.title || x.url || ''; }).join(' / ');
    var importable = (t.status === 'ready' || t.status === 'failed') && taskHasTarget(t);
    var sub = taskSubLine(t);
    var sel = false;
    if (selectable) {
      sel = importable && taskSel.has(t.id);
      // A row that stopped being importable (imported / now running) drops out
      // of the batch selection instead of lingering as a checked disabled box.
      if (!importable) taskSel.drop(t.id);
    }
    return '<tr' + (sel ? ' class="task-sel"' : '') + '>' +
      '<td class="task-check-cell"><input type="checkbox" class="task-check" value="' + t.id + '"' +
        (selectable && importable ? '' : ' disabled') + (sel ? ' checked' : '') +
        ' title="' + (selectable ? (importable ? '勾选后可批量导入' : '识别中或已导入的任务不能勾选') : '批量导入请到任务中心勾选') + '"></td>' +
      '<td class="task-when" style="white-space:nowrap">' + esc(taskWhen(t)) + '<br><span class="hint">#' + t.id + '</span></td>' +
      '<td><div class="task-preview-title" title="' + esc(preview || '') + '">' + esc(preview || '（暂无内容）') + '</div>' +
        (sub ? '<div class="hint task-preview-msg">' + esc(sub) + '</div>' : '') + '</td>' +
      '<td><span class="badge ' + st.cls + '">' + esc(st.text) + '</span></td>' +
      '<td style="white-space:nowrap">' + (t.itemCount || 0) + ' 条</td>' +
      '<td class="task-lib-cell">' + taskLibSelect(t.id, t.libraryId || 0) + '</td>' +
      // The row actions are direct buttons, not a "⋯" menu: the list has
      // room for them, and a hidden menu is one extra click per operation.
      // Every row shows the same buttons in the same order with fixed
      // widths, so the column never shifts between imported and pending rows.
      '<td class="row-actions">' +
        (t.status === 'imported'
          ? '<button class="task-state-btn" disabled title="该任务已导入">已导入</button>'
          : t.status === 'cancelled'
          ? '<button class="task-state-btn" disabled title="该任务已取消导入">已取消</button>'
          : '<button class="primary task-state-btn" onclick="importTaskRow(' + t.id + ')"' + (importable ? '' : ' disabled') +
            ' title="' + (importable ? '直接导入到所选发布库' : (taskHasTarget(t) ? '识别完成后再导入' : '未分配发布库，请先在「导入到」改选')) + '">导入</button>') +
        '<button onclick="openTaskPreview(' + t.id + ')" title="预览并编辑识别结果">预览</button>' +
        (t.status === 'running' ? '' : '<button onclick="retryTask(' + t.id + ')" title="重新识别该任务">重新识别</button>') +
        (importable ? '<button onclick="cancelTask(' + t.id + ')" title="取消导入该任务，记录保留，可重新识别恢复">取消</button>' : '') +
        '<button class="danger" onclick="deleteTask(' + t.id + ')" title="删除该任务，记录不保留">删除</button>' +
      '</td>' +
    '</tr>';
  }
  function taskGridTable(rows, selectable) {
    return '<div class="table-scroll"><table class="grid task-grid">' +
      '<colgroup><col style="width:30px"><col style="width:104px"><col><col style="width:104px"><col style="width:66px"><col style="width:150px"><col style="width:312px"></colgroup>' +
      '<thead><tr><th>' + (selectable ? '<input type="checkbox" id="taskCheckAll" onchange="toggleTaskAll(this)" title="全选可导入的任务">' : '') + '</th>' +
      '<th>创建时间</th><th>内容</th><th>状态</th><th>条数</th><th>导入到</th><th>操作</th></tr></thead>' +
      '<tbody>' + rows + '</tbody></table></div>';
  }
  window.renderTasks = function (d) {
    var box = document.getElementById('taskList');
    if (!box) return;
    var list = (d && d.items) || [];
    if (!d || (d.total || 0) === 0) {
      box.innerHTML = '<div class="sub-empty">还没有识别任务。点上方「下发导入任务」或到「发布管理 → 导入 → AI 接入」粘贴链接并提交即可创建。</div>';
      window.refreshTaskSel();
      return;
    }
    if (!list.length) {
      box.innerHTML = '<div class="sub-empty">当前页没有任务。</div>';
      window.refreshTaskSel();
      return;
    }
    box.innerHTML = taskGridTable(list.map(function (t) { return taskRowHtml(t, true); }).join(''), true);
    window.refreshTaskSel();
  };
  // Recognition task modal (publish toolbar button): the same list as the
  // task center, minus batch selection. Row actions (导入 / 预览 / 重新识别 /
  // 取消 / 删除) work the same; loadTasks() refreshes the modal while it is
  // open, so an import from the modal shows up here without a manual refresh.
  window.openRecogTaskModal = function () {
    var m = document.getElementById('recogTaskModal');
    if (!m) return;
    m.style.display = 'flex';
    loadRecogTasks();
  };
  window.loadRecogTasks = function () {
    var box = document.getElementById('recogTaskList');
    if (!box) return;
    if (recogTaskPollTimer) { clearTimeout(recogTaskPollTimer); recogTaskPollTimer = null; }
    api('/api/admin/import/tasks?page=1&pageSize=20', 'GET').then(function (r) {
      if (!r.ok) { box.innerHTML = '<div class="sub-empty">加载失败：' + esc(r.data.message || '未知错误') + '</div>'; return; }
      window.renderRecogTasks(r.data || {});
    }).catch(function () { box.innerHTML = '<div class="sub-empty">加载失败：网络异常</div>'; });
  };
  window.renderRecogTasks = function (d) {
    var box = document.getElementById('recogTaskList');
    if (!box) return;
    syncTaskBadges((d && d.counts) || {});
    var list = (d && d.items) || [];
    if (!d || (d.total || 0) === 0) {
      box.innerHTML = '<div class="sub-empty">还没有识别任务。到「发布管理 → 导入 → AI 接入」粘贴链接并提交，或到任务中心点「＋ 下发导入任务」即可创建。</div>';
      return;
    }
    if (!list.length) {
      box.innerHTML = '<div class="sub-empty">当前页没有任务。</div>';
      return;
    }
    box.innerHTML = taskGridTable(list.map(function (t) { return taskRowHtml(t, false); }).join(''), false) +
      ((d.total || 0) > list.length ? '<div class="hint" style="margin-top:8px">仅显示前 ' + list.length + ' 个最新任务，全部任务请到任务中心查看。</div>' : '');
    // The task center page polls via loadTasks(); on the publish page there
    // is no #taskList, so the modal polls for itself while a task is still
    // running. The timer stops itself once the modal is closed.
    if (d.counts && (d.counts.running || 0) > 0 && !document.getElementById('taskList')) {
      recogTaskPollTimer = setTimeout(function () {
        var m = document.getElementById('recogTaskModal');
        if (m && m.style.display !== 'none') loadRecogTasks();
      }, 2500);
    }
  };
  window.goTaskCenter = function () {
    closeModal('recogTaskModal');
    // Keep the library the admin was browsing: dropping it would reset the
    // publish view to the default library on the way back.
    var lib = new URLSearchParams(location.search).get('lib');
    go('/console?view=tasks' + (lib ? '&lib=' + encodeURIComponent(lib) : ''));
  };
  // Both pending-task badges (sidebar 任务中心 + publish toolbar 识别任务)
  // read the same counts: a cancel/import must move both, not just the list.
  function syncTaskBadges(c) {
    var pending = taskPendingCount(c || {});
    var nav = document.getElementById('navTaskCount');
    if (nav) {
      nav.textContent = String(pending);
      nav.title = pending + ' 个识别任务待处理';
      nav.style.display = pending > 0 ? '' : 'none';
    }
    var btn = document.getElementById('recogTaskBtn');
    var rec = document.getElementById('recogTaskCount');
    if (btn && pending > 0 && !rec) {
      rec = document.createElement('span');
      rec.className = 'badge manual';
      rec.id = 'recogTaskCount';
      btn.appendChild(document.createTextNode(' '));
      btn.appendChild(rec);
    }
    if (rec) {
      rec.textContent = String(pending);
      rec.style.display = pending > 0 ? '' : 'none';
    }
  }
  // Delegated: rows are re-rendered on every poll, per-row listeners would leak.
  document.addEventListener('change', function (e) {
    if (e.target && e.target.classList && e.target.classList.contains('task-check')) {
      taskSel.set(e.target.value, e.target.checked);
      var tr = e.target.closest ? e.target.closest('tr') : null;
      if (tr) tr.classList.toggle('task-sel', !!e.target.checked);
      window.refreshTaskSel();
    }
  });

  // Direct import from the list: no preview round-trip (preview stays for editing).
  // Phase 3 replace prompt for imports: some skipped rows matched
  // auto-hidden failed links. Offer to replace them with the imported
  // content (never merge); a declined prompt leaves the old rows
  // untouched. `after` runs once the prompt (and any replace) is done.
  function offerReplaceImport(replaceable, after) {
    if (!replaceable || !replaceable.length) { if (after) after(); return; }
    // L5: list the OLD row's title (what is being replaced), with the new
    // title in parens when it differs — the imported title alone does not
    // tell the admin which row is about to be overwritten. P3-6: only the
    // first 10, then a count, so a long candidate list does not blow up
    // the ask dialog.
    var names = replaceable.slice(0, 10).map(function (it) {
      var old = it.existingTitle || '';
      var label = '· ' + (old || it.title || it.url);
      if (old && it.title && it.title !== old) label += '（新标题：' + it.title + '）';
      return label;
    }).join('\n');
    if (replaceable.length > 10) names += '\n· 等共 ' + replaceable.length + ' 条';
    // L2 (global logic 2026-12-10): same custom ask() modal as the single
    // replace prompt above; dismissing runs `after` so the import flow
    // continues with the old rows untouched.
    ask('替换自动隐藏链接', '其中 ' + replaceable.length + ' 条是已自动隐藏的失效链接：\n' + names + '\n\n确定用导入内容替换它们吗？旧链接的检测记录将被清空，链接恢复可见。', 'confirm', '', function () {
      api('/api/admin/import/replace-hidden', 'POST', { items: replaceable }).then(function (r) {
        if (r.ok) flash(r.data.message || '替换完成');
        else flash(r.data.message || '替换失败', true);
        if (after) after();
      });
    }, function () { if (after) after(); });
  }
  window.importTaskRow = function (id) {
    api('/api/admin/import/tasks/' + id + '/import', 'POST', { dryRun: true }).then(function (r) {
      if (!r.ok) { flash(r.data.message || '预演失败', true); return; }
      ask('导入预演', dryReportText(r.data), 'confirm', '', function () {
        api('/api/admin/import/tasks/' + id + '/import', 'POST', {}).then(function (r2) {
          if (!r2.ok) { flash(r2.data.message || '导入失败', true); return; }
          flash(r2.data.message || '导入完成');
          offerReplaceImport(r2.data.replaceable, loadTasks);
        });
      });
    });
  };
  window.batchImportTasks = function () {
    var ids = taskSelectedIds();
    if (!ids.length) { flash('请先勾选要导入的任务', true); return; }
    var doImport = function (sendIds) {
      var btn = document.getElementById('taskBatchBtn');
      var t0 = btn.textContent;
      btn.disabled = true; btn.textContent = '预演中…';
      api('/api/admin/import/tasks/batch-import', 'POST', { ids: sendIds, dryRun: true }).then(function (dr) {
        btn.disabled = false; btn.textContent = t0;
        if (!dr.ok) { flash(dr.data.message || '预演失败', true); return; }
        ask('批量导入预演', dryReportText(dr.data), 'confirm', '', function () {
      btn.disabled = true; btn.textContent = '导入中…';
      api('/api/admin/import/tasks/batch-import', 'POST', { ids: sendIds }).then(function (r) {
        btn.disabled = false; btn.textContent = t0;
        if (!r.ok) { flash(r.data.message || '批量导入失败', true); return; }
        taskSel.clear();
        flash(r.data.message || ('已导入 ' + sendIds.length + ' 个任务'));
        offerReplaceImport(r.data.replaceable, loadTasks);
      });
        });
      });
    };
    // 任务批量导入每批上限 100（后端超限直接 400）：超限先确认，确认后只发前 100 个。
    if (ids.length > 100) {
      ask('批量导入', taskSel.overLimitText(ids.length, 100, '个', '导入'), 'confirm', '', function () { doImport(taskSel.first(100)); });
      return;
    }
    doImport(ids);
  };
  // Filter/search reset to page 1 (like loadChecks); paging keeps the filters.
  // The poll only re-loads the current page.
  // NOTE: the pager buttons call these two, not loadTasks(taskPage±1): taskPage
  // is an IIFE-local var, and inline onclick handlers run in global scope, so
  // they cannot see it (the checks pager has this exact latent bug: its
  // loadChecks(checkPage±1) throws ReferenceError on click).
  window.taskPagerPrev = function () { window.loadTasks(taskPage - 1); };
  window.taskPagerNext = function () { window.loadTasks(taskPage + 1); };
  window.taskSearchInput = function () {
    if (taskSearchTimer) clearTimeout(taskSearchTimer);
    taskSearchTimer = setTimeout(function () { window.loadTasks(1); }, 400);
  };
  window.loadTasks = function (page) {
    // The publish toolbar's recognition-task modal shows the same list: keep
    // it fresh whenever loadTasks() is called (row actions call it after
    // import / cancel / delete), even on pages where #taskList does not exist.
    var rm = document.getElementById('recogTaskModal');
    if (rm && rm.style.display !== 'none') loadRecogTasks();
    var box = document.getElementById('taskList');
    if (!box) return;
    if (taskPollTimer) { clearTimeout(taskPollTimer); taskPollTimer = null; }
    if (page) taskPage = Math.max(1, page);
    var st = (document.getElementById('taskStatusFilter') || {}).value || '';
    var q = (document.getElementById('taskSearch') || {}).value || '';
    // 换筛选/改搜索词即清空勾选（筛选签名变了，旧勾选属于另一组结果）；
    // 翻页、轮询重载签名不变，勾选保留。
    if (taskSel.clearIfFilterChanged(st + '|' + q.trim())) window.clearTaskSel();
    api('/api/admin/import/tasks?page=' + taskPage + '&pageSize=' + taskPageSize +
        '&status=' + encodeURIComponent(st) + '&q=' + encodeURIComponent(q.trim()), 'GET').then(function (r) {
      if (!r.ok) {
        box.innerHTML = '<div class="sub-empty">加载失败：' + esc(r.data.message || '未知错误') + '</div>';
        return;
      }
      var d = r.data || {};
      taskPage = d.page || 1;
      taskCounts = d.counts || null;
      window.renderTasks(d);
      updateTaskChrome(d);
      // Poll while anything is still running anywhere (counts are global, so
      // a running task on another page still keeps this page fresh).
      if (taskCounts && (taskCounts.running || 0) > 0) taskPollTimer = setTimeout(function () { window.loadTasks(); }, 2500);
    }).catch(function (e) {
      if (box) box.innerHTML = '<div class="sub-empty">加载失败：' + esc(e.message || '网络异常') + '</div>';
    });
  };
  // Tab badge, card title and pager all read the same response: totals and
  // counts are global, never page-only.
  function updateTaskChrome(d) {
    var c = taskCounts || {};
    var total = d.total || 0;
    var el = document.getElementById('taskTotal');
    if (el) el.textContent = String(total);
    var title = document.getElementById('taskTitleStats');
    if (title) title.textContent = '· 待处理 ' + taskPendingCount(c) + ' · 失败 ' + (c.failed || 0);
    syncTaskBadges(c);
    var pager = document.getElementById('taskPager');
    if (pager) {
      var size = d.pageSize || taskPageSize;
      var max = Math.max(1, Math.ceil(total / size));
      pager.style.display = total > size ? '' : 'none';
      var info = document.getElementById('taskPageInfo');
      if (info) info.textContent = '第 ' + (d.page || 1) + ' / ' + max + ' 页（共 ' + total + ' 条）';
      var prev = document.getElementById('taskPrev');
      var next = document.getElementById('taskNext');
      if (prev) prev.disabled = (d.page || 1) <= 1;
      if (next) next.disabled = (d.page || 1) >= max;
    }
  }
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
      // A hand-picked row target sticks: later default changes skip this task.
      var overrides = taskLibOverrides();
      overrides[id] = lib;
      saveTaskLibOverrides(overrides);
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
  // Cancel the import of one task: unlike 删除, the record stays — it just
  // leaves the import queue (no row import, no batch import, no checkbox).
  // 重新识别 is the way back. No confirm: the action is reversible.
  window.cancelTask = function (id) {
    api('/api/admin/import/tasks/' + id + '/cancel', 'POST').then(function (r) {
      if (!r.ok) { flash(r.data.message || '取消失败', true); return; }
      flash('已取消导入任务 #' + id);
      loadTasks();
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
        memoryPoint: it.memoryPoint, reason: it.reason,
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
      // The row buttons are already disabled for these states; the preview
      // footer must match, otherwise the click only fails later with a 409.
      if (t.status === 'imported') { btn.textContent = '已导入'; btn.disabled = true; }
      else if (t.status === 'cancelled') { btn.textContent = '已取消导入'; btn.disabled = true; }
      else if (!lib) { btn.textContent = '未分配发布库，请先改选'; btn.disabled = true; }
      else { btn.textContent = '导入到「' + lib.name + '」'; btn.disabled = t.status === 'running'; }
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
        summary: v('.d-summary'), memoryPoint: v('.d-memory'),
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
    btn.disabled = true; btn.textContent = '预演中…';
    api('/api/admin/import/tasks/' + currentTask.id + '/import', 'POST', {
      libraryId: currentTask.libraryId || null, items: items, dryRun: true
    }).then(function (dr) {
      btn.disabled = false; btn.textContent = t0;
      if (!dr.ok) { show('lfMsg', dr.data.message || '预演失败'); return; }
      ask('导入预演', dryReportText(dr.data), 'confirm', '', function () {
    btn.disabled = true; btn.textContent = '导入中…';
    api('/api/admin/import/tasks/' + currentTask.id + '/import', 'POST', {
      libraryId: currentTask.libraryId || null, items: items
    }).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok) { show('lfMsg', r.data.message || '导入失败'); return; }
      flash(r.data.message || '导入完成');
      closeModal('linkModal');
      offerReplaceImport(r.data.replaceable, loadTasks);
    }).catch(function () {
      btn.disabled = false; btn.textContent = t0;
      show('lfMsg', '导入失败');
    });
      });
    }).catch(function () {
      btn.disabled = false; btn.textContent = t0;
      show('lfMsg', '预演失败');
    });
  };
  // G1 bookmarklet: generated from the current admin origin (never a
  // hard-coded domain) so the same build works behind any proxy/host.
  // Clicking it on a page opens /collect in a popup; a blocked popup
  // falls back to a new tab via a synthetic anchor click.
  function bookmarkletCode() {
    var origin = location.origin;
    return "javascript:(function(){var u=location.href,t=document.title||'';" +
      "var dest='" + origin + "/collect?url='+encodeURIComponent(u)+'&title='+encodeURIComponent(t);" +
      "var w=window.open(dest,'durlinks_collect','width=560,height=680');" +
      "if(!w){var a=document.createElement('a');a.href=dest;a.target='_blank';a.rel='noopener';" +
      "document.body.appendChild(a);a.click();a.remove();}})();";
  }
  function initBookmarklet() {
    var link = document.getElementById('bookmarkletLink');
    if (!link) return;
    link.href = bookmarkletCode();
    link.addEventListener('click', function (e) {
      e.preventDefault();
      flash('请把这个按钮拖到浏览器书签栏，在任意网页点它收藏当前页');
    });
  }
  // Bookmarklet "?" help: hover/focus shows the popover via CSS; click
  // pins it open (touch devices), click again or anywhere else closes.
  window.toggleBookmarkletHelp = function (e) {
    if (e && e.stopPropagation) e.stopPropagation();
    var btn = document.getElementById('bookmarkletHelp');
    if (!btn) return;
    btn.setAttribute('aria-expanded', btn.getAttribute('aria-expanded') === 'true' ? 'false' : 'true');
  };
  document.addEventListener('click', function (e) {
    var btn = document.getElementById('bookmarkletHelp');
    if (btn && !btn.contains(e.target)) btn.setAttribute('aria-expanded', 'false');
  });
  window.copyBookmarklet = function () {
    var code = bookmarkletCode();
    function done() { flash('bookmarklet 代码已复制，可粘贴为书签的网址'); }
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(code).then(done, function () { flash('复制失败，请手动拖拽按钮到书签栏', true); });
    } else {
      flash('当前浏览器不支持自动复制，请拖拽按钮到书签栏', true);
    }
  };
  if (document.getElementById('taskList')) {
    initTaskDefaultLib();
        initBookmarklet();
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', loadTasks);
    else loadTasks();
    // Collect-page return: /console?view=tasks&task=<id> opens the
    // new task's preview directly.
    var deepTask = Number(new URL(location.href).searchParams.get('task') || 0);
    if (deepTask > 0) setTimeout(function () { window.openTaskPreview(deepTask); }, 350);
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
          (canRestore ? '<button onclick="restoreBackup(\'' + escJs(it.name) + '\')">恢复</button>' : '') +
          '<button class="danger" onclick="deleteBackup(\'' + escJs(it.name) + '\')">删除</button>' +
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
  var checkPage = 1, checkPageMax = 1, checkSel = makePageSel(), checkPollTimer = null, checkHadRun = false, checkLastFinishedId = 0;
  // 人工可用标记（单条/批量共用一个在途守卫）：标记会改状态与计数，
  // 在途时不许再发第二笔，免得两笔的刷新互相覆盖。
  var manualOkBusy = false;
  var checkSearchTimer = null, checkSettingsDirty = false;
  // 勾选语义见 makePageSel：跨页保留，换筛选/换库/改搜索词即清空，跑完一轮
  // 后清空，另有“清除勾选”按钮可随时手动清空。
  function clearCheckSel() {
    checkSel.clear();
    var boxes = document.querySelectorAll('#checkList .check-row, #checkList .check-group-all');
    for (var i = 0; i < boxes.length; i++) boxes[i].checked = false;
    refreshCheckSel();
  }
  window.clearCheckSel = clearCheckSel;
  var checkCountsTotal = 0, checkCountsFailed = 0, checkCountsGrey = 0, checkScheduleHintText = '';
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
  // 人工可用徽记：检测误判时管理员手动钉住的可用状态，检测结果不再
  // 改变它。manualOkAt 为空即未标记；title 带标记人与标记时间。
  // 配色与「有效」绿徽记分开（天蓝虚线框，见 admin.v2.css .manual-ok）。
  function manualOkBadge(it) {
    if (!it || !it.manualOkAt) return '';
    var parts = [];
    if (it.manualOkBy) parts.push('标记人 ' + it.manualOkBy);
    parts.push(fmtCheckTime(it.manualOkAt) || it.manualOkAt);
    return ' <span class="badge manual-ok" title="' +
      esc('人工标记可用：检测结果不再改变状态 · ' + parts.join(' · ')) + '">人工可用</span>';
  }
  // 内容已变徽记：标题大改/跳转新域名/停放页，原因进 title。
  function contentChangedBadge(it) {
    if (!it || !it.contentChangedAt) return '';
    return ' <span class="badge content-changed" title="' +
      esc('内容已变：' + (it.contentChangeReason || '') + ' · ' + (fmtCheckTime(it.contentChangedAt) || it.contentChangedAt)) +
      '">内容已变</span>';
  }
  // 确认无误：清标记并以最新观测为新基线。检测列表就地刷新，
  // 发布列表（SSR）整页刷新。
  window.confirmContentChange = function (id, btn) {
    if (btn && btn.disabled) return;
    if (btn) btn.disabled = true;
    api('/api/admin/links/' + id + '/content-confirm', 'POST', {}).then(function (r) {
      if (!r.ok) { if (btn) btn.disabled = false; flash(r.data.message || '操作失败', true); return; }
      flash('已确认无误，内容基线已更新');
      if (document.getElementById('checkList')) loadChecks(checkPage);
      else setTimeout(function () { location.reload(); }, 600);
    }).catch(function () { if (btn) btn.disabled = false; flash('操作失败，请重试', true); });
  };
  // ---------- Check history (per link, kept 90 days) ----------
  // One renderer, two hosts: the section inside the link editor and the
  // standalone modal opened from check-list rows. Each host owns its state
  // (link id, next page, request sequence) so a slow response for a link
  // the user already navigated away from can never paint over the new one.
  var CHECK_STATUS_LABELS = {
    ok: '有效', broken: '失效', blocked: '受限', warn: '异常',
    timeout: '超时', unreachable: '无法访问', unsupported: '不支持'
  };
  function fmtHistoryTime(v) {
    if (!v) return '—';
    var d = new Date(v);
    if (isNaN(d.getTime())) return String(v);
    function p(n) { return (n < 10 ? '0' : '') + n; }
    return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) +
      ' ' + p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
  }
  function checkHistoryRow(it) {
    var status = it.status || '';
    var label = it.statusLabel || CHECK_STATUS_LABELS[status] || status || '未检测';
    var cls = CHECK_STATUS_LABELS[status] ? 'check-' + status : 'check-none';
    var source = it.source === 'browser'
      ? '<span class="badge check-src-browser" title="浏览器检测（看不到 HTTP 状态码）">浏览器</span>'
      : (it.source === 'server' ? '服务端' : esc(it.source || '—'));
    // Applied=false: a browser verdict that lost to the server verdict
    // on the row — recorded, but it never overwrote the judgement.
    // (null on pre-column rows, which were all applied: no marker.)
    var marks = '';
    if (it.applied === false) {
      marks += ' <span class="badge" title="浏览器弱结论未覆盖服务端判定，链接当前状态以服务端结论为准">未覆盖服务端判定</span>';
    }
    if (it.contentChange) {
      marks += ' <span class="badge content-changed" title="' + esc(it.contentChange) + '">内容已变</span>';
    }
    if (it.hiddenAfter === true) {
      // Streak >= 3 is the auto-hide threshold; a hidden row below it
      // was hidden by hand, so only then call it 自动隐藏.
      var auto = typeof it.streakAfter === 'number' && it.streakAfter >= 3;
      marks += ' <span class="badge" title="' + (auto
        ? '连续 3 次服务端检测失败，此后链接被自动隐藏'
        : '此后链接处于隐藏状态') + '">' + (auto ? '自动隐藏' : '已隐藏') + '</span>';
    }
    if (typeof it.streakAfter === 'number' && it.streakAfter > 0) {
      marks += ' <span style="color:#6b7280;font-size:11px;white-space:nowrap">连续失败 ' +
        esc(it.streakAfter) + '</span>';
    }
    var urlLine = it.url
      ? '<div style="color:#6b7280;font-size:11px;word-break:break-all" title="' + esc(it.url) + '">' +
        esc(it.url) + '</div>'
      : '';
    return '<tr>' +
      '<td style="white-space:nowrap">' + esc(fmtHistoryTime(it.checkedAt)) + '</td>' +
      '<td><span class="badge ' + cls + '">' + esc(label) + '</span>' + marks + urlLine + '</td>' +
      '<td style="white-space:nowrap">' + source + '</td>' +
      '<td style="white-space:nowrap">' + (it.httpCode ? 'HTTP ' + esc(it.httpCode) : '—') + '</td>' +
      '<td style="white-space:nowrap">' + (it.latencyMs ? esc(it.latencyMs) + ' ms' : '—') + '</td>' +
      '<td class="check-history-err"' + (it.error ? ' title="' + esc(it.error) + '"' : '') + '>' +
        (it.error ? esc(it.error) : '—') + '</td>' +
      '</tr>';
  }
  // Renders one page of history rows (newest first). prevUrl is the Url
  // of the row rendered just above this page ('' on the first page):
  // wherever a row's probed Url differs from the newer row above it, a
  // separator marks the URL change between the two probes, so verdicts
  // for different targets are never read as one target flip-flopping.
  // Returns the last row's Url for the next page.
  function checkHistoryRows(items, prevUrl) {
    var html = '', above = prevUrl || '';
    items.forEach(function (it) {
      var url = it.url || '';
      if (above && url && url !== above) {
        html += '<tr><td colspan="6" style="background:#f8fafc;color:#6b7280;' +
          'font-size:11px;border-top:2px solid #dbe3ec">URL 已变更：' +
          esc(url) + ' → ' + esc(above) + '</td></tr>';
      }
      html += checkHistoryRow(it);
      if (url) above = url;
    });
    return { html: html, lastUrl: above };
  }
  function makeCheckHistory(listId, metaId, moreId) {
    var st = { linkId: 0, page: 0, total: 0, loading: false, seq: 0, lastUrl: '' };
    function els() {
      return {
        list: document.getElementById(listId),
        meta: document.getElementById(metaId),
        more: document.getElementById(moreId)
      };
    }
    function syncMore(e) {
      if (!e.more) return;
      var shown = st.page * 10;
      e.more.style.display = shown < st.total ? '' : 'none';
      e.more.disabled = st.loading;
      e.more.textContent = st.loading ? '加载中…' : '加载更多（已显示 ' + Math.min(shown, st.total) + ' / ' + st.total + '）';
    }
    st.reset = function (linkId) {
      st.linkId = linkId; st.page = 0; st.total = 0; st.loading = false; st.lastUrl = '';
      var e = els();
      if (e.list) e.list.innerHTML = '<div class="sub-empty">正在加载检查历史…</div>';
      if (e.meta) e.meta.textContent = '';
      if (e.more) e.more.style.display = 'none';
      st.loadMore();
    };
    st.loadMore = function () {
      if (!st.linkId || st.loading) return;
      if (st.page > 0 && st.page * 10 >= st.total) return;
      var seq = ++st.seq, linkId = st.linkId, page = st.page + 1;
      st.loading = true;
      syncMore(els());
      api('/api/admin/links/' + linkId + '/check-history?page=' + page + '&pageSize=10', 'GET')
        .then(function (r) {
          if (seq !== st.seq || linkId !== st.linkId) return;
          st.loading = false;
          var e = els();
          if (!e.list) return;
          if (!r.ok) {
            if (page === 1) e.list.innerHTML = '<div class="sub-empty">检查历史加载失败：' + esc(r.data.message || '请重试') + '</div>';
            else flash(r.data.message || '检查历史加载失败', true);
            syncMore(e);
            return;
          }
          var d = r.data || {}, items = d.items || [];
          st.page = d.page || page;
          st.total = d.total || 0;
          if (e.meta) e.meta.textContent = st.total ? '共 ' + st.total + ' 条 · 保留 90 天' : '';
          if (page === 1 && !items.length) {
            e.list.innerHTML = '<div class="sub-empty">暂无检查记录，检测后会在这里保留 90 天。</div>';
          } else if (page === 1) {
            var first = checkHistoryRows(items, '');
            st.lastUrl = first.lastUrl;
            e.list.innerHTML = '<div class="table-scroll"><table class="grid check-grid check-history-grid">' +
              '<colgroup><col style="width:150px"><col style="width:76px"><col style="width:76px">' +
              '<col style="width:84px"><col style="width:84px"><col></colgroup>' +
              '<thead><tr><th>时间</th><th>状态</th><th>来源</th><th>HTTP</th><th>延迟</th><th>错误</th></tr></thead>' +
              '<tbody>' + first.html + '</tbody></table></div>';
          } else {
            var tbody = e.list.querySelector('tbody');
            if (tbody) {
              var more = checkHistoryRows(items, st.lastUrl);
              st.lastUrl = more.lastUrl;
              tbody.insertAdjacentHTML('beforeend', more.html);
            }
          }
          syncMore(e);
        })
        .catch(function () {
          if (seq !== st.seq) return;
          st.loading = false;
          var e = els();
          if (page === 1 && e.list) e.list.innerHTML = '<div class="sub-empty">检查历史加载失败，请重试。</div>';
          syncMore(e);
        });
    };
    return st;
  }
  var linkCheckHistory = makeCheckHistory('checkHistoryList', 'checkHistoryMeta', 'checkHistoryMore');
  var modalCheckHistory = makeCheckHistory('checkHistoryModalList', 'checkHistoryModalMeta', 'checkHistoryModalMore');
  // Editor section: only existing links have history; a new link (no id)
  // and the batch-draft form never show it.
  function loadLinkCheckHistory(id) {
    var box = document.getElementById('checkHistory');
    if (!box) return;
    if (!id) { box.style.display = 'none'; return; }
    box.style.display = '';
    linkCheckHistory.reset(id);
  }
  function hideLinkCheckHistory() {
    var box = document.getElementById('checkHistory');
    if (box) box.style.display = 'none';
    linkCheckHistory.seq++;
    linkCheckHistory.linkId = 0;
  }
  window.loadMoreCheckHistory = function () { linkCheckHistory.loadMore(); };
  window.openCheckHistory = function (id, title) {
    var t = document.getElementById('checkHistoryModalTitle');
    if (t) t.textContent = '检查历史' + (title ? ' · ' + title : '');
    document.getElementById('checkHistoryModal').style.display = 'flex';
    modalCheckHistory.reset(id);
  };
  window.loadMoreCheckHistoryModal = function () { modalCheckHistory.loadMore(); };

  // ---------- Audit log (own view; super-admin only) ----------
  var auditPage = 1, auditPageMax = 1, auditSeq = 0;
  function auditFilterParams() {
    var q = [];
    var actor = (document.getElementById('auditActor') || {}).value || '';
    var action = (document.getElementById('auditAction') || {}).value || '';
    var from = (document.getElementById('auditFrom') || {}).value || '';
    var to = (document.getElementById('auditTo') || {}).value || '';
    if (actor) q.push('actor=' + encodeURIComponent(actor));
    if (action) q.push('action=' + encodeURIComponent(action));
    if (from) q.push('from=' + encodeURIComponent(from));
    if (to) q.push('to=' + encodeURIComponent(to));
    return q;
  }
  window.loadAuditLogs = function (page) {
    var list = document.getElementById('auditList');
    if (!list) return;
    if (page) auditPage = page;
    var seq = ++auditSeq;
    var q = auditFilterParams();
    q.push('page=' + auditPage, 'pageSize=20');
    api('/api/admin/audit-logs?' + q.join('&'), 'GET').then(function (r) {
      if (seq !== auditSeq) return;
      var pager = document.getElementById('auditPager');
      if (!r.ok) {
        list.innerHTML = '<div class="sub-empty">审计日志加载失败：' + esc(r.data.message || '请重试') + '</div>';
        if (pager) pager.style.display = 'none';
        return;
      }
      var d = r.data || {}, items = d.items || [], total = d.total || 0;
      auditPage = d.page || auditPage;
      auditPageMax = d.totalPages || Math.max(1, Math.ceil(total / (d.pageSize || 20)));
      if (!items.length) {
        list.innerHTML = '<div class="sub-empty">' +
          (auditFilterParams().length ? '没有符合筛选条件的审计记录，换个条件试试。' : '暂无审计记录，管理端写操作会记录在这里。') +
          '</div>';
      } else {
        var rows = items.map(function (it) {
          var target = (it.targetType || '') + (it.targetId ? ' #' + it.targetId : '');
          var detail = typeof it.detail === 'string' ? it.detail
            : (it.detail ? JSON.stringify(it.detail) : '');
          return '<tr>' +
            '<td style="white-space:nowrap">' + esc(fmtHistoryTime(it.createdAt)) + '</td>' +
            '<td>' + esc(it.actor || (it.actorId ? '#' + it.actorId : '—')) + '</td>' +
            '<td><span class="badge manual">' + esc(it.action || '—') + '</span></td>' +
            '<td style="white-space:nowrap">' + esc(target || '—') + '</td>' +
            '<td class="audit-detail"' + (detail ? ' title="' + esc(detail) + '"' : '') + '>' +
              (detail ? esc(detail) : '—') + '</td>' +
            '<td style="white-space:nowrap">' + esc(it.ip || '—') + '</td>' +
            '</tr>';
        }).join('');
        list.innerHTML = '<div class="table-scroll"><table class="grid check-grid audit-grid">' +
          '<colgroup><col style="width:150px"><col style="width:120px"><col style="width:150px">' +
          '<col style="width:130px"><col><col style="width:130px"></colgroup>' +
          '<thead><tr><th>时间</th><th>操作者</th><th>动作</th><th>对象</th><th>详情</th><th>IP</th></tr></thead>' +
          '<tbody>' + rows + '</tbody></table></div>';
      }
      if (pager) {
        pager.style.display = total > 0 ? '' : 'none';
        document.getElementById('auditPageInfo').textContent = auditPage + ' / ' + auditPageMax + '（' + total + ' 条）';
        document.getElementById('auditPrev').disabled = auditPage <= 1;
        document.getElementById('auditNext').disabled = auditPage >= auditPageMax;
      }
    }).catch(function () {
      if (seq !== auditSeq) return;
      list.innerHTML = '<div class="sub-empty">审计日志加载失败，请重试。</div>';
    });
  };
  window.exportAuditLogs = function () {
    var q = auditFilterParams();
    // Plain navigation download: cookie auth rides along, and a 400
    // (over the row cap) comes back as JSON the browser shows — check
    // first via fetch so the cap message lands as a flash instead.
    fetch('/api/admin/audit-logs/export' + (q.length ? '?' + q.join('&') : ''), { credentials: 'same-origin' })
      .then(function (resp) {
        if (!resp.ok) {
          return resp.json().catch(function () { return {}; }).then(function (d) {
            flash(d.message || '导出失败，请重试', true);
          });
        }
        var name = 'audit-log.csv';
        var cd = resp.headers.get('Content-Disposition') || '';
        var m = cd.match(/filename="([^"]+)"/);
        if (m) name = m[1];
        return resp.blob().then(function (blob) {
          var a = document.createElement('a');
          a.href = URL.createObjectURL(blob);
          a.download = name;
          document.body.appendChild(a);
          a.click();
          a.remove();
          setTimeout(function () { URL.revokeObjectURL(a.href); }, 4000);
          flash('审计日志已导出');
        });
      }).catch(function () { flash('导出失败，请重试', true); });
  };
  window.auditPagerPrev = function () { if (auditPage > 1) loadAuditLogs(auditPage - 1); };
  window.auditPagerNext = function () { if (auditPage < auditPageMax) loadAuditLogs(auditPage + 1); };
  window.resetAuditFilters = function () {
    ['auditActor', 'auditAction', 'auditFrom', 'auditTo'].forEach(function (id) {
      var e = document.getElementById(id);
      if (e) e.value = '';
    });
    loadAuditLogs(1);
  };
  function loadAuditFilters() {
    api('/api/admin/audit-logs/filters', 'GET').then(function (r) {
      if (!r.ok) return; // dropdowns keep 全部; the list itself reports errors
      var d = r.data || {};
      [['auditActor', d.actors], ['auditAction', d.actions]].forEach(function (pair) {
        var sel = document.getElementById(pair[0]);
        if (!sel || !pair[1]) return;
        var cur = sel.value;
        sel.innerHTML = '<option value="">' + (pair[0] === 'auditActor' ? '全部操作者' : '全部动作') + '</option>' +
          pair[1].map(function (v) { return '<option value="' + esc(v) + '">' + esc(v) + '</option>'; }).join('');
        sel.value = cur;
      });
    }).catch(function () {});
  }
  if (document.getElementById('auditList')) {
    var initAudit = function () {
      loadAuditFilters();
      loadAuditLogs(1);
    };
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', initAudit);
    else initAudit();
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
    if (pane === 'checks') {
      loadCheckTasks();
      if (!checks.getAttribute('data-loaded')) {
        checks.setAttribute('data-loaded', '1');
        loadCheckSettings();
        loadChecks(1);
        pollCheckStatus();
      } else {
        // 每次切回都重拉：计数（含灰链条数与按钮禁用态）只在 renderChecks
        // 更新，定时检测/别的页签造成的变化否则会一直过期。
        loadChecks(checkPage);
      }
    }
  };

  function updateCheckScheduleHint() {
    var hint = document.getElementById('checkScheduleHint');
    if (!hint) return;
    hint.textContent = checkSettingsDirty ? '有未保存的更改' : checkScheduleHintText;
  }
  // 定时检测关闭时，周期与两个复选框无意义，置灰禁用；任一改动只标记未保存，不自动保存。
  function syncCheckSettingsUI() {
    var enabled = (document.getElementById('checkEnabled') || {}).value === '1';
    var iv = document.getElementById('checkInterval');
    var nt = document.getElementById('checkNotify');
    var ai = document.getElementById('checkAiAuto');
    if (iv) iv.disabled = !enabled;
    if (nt) nt.disabled = !enabled;
    if (ai) ai.disabled = !enabled;
  }
  window.checkSettingsChanged = function () {
    checkSettingsDirty = true;
    syncCheckSettingsUI();
    updateCheckScheduleHint();
  };

  window.loadCheckSettings = function () {
    if (!document.getElementById('checkEnabled')) return;
    api('/api/admin/checks/settings', 'GET').then(function (r) {
      if (!r.ok) { flash(r.data.message || '读取检测设置失败', true); return; }
      var s = r.data || {};
      checkSettingsDirty = false;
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
      checkScheduleHintText = parts.join(' · ');
      updateCheckScheduleHint();
      syncCheckSettingsUI();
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
      checkSettingsDirty = false;
      flash('检测设置已保存');
      loadCheckSettings();
    }).catch(function () { btn.disabled = false; btn.textContent = t0; flash('保存失败', true); });
  };

  // 勾选以 checkSel 持久映射为准：翻页后复选框仍勾着，批量操作也必须包含跨页勾选的行，
  // 不能只读当前页 DOM（旧的 checkSelectedIds 就是这么丢勾选的）。
  function checkSelectedIds() {
    return checkSel.ids();
  }
  function refreshCheckSel() {
    var groups = document.querySelectorAll('#checkList .check-group');
    for (var g = 0; g < groups.length; g++) {
      syncTriState(groups[g].querySelector('.check-group-all'), groups[g].querySelectorAll('.check-row'));
    }
    var n = checkSelectedIds().length;
    var selBtn = document.getElementById('checkRunSelBtn');
    if (selBtn) {
      selBtn.textContent = n ? '检测选中（' + n + '）' : '检测选中';
    }
    var clearBtn = document.getElementById('checkClearSelBtn');
    if (clearBtn) clearBtn.disabled = !n;
    // 批量人工标记：无勾选禁用、带勾选数，口径同「检测选中/清除勾选」；
    // 一笔标记在途时两颗一起禁用（manualOkBusy）。
    var mokBtn = document.getElementById('checkBatchManualOkBtn');
    if (mokBtn) {
      mokBtn.disabled = !n || manualOkBusy;
      mokBtn.textContent = n ? '批量标记可用（' + n + '）' : '批量标记可用';
    }
    var mokOffBtn = document.getElementById('checkBatchManualOkOffBtn');
    if (mokOffBtn) {
      mokOffBtn.disabled = !n || manualOkBusy;
      mokOffBtn.textContent = n ? '批量取消标记（' + n + '）' : '批量取消标记';
    }
  }
  window.toggleCheckGroup = function (el) {
    var group = el.closest('.check-group');
    if (!group) return;
    checkSel.toggleAll(group.querySelectorAll('.check-row'), el.checked);
    refreshCheckSel();
  };

  window.loadChecks = function (page) {
    var list = document.getElementById('checkList');
    if (!list) return;
    checkPage = Math.max(1, page || 1);
    var st = (document.getElementById('checkFilter') || {}).value || '';
    var q = (document.getElementById('checkSearch') || {}).value || '';
    var lib = (document.getElementById('checkLibrary') || {}).value || '';
    // 换筛选/换库/改搜索词即清空勾选（见 makePageSel 语义注释）：旧勾选属于
    // 另一组筛选结果；翻页不走这里，签名不变所以勾选保留。
    var sig = st + '|' + q.trim() + '|' + lib;
    if (checkSel.clearIfFilterChanged(sig)) clearCheckSel();
    // 有搜索词或状态筛选时强制平铺分页：分组预览每组只展示前 20 条，会漏掉匹配行，也没有分页。
    // P3-12: 状态筛选同样强制平铺，与搜索/选库一致。
    var grouped = (lib || q.trim() || st) ? '0' : '1';
    api('/api/admin/checks?status=' + encodeURIComponent(st) + '&q=' + encodeURIComponent(q.trim()) +
        '&libraryId=' + encodeURIComponent(lib) + '&grouped=' + grouped +
        '&page=' + checkPage + '&pageSize=50', 'GET').then(function (r) {
      if (!r.ok) { list.innerHTML = '<div class="sub-empty">加载失败：' + esc(r.data.message || '未知错误') + '</div>'; return; }
      renderChecks(r.data || {});
    }).catch(function () { list.innerHTML = '<div class="sub-empty">加载失败：网络异常</div>'; });
  };
  // NOTE: same trap as the tasks pager (see taskPagerPrev/Next): checkPage is an
  // IIFE-local var, so the template's inline onclick handlers cannot read it.
  // The pager buttons call these two globals, not loadChecks(checkPage±1),
  // which threw ReferenceError on click.
  window.checkPagerPrev = function () { window.loadChecks(checkPage - 1); };
  window.checkPagerNext = function () { window.loadChecks(checkPage + 1); };
  // 搜索防抖输入即搜（识别任务 Tab 同款 400ms），保留回车立即搜。
  window.checkSearchInput = function () {
    if (checkSearchTimer) clearTimeout(checkSearchTimer);
    checkSearchTimer = setTimeout(function () { window.loadChecks(1); }, 400);
  };
  // 统计 chip 点选即筛选（点“共 N 条”清筛选），回到第 1 页。
  window.checkFilterChip = function (st) {
    var sel = document.getElementById('checkFilter');
    if (sel) sel.value = st;
    loadChecks(1);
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
    checkCountsTotal = counts.total || 0;
    checkCountsFailed = counts.failed || 0;
    checkCountsGrey = counts.autohidden || 0;
    var greyBtn = document.getElementById('checkRunGreyBtn');
    if (greyBtn) {
      greyBtn.textContent = '重检灰链（' + checkCountsGrey + '）';
      greyBtn.disabled = checkCountsGrey === 0;
    }
    // 统计 chip：全局计数 + 占比，点选即筛选；不支持仅在 >0 时出现。
    var summary = document.getElementById('checkSummary');
    if (summary) {
      var tot = checkCountsTotal;
      var cur = (document.getElementById('checkFilter') || {}).value || '';
      var chip = function (st, label, n) {
        var pct = tot > 0 ? '（' + (n * 100 / tot).toFixed(1) + '%）' : '';
        return '<button type="button" class="check-stat' + (cur === st ? ' on' : '') +
          '" onclick="checkFilterChip(\'' + st + '\')">' + label + ' ' + n + pct + '</button>';
      };
      // chip 是全局计数（点选即筛选），分页器是筛选后总数：筛选态下补一句
      // “当前筛选 N 条”，避免两组数并存被当成统计 bug。
      var fLib = (document.getElementById('checkLibrary') || {}).value || '';
      var fQ = (document.getElementById('checkSearch') || {}).value || '';
      var filteredNote = (cur || fLib || fQ.trim())
        ? '<span class="hint">当前筛选 ' + total + ' 条</span>' : '';
      summary.innerHTML =
        '<button type="button" class="check-stat' + (cur === '' ? ' on' : '') +
          '" onclick="checkFilterChip(\'\')">共 ' + tot + ' 条</button>' +
        chip('ok', '有效', counts.ok || 0) +
        chip('failed', '异常', counts.failed || 0) +
        chip('unchecked', '未检测', counts.unchecked || 0) +
        ((counts.unsupported || 0) ? chip('unsupported', '不支持', counts.unsupported) : '') +
        ((counts.contentChanged || 0) ? chip('contentChanged', '内容已变', counts.contentChanged) : '') +
        ((counts.browserFailed || 0) ? '<span class="hint" title="浏览器弱结论不覆盖服务端判定、不驱动自动隐藏">异常中含浏览器判定 ' + counts.browserFailed + ' 条</span>' : '') +
        filteredNote;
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
      var groupFailed = group.failed || 0, groupUnchecked = group.unchecked || 0, groupUnsupported = group.unsupported || 0;
      var rows = groupItems.map(function (it) {
        var ai = it.ai ? '<div class="check-ai" title="' + esc(it.ai) + '">AI：' + esc(it.ai) + '</div>' : '';
        var err = it.error ? '<div class="check-err">' + esc(it.error) + '</div>' : '';
        var latency = it.latencyMs ? (it.latencyMs + ' ms') : '';
        var httpCode = it.http ? String(it.http) : '';
        var canAnalyze = it.status && it.status !== 'ok' && it.status !== 'unsupported' && it.status !== '';
        var manualOk = !!it.manualOkAt;
        return '<tr>' +
          '<td class="task-check-cell"><input type="checkbox" class="check-row" value="' + it.id + '"' +
            (checkSel.has(it.id) ? ' checked' : '') + '></td>' +
          '<td><div class="task-preview-title">' + esc(it.title || '（无标题）') + '</div>' +
            '<a class="check-url" href="' + esc(it.url) + '" target="_blank" rel="noopener noreferrer" title="' + esc(it.url) + '">' + esc(it.url) + '</a>' +
            ai + err + '</td>' +
           '<td>' + checkBadge(it.status, it.statusLabel) + manualOkBadge(it) + contentChangedBadge(it) +
            (it.source === 'browser' ? ' <span class="badge check-src-browser" title="最近一次由浏览器检测（看不到 HTTP 状态码）">浏览器</span>' : '') +
            ((it.autoHiddenAt || it.autoHidden) ? ' <span class="badge auto-hidden" title="因多次服务端检测失效已被自动隐藏，前台不展示；服务端重检探活或手动取消隐藏可恢复">自动隐藏</span>' : '') + '</td>' +
          '<td style="white-space:nowrap">' + (httpCode ? 'HTTP ' + httpCode : '') + (latency ? '<br>' + latency : '') + '</td>' +
          '<td style="white-space:nowrap">' + esc(fmtCheckTime(it.checkedAt) || '—') + '</td>' +
          '<td class="row-actions">' +
            '<button onclick="runCheckOne(' + it.id + ')" title="只检测这一条">检测</button>' +
            '<button onclick="openCheckHistory(' + it.id + ',\'' + escJs(it.title || '') + '\')" title="查看这条链接的检测记录（保留 90 天）">历史</button>' +
            '<button onclick="analyzeCheckOne(' + it.id + ')"' + (canAnalyze ? '' : ' disabled') +
              (it.ai ? ' class="ai-done"' : '') +
              ' title="' + (it.ai ? '已有 AI 分析，点击重新分析' : (canAnalyze ? '让 AI 分析异常原因并给出建议' : '仅异常行可分析')) + '">AI</button>' +
            // id 是后端整数、布尔是字面量，onclick 无字符串插值（同检测/AI 按钮口径）。
            (it.contentChangedAt ? '<button onclick="confirmContentChange(' + it.id + ',this)" title="确认内容变更无误，清除标记并更新基线">确认无误</button>' : '') +
            '<button onclick="setManualOk(' + it.id + ',' + (manualOk ? 'false' : 'true') + ',this)"' +
              ' title="' + (manualOk ? '取消人工可用标记，恢复以检测结果为准' : '检测误判时人工标记为可用，标记后检测结果不再改变状态') + '">' +
              (manualOk ? '取消标记' : '标记可用') + '</button>' +
          '</td>' +
        '</tr>';
      }).join('');
      var more = grouped && group.libraryId && groupTotal > groupItems.length
        ? '<button class="check-group-open" onclick="checkLibraryView(' + group.libraryId + ')">查看该库全部</button>' : '';
      return '<section class="check-group">' +
        '<div class="check-group-head">' +
          '<div class="check-group-title"><label><input type="checkbox" class="check-group-all" onchange="toggleCheckGroup(this)">' +
            '<strong>' + esc(group.libraryName || '未分配发布库') + '</strong></label>' +
            '<span class="check-group-stats">共 ' + groupTotal + ' 条 · 异常 ' + groupFailed + ' · 未检测 ' + groupUnchecked + (groupUnsupported ? ' · 不支持 ' + groupUnsupported : '') + '</span>' +
          '</div>' + more +
        '</div>' +
        '<div class="table-scroll"><table class="grid check-grid">' +
          // 状态列要并排状态徽记+人工可用徽记，操作列四颗按钮同排，故各放宽一档。
          '<colgroup><col style="width:30px"><col><col style="width:148px"><col style="width:92px"><col style="width:118px"><col style="width:216px"></colgroup>' +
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
      checkSel.set(e.target.value, e.target.checked);
      refreshCheckSel();
    }
  });

  // 检测提交现在进队列，不再 409：运行中也可以继续提交新任务（排队等待），
  // 所以运行态只禁用 AI 分析按钮（结果在检测中会变），三个提交按钮保持可用。
  function setCheckAnalyzeBtn(disabled) {
    var b = document.getElementById('checkAnalyzeBtn');
    if (b) b.disabled = disabled;
  }
  function fmtCheckElapsed(startedAt) {
    if (!startedAt) return '';
    var s = Math.max(0, Math.floor((Date.now() - new Date(startedAt).getTime()) / 1000));
    if (s < 60) return s + ' 秒';
    return Math.floor(s / 60) + ' 分 ' + (s % 60) + ' 秒';
  }
  function startCheckPolling() {
    checkHadRun = true;
    if (checkPollTimer) { clearTimeout(checkPollTimer); checkPollTimer = null; }
    pollCheckStatus();
  }
  window.pollCheckStatus = function () {
    if (!document.getElementById('checkProgress')) return;
    api('/api/admin/checks/status', 'GET').then(function (r) {
      // 轮询不要因一次失败就彻底停掉：空闲时放慢到 10s 一次，服务器恢复
      // 后能自己续上；页面已切走时下一次调用会在入口处直接返回。
      if (!r.ok) { checkPollTimer = setTimeout(pollCheckStatus, 10000); return; }
      var s = r.data || {};
      var box = document.getElementById('checkProgress');
      var queue = s.queue || [];
      if (s.running) {
        // A job may have been started from 发布管理 or another tab. Observe it here
        // too, so the list reloads when it finishes instead of keeping a stale page.
        checkHadRun = true;
        setCheckAnalyzeBtn(true);
        box.style.display = '';
        var pct = s.total > 0 ? Math.min(100, Math.round(s.done * 100 / s.total)) : 0;
        document.getElementById('checkBar').style.width = pct + '%';
        // 已用时间与速度来自状态接口已有的 startedAt；跑满 5 秒后才给预计剩余，避免早期抖动。
        var extra = '';
        if (s.startedAt) {
          var elapsed = Math.max(0, (Date.now() - new Date(s.startedAt).getTime()) / 1000);
          var rate = elapsed > 0 ? (s.done || 0) / elapsed : 0;
          extra = ' · 已用 ' + fmtCheckElapsed(s.startedAt);
          if (rate > 0 && s.total > (s.done || 0) && elapsed >= 5) {
            var remain = Math.round((s.total - (s.done || 0)) / rate);
            extra += ' · 约 ' + rate.toFixed(1) + ' 条/秒 · 预计剩余约 ' +
              (remain < 60 ? remain + ' 秒' : Math.ceil(remain / 60) + ' 分');
          }
        }
        document.getElementById('checkProgressText').textContent =
          '检测中 ' + (s.done || 0) + '/' + (s.total || 0) + ' · 有效 ' + (s.ok || 0) + ' · 异常 ' + (s.failed || 0) + extra;
        if (!syncCheckTaskRows(queue)) loadCheckTasks();
        checkPollTimer = setTimeout(pollCheckStatus, 1500);
        return;
      }
      box.style.display = 'none';
      setCheckAnalyzeBtn(false);
      if (!syncCheckTaskRows(queue)) loadCheckTasks();
      // 同一个终态任务只报一次（taskId 是最近终态任务的 id）：恢复已暂停任务
      // 等操作会重启轮询，不能把之前已报过的完成又闪一遍。
      if (s.finishedAt && checkHadRun && s.taskId && s.taskId !== checkLastFinishedId) {
        checkLastFinishedId = s.taskId;
        checkHadRun = false;
        flash(s.message || '检测完成');
        clearCheckSel();
        loadChecks(checkPage);
        loadCheckSettings();
        loadCheckTasks(); // 在轮询间隔内开始并跑完的任务不在活动队列里，
        // 不重拉任务列表它永远看不到（syncCheckTaskRows 只同步活动行）。
      }
      // 排队中 / 已暂停的任务仍在队列里：保持 1.5s 轮询节奏；队列空了也
      // 不要彻底停轮询——定时任务、别的页签或 API 随时可能提交新任务，
      // 停了就看不到它们。空闲时放慢到 10s 一次，有任务时恢复 1.5s。
      checkPollTimer = setTimeout(pollCheckStatus, queue.length ? 1500 : 10000);
    }).catch(function () { checkPollTimer = setTimeout(pollCheckStatus, 10000); });
  };

  // ---------- 检测任务列表 ----------
  // 列表来自 GET /api/admin/checks/tasks（第 1 页 20 条，含终态任务）；
  // 活动行的进度由 pollCheckStatus 的 queue 字段就地同步（同一 1.5s 节奏，
  // 不另起轮询），行集合变化时才整表重拉。
  function checkTaskScopeLabel(scope) {
    if (scope === 'selected') return '选中链接';
    if (scope === 'failed') return '异常链接';
    if (scope === 'autohidden') return '灰链';
    return '全部链接';
  }
  function checkTaskSourceLabel(source) {
    return source === 'browser' ? '本地浏览器' : '服务器';
  }
  // 任务状态中英文映射（JS 版）。Go 版在 check_tasks.go:460
  // （checkTaskStatusLabel），两处需同步改：新增/改名状态时两边一起改。
  function checkTaskStatusLabel(status) {
    if (status === 'queued') return '排队中';
    if (status === 'running') return '运行中';
    if (status === 'paused') return '已暂停';
    if (status === 'done') return '已完成';
    if (status === 'stopped') return '已停止';
    if (status === 'cancelled') return '已取消';
    if (status === 'failed') return '失败';
    return status || '';
  }
  function checkTaskActions(t) {
    if (t.status === 'running') {
      return '<button onclick="checkTaskPause(' + t.id + ')">暂停</button>' +
        '<button onclick="checkTaskStop(' + t.id + ')">停止</button>';
    }
    if (t.status === 'paused') {
      return '<button onclick="checkTaskResume(' + t.id + ')">继续</button>' +
        '<button onclick="checkTaskStop(' + t.id + ')">停止</button>';
    }
    if (t.status === 'queued') {
      return '<button onclick="checkTaskCancel(' + t.id + ')">取消</button>';
    }
    return '';
  }
  function checkTaskRowHtml(t) {
    var pct = t.total > 0 ? Math.min(100, Math.round(t.done * 100 / t.total)) : 0;
    var pos = (t.status === 'queued' || t.status === 'paused') && (t.queuePosition || 0) > 0
      ? '排队第 ' + t.queuePosition + ' 位' : '';
    return '<div class="check-task-row" id="checkTaskRow-' + t.id + '" data-task-id="' + t.id + '" data-status="' + esc(t.status || '') + '">' +
      '<div class="check-task-meta">' +
        '<span class="check-task-id">#' + t.id + '</span>' +
        '<span class="badge check-task-' + esc(t.status || '') + ' check-task-status">' + esc(checkTaskStatusLabel(t.status)) + '</span>' +
        '<span>' + esc(checkTaskScopeLabel(t.scope)) + ' · ' + esc(checkTaskSourceLabel(t.source)) + '</span>' +
        '<span class="check-task-pos">' + esc(pos) + '</span>' +
        '<span>' + esc(fmtCheckTime(t.createdAt) || '') + '</span>' +
      '</div>' +
      '<div class="check-task-prog">' +
        '<div class="check-bar"><i class="check-task-bar" style="width:' + pct + '%"></i></div>' +
        '<span class="check-task-counts">' + (t.done || 0) + '/' + (t.total || 0) + ' · 有效 ' + (t.ok || 0) + ' · 异常 ' + (t.failed || 0) + '</span>' +
      '</div>' +
      '<div class="check-task-actions">' + checkTaskActions(t) + '</div>' +
      (t.message ? '<div class="check-task-msg">' + esc(t.message) + '</div>' : '') +
    '</div>';
  }
  // 就地更新活动行（进度/状态/按钮），不整表重渲染，避免 1.5s 一刷打断
  // 正在点的按钮。集合不一致时返回 false，调用方再整表拉一次：队列里
  // 有表里没有的行（别处提交的新任务），或表里的活动行已不在队列（已
  // 终态）——整表重拉同时刷新表头计数（共 N 个任务），只插行会让它滞后。
  function syncCheckTaskRows(queue) {
    var list = document.getElementById('checkTaskList');
    if (!list) return true;
    queue = queue || [];
    var seen = {};
    for (var i = 0; i < queue.length; i++) {
      var t = queue[i];
      seen[t.id] = true;
      var row = document.getElementById('checkTaskRow-' + t.id);
      if (!row) {
        // 队列里有、DOM 里没有的行（别的页签/API 新提交的任务）：不要只插
        // 行——表头计数（共 N 个任务）只在整表渲染时刷新，插行会让它滞后；
        // 返回 false 让调用方整表重拉，一次请求同时补行和计数。
        return false;
      }
      updateCheckTaskRow(row, t);
    }
    var rows = list.querySelectorAll('.check-task-row');
    for (var j = 0; j < rows.length; j++) {
      var id = Number(rows[j].getAttribute('data-task-id'));
      var st = rows[j].getAttribute('data-status');
      if ((st === 'queued' || st === 'running' || st === 'paused') && !seen[id]) return false;
    }
    return true;
  }
  function updateCheckTaskRow(row, t) {
    var oldStatus = row.getAttribute('data-status');
    row.setAttribute('data-status', t.status || '');
    var badge = row.querySelector('.check-task-status');
    if (badge) {
      badge.textContent = checkTaskStatusLabel(t.status);
      badge.className = 'badge check-task-' + (t.status || '') + ' check-task-status';
    }
    var bar = row.querySelector('.check-task-bar');
    if (bar) bar.style.width = (t.total > 0 ? Math.min(100, Math.round(t.done * 100 / t.total)) : 0) + '%';
    var counts = row.querySelector('.check-task-counts');
    if (counts) counts.textContent = (t.done || 0) + '/' + (t.total || 0) + ' · 有效 ' + (t.ok || 0) + ' · 异常 ' + (t.failed || 0);
    var pos = row.querySelector('.check-task-pos');
    if (pos) {
      pos.textContent = (t.status === 'queued' || t.status === 'paused') && (t.queuePosition || 0) > 0
        ? '排队第 ' + t.queuePosition + ' 位' : '';
    }
    var msg = row.querySelector('.check-task-msg');
    if (msg) {
      if (t.message) msg.textContent = t.message;
      else msg.remove();
    } else if (t.message) {
      var div = document.createElement('div');
      div.className = 'check-task-msg';
      div.textContent = t.message;
      row.appendChild(div);
    }
    if (oldStatus !== t.status) {
      var acts = row.querySelector('.check-task-actions');
      if (acts) acts.innerHTML = checkTaskActions(t);
    }
  }
  function renderCheckTasks(d) {
    var list = document.getElementById('checkTaskList');
    if (!list) return;
    var items = d.items || [], counts = d.counts || {};
    var countsEl = document.getElementById('checkTaskCounts');
    if (countsEl) {
      countsEl.textContent = '共 ' + (d.total || 0) + ' 个任务' +
        ' · 排队中 ' + (counts.queued || 0) +
        ' · 运行中 ' + (counts.running || 0) +
        ' · 已暂停 ' + (counts.paused || 0) +
        ' · 已完成 ' + (counts.done || 0);
    }
    if (!items.length) {
      list.innerHTML = '<div class="sub-empty">暂无检测任务</div>';
      return;
    }
    list.innerHTML = items.map(checkTaskRowHtml).join('');
    if ((d.total || 0) > items.length) {
      list.innerHTML += '<div class="check-task-more hint">仅显示前 ' + items.length + ' 个（活动任务优先、最新在前）</div>';
    }
  }
  // 检测任务列表放在弹窗里：卡片右上角“任务列表”按钮打开，× / 关闭按钮
  // 合上。收起时轮询照常跑；提交新检测后自动打开弹窗，让新任务可见。
  window.openCheckTaskModal = function () {
    var m = document.getElementById('checkTaskModal');
    if (!m) return;
    m.style.display = 'flex';
    loadCheckTasks();
  };
  window.loadCheckTasks = function () {
    var list = document.getElementById('checkTaskList');
    if (!list) return;
    api('/api/admin/checks/tasks?page=1&pageSize=20', 'GET').then(function (r) {
      if (!r.ok) { list.innerHTML = '<div class="sub-empty">加载失败：' + esc(r.data.message || '未知错误') + '</div>'; return; }
      renderCheckTasks(r.data || {});
    }).catch(function () { list.innerHTML = '<div class="sub-empty">加载失败：网络异常</div>'; });
  };
  // 任务控制：非法转态后端会 400，把原因提示出来而不是静默失败。
  // 轮询在队列非空时本就保持运行，不用在这里重启（恢复已暂停任务时队列
  // 非空，下一轮 tick 就会同步新状态）。
  function checkTaskControl(id, action, okText) {
    api('/api/admin/checks/tasks/' + id + '/' + action, 'POST').then(function (r) {
      if (!r.ok) { flash(r.data.message || '操作失败', true); return; }
      flash(okText);
      loadCheckTasks();
    });
  }
  window.checkTaskPause = function (id) { checkTaskControl(id, 'pause', '任务已暂停'); };
  window.checkTaskResume = function (id) { checkTaskControl(id, 'resume', '任务已继续'); };
  window.checkTaskStop = function (id) { checkTaskControl(id, 'stop', '任务已停止'); };
  window.checkTaskCancel = function (id) { checkTaskControl(id, 'cancel', '任务已取消'); };

  window.runChecks = function (scope) {
    var body = { scope: scope };
    // 提交进队列：后端始终 200 返回任务（含排队位置），不再 409。排队中的
    // 任务也在任务列表里可见；提交后立即拉一次列表并开始轮询。
    var start = function (source) {
      body.source = source || 'server';
      api('/api/admin/checks/run', 'POST', body).then(function (r) {
        if (!r.ok) { flash(r.data.message || '启动检测失败', true); return; }
        var t = r.data || {};
        if (t.deduplicated) {
          flash('已有相同检测任务在进行中（已检测 ' + (t.done || 0) + '/' + (t.total || 0) + ' 条），未重复创建');
        } else if (t.status === 'queued' && (t.queuePosition || 0) > 1) {
          flash('已提交检测任务，排队第 ' + t.queuePosition + ' 位，共 ' + (t.total || 0) + ' 条');
        } else {
          flash('已开始检测 ' + (t.total || 0) + ' 条');
        }
        loadCheckTasks();
        openCheckTaskModal(); // 新任务进队列后自动打开弹窗，否则看不到它
        startCheckPolling();
      });
    };
    if (scope === 'selected') {
      var ids = checkSelectedIds();
      if (!ids.length) { flash('请先勾选要检测的链接', true); return; }
      if (ids.length > 500) {
        // 后端对超限是显式 400：确认后只发前 500 条（与 1A 选择器的
        // first(n) 做法一致），其余的需再勾选跑下一轮。
        body.ids = checkSel.first(500);
        askCheckRun('检测选中', checkSel.overLimitText(ids.length, 500, '条', '检测') + '如选本地浏览器源：浏览器结论不覆盖服务端判定、不恢复灰链，也不驱动自动隐藏。', start);
        return;
      }
      body.ids = ids;
      askCheckRun('检测选中', '将检测选中的 ' + ids.length + ' 条链接。如选本地浏览器源：浏览器结论不覆盖服务端判定、不恢复灰链，也不驱动自动隐藏。继续？', start);
      return;
    }
    if (scope === 'all') {
      askCheckRun('检测全部', '共 ' + checkCountsTotal + ' 条链接。任务会多轮连续跑，直到全部跑完或手动停止（每轮最多 500 条，优先最久未检测）；如已有相同任务在运行，将直接定位到该任务，不会重复创建。继续？', start);
      return;
    }
    if (scope === 'failed') {
      askCheckRun('重检失败项', '当前异常 ' + checkCountsFailed + ' 条。任务会重检全部异常链接（每轮最多 500 条，优先最早检测的异常），多轮连续跑直到跑完或手动停止；如已有相同任务在运行，将直接定位到该任务，不会重复创建。继续？', start);
      return;
    }
    if (scope === 'autohidden') {
      // 服务端复核固定：灰链是服务端判定的，浏览器结论覆盖不了、恢复不了。
      askCheckRun('重检灰链', '当前自动隐藏的灰链 ' + checkCountsGrey + ' 条（全部发布库）。任务会用服务器逐条重检（每轮最多 500 条，隐藏最久的优先），探活的自动恢复可见，仍失败的继续隐藏；手动隐藏的链接不在内。如已有相同任务在运行，将直接定位到该任务，不会重复创建。继续？', start, 'server');
      return;
    }
    start();
  };
  window.runChecksSelected = function () { window.runChecks('selected'); };
  function resetStandaloneCheck(btn) {
    if (!btn) return;
    btn.disabled = false;
    btn.textContent = btn.getAttribute('data-label') || '检测';
  }
  function pollStandaloneCheck(btn, taskId) {
    api('/api/admin/checks/status', 'GET').then(function (r) {
      if (!r.ok) { resetStandaloneCheck(btn); flash('读取检测状态失败，请到任务中心查看', true); return; }
      var s = r.data || {};
      // 只等自己的任务：自己的 id 仍在队列里（queued），或当前正在跑的
      // 就是自己的任务（s.taskId === taskId && s.running）；别的任务在跑
      // 不应拖住这颗按钮（审查 B P2-2）。
      var queued = false;
      var q = s.queue || [];
      for (var i = 0; i < q.length; i++) if (q[i].id === taskId) queued = true;
      if (queued || (s.taskId === taskId && s.running)) { setTimeout(function () { pollStandaloneCheck(btn, taskId); }, 1200); return; }
      resetStandaloneCheck(btn);
      // 退出时只闪固定文案，不用最近终态任务的 message，避免闪到别的
      // 任务的完成文案（审查 A P3-10）。
      if (btn) reloadSoon('检测完成', 700);
      else flash('检测完成');
    }).catch(function () {
      resetStandaloneCheck(btn);
      flash('检测已在后台执行，请稍后到任务中心查看结果');
    });
  }
  window.runCheckOne = function (id, btn) {
    // 单条检测也走队列：已有任务在运行时不再挡住（旧的 checkRunning 守卫
    // 会直接拒绝），而是正常提交进队列，等前面的跑完。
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
      if (document.getElementById('checkProgress')) { loadCheckTasks(); startCheckPolling(); return; }
      flash('已开始检测这条链接');
      pollStandaloneCheck(btn, r.data && r.data.id);
    }).catch(function () {
      resetStandaloneCheck(btn);
      flash('启动检测失败', true);
    });
  };
  // 顶部进度条的按钮实际是“停止正在跑的任务”（后端 handleCancelChecks
  // 是旧页面的兼容别名，调 stopCheckTask），按钮文案已改为“停止”；
  // 失败时按 r.ok 分支提示原因，不再静默（审查 A P3-6）。
  window.cancelChecks = function () {
    flash('正在停止…');
    api('/api/admin/checks/cancel', 'POST').then(function (r) {
      if (!r.ok) { flash(r.data.message || '停止失败', true); return; }
      flash('已停止检测');
      pollCheckStatus();
    }).catch(function () { flash('停止失败：网络异常', true); });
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
    if (ids.length > 20) {
      btnText = '已选 ' + ids.length + ' 条，AI 分析每轮最多分析前 20 条（按编号顺序），其余 ' + (ids.length - 20) + ' 条本次不分析。继续？';
    }
    ask('AI 分析异常', btnText, 'confirm', '', function () {
      api('/api/admin/checks/analyze', 'POST', body).then(function (r) {
        if (!r.ok) { flash(r.data.message || 'AI 分析失败', true); return; }
        flash(r.data.message || 'AI 分析完成');
        loadChecks(checkPage);
      });
    });
  };

  // ---------- 人工可用标记 ----------
  // 检测误判（如站点拦截探针）时把链接钉为可用：标记后检测结果不再
  // 改变状态。单条与批量共用 manualOkBusy 在途守卫；成功后重拉当前页
  // 列表，renderChecks 一并刷新统计 chip 与灰链计数。
  window.setManualOk = function (id, on, btn) {
    if (manualOkBusy || (btn && btn.disabled)) return;
    manualOkBusy = true;
    if (btn) btn.disabled = true;
    refreshCheckSel();
    var done = function () {
      manualOkBusy = false;
      if (btn) btn.disabled = false;
      refreshCheckSel();
    };
    api('/api/admin/links/' + id + '/manual-ok', 'POST', { manualOk: !!on }).then(function (r) {
      done();
      if (!r.ok) { flash(r.data.message || '操作失败', true); return; }
      flash(on ? '已标记为人工可用，检测结果不再改变其状态' : '已取消人工可用标记，恢复以检测结果为准');
      loadChecks(checkPage);
    }).catch(function () { done(); flash('操作失败，请重试', true); });
  };
  window.batchManualOk = function (on) {
    if (manualOkBusy) return;
    var ids = checkSelectedIds();
    if (!ids.length) { flash('请先勾选要' + (on ? '标记' : '取消标记') + '的链接', true); return; }
    // 后端批量上限 1000 条、超限直接 400：同「检测选中」口径先确认，
    // 确认后只发前 1000 条。
    if (ids.length > 1000) {
      ask(on ? '批量标记可用' : '批量取消标记',
        checkSel.overLimitText(ids.length, 1000, '条', on ? '标记' : '取消标记'),
        'confirm', '', function () { doBatchManualOk(on, checkSel.first(1000)); });
      return;
    }
    doBatchManualOk(on, ids);
  };
  function doBatchManualOk(on, ids) {
    if (manualOkBusy) return;
    manualOkBusy = true;
    refreshCheckSel();
    api('/api/admin/links/batch/manual-ok', 'POST', { ids: ids, manualOk: !!on }).then(function (r) {
      manualOkBusy = false;
      if (!r.ok) { refreshCheckSel(); flash(r.data.message || '操作失败', true); return; }
      var d = r.data || {};
      var affected = d.affected || 0, unchanged = d.unchanged || 0, skipped = d.skippedSiteHidden || 0;
      var missing = ids.length - affected - unchanged - skipped;
      flash('已批量' + (on ? '标记可用' : '取消标记') + '：生效 ' + affected + ' 条，未改动 ' +
        unchanged + ' 条（已是' + (on ? '人工可用' : '未标记') + '），跳过 ' + skipped + ' 条（全站隐藏库）' +
        (missing > 0 ? '，其余 ' + missing + ' 条不存在或已删除' : ''));
      // 批量执行成功后清空勾选（makePageSel 语义），再重拉列表与计数。
      clearCheckSel();
      loadChecks(checkPage);
    }).catch(function () {
      manualOkBusy = false;
      refreshCheckSel();
      flash('操作失败，请重试', true);
    });
  }

  // ---------- 浏览器源检测 worker（part 2） ----------
  // 浏览器源任务不在服务端跑：本页签认领队首的 browser 任务后，用 fetch
  // （no-cors）逐条探测，再把结果 POST 回服务器。只在链接检测页（任务中心
  // 的“链接检测”面板）打开时工作；页面关掉即停（停发心跳，租约 60s 后服务
  // 端自动暂停该任务，下次打开页面、任务被继续后重新认领，从 PendingIds
  // 断点跑，不重检已检过的条目）。
  //
  // 认领者标识：每个页签唯一，随机生成、只存内存——刷新即换。刷新后旧租约
  // 尚未过期时新页签认领会得 409（等租约过期、任务自动暂停后才能认领）；
  // 旧页签的心跳因 claimedBy 不匹配而 403 停工，不会和新页签抢跑。
  //
  // 数字（与服务端 check_browser.go 的租约/批次配套）：
  //   并发上限 4 · 单条超时 15s · 失败重试上限 1 次（共 2 次尝试）·
  //   心跳 20s（< 60s 租约）· 队首发现轮询 5s · 上报攒批 10 条或 2s。
  // 非 http(s) 链接（magnet/ed2k 等）不发 fetch，直接按 unsupported 上报，
  // 不计入失败。no-cors 看不到 HTTP 状态码：能拿到响应即“可达”，拿不到
  // 即“不通/超时”——4xx/5xx 也算可达，与服务端探针的口径不同，这是浏览器
  // 探测的固有限制。另：管理端若走 https，http 目标会被浏览器以混合内容
  // 拦截而判“不通”，属浏览器安全策略，非目标真的不通。
  var browserCheckTabId = 'browser-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
  var BROWSER_CHECK_CONCURRENCY = 4;
  var BROWSER_CHECK_TIMEOUT_MS = 15000;
  var BROWSER_CHECK_MAX_RETRIES = 1;
  var BROWSER_CHECK_HEARTBEAT_MS = 20000;
  var BROWSER_CHECK_DISCOVER_MS = 5000;
  var BROWSER_CHECK_FLUSH_MAX = 10;
  var BROWSER_CHECK_FLUSH_MS = 2000;
  var browserCheckActive = null; // {taskId, queue, inFlight, results, heartbeatTimer, flushTimer}

  function browserCheckPaneVisible() {
    var pane = document.getElementById('taskPaneChecks');
    return !!pane && pane.style.display !== 'none';
  }
  // 队首 = 队列里最靠前的 browser 任务。paused 的任务只在认领已被服务端
  // 自动暂停清空（claimedBy 为空）时才由页面自动认领；管理员手动暂停的
  // 任务仍挂着旧 claimedBy，页面不动，等用户点了「继续」变回 queued 后
  // 再认领——否则刷新页面会把一次有意的暂停悄悄顶掉。
  function browserCheckDiscover() {
    if (browserCheckActive || !browserCheckPaneVisible()) return;
    api('/api/admin/checks/status', 'GET').then(function (r) {
      if (!r.ok || browserCheckActive || !browserCheckPaneVisible()) return;
      var queue = (r.data || {}).queue || [];
      for (var i = 0; i < queue.length; i++) {
        var t = queue[i];
        if (t.source !== 'browser') continue;
        if (t.status === 'queued' || (t.status === 'paused' && !t.claimedBy)) {
          browserCheckClaim(t.id);
          return;
        }
      }
    }).catch(function () {});
  }
  function browserCheckClaim(taskId) {
    if (browserCheckActive) return;
    api('/api/admin/checks/tasks/' + taskId + '/claim', 'POST', { claimedBy: browserCheckTabId }).then(function (r) {
      if (!r.ok || browserCheckActive) return; // 409 = 已被别的页签认领，等下一轮发现
      var d = r.data || {};
      browserCheckActive = {
        taskId: taskId, queue: (d.targets || []).slice(), inFlight: 0, results: [],
        heartbeatTimer: null, flushTimer: null, flushInFlight: false
      };
      browserCheckActive.heartbeatTimer = setInterval(browserCheckHeartbeat, BROWSER_CHECK_HEARTBEAT_MS);
      startCheckPolling(); // 复用已有的进度条/轮询，任务进度在列表里可见
      browserCheckPump();
    }).catch(function () {});
  }
  function browserCheckHeartbeat() {
    var cur = browserCheckActive;
    if (!cur) return;
    api('/api/admin/checks/tasks/' + cur.taskId + '/heartbeat', 'POST', { claimedBy: browserCheckTabId }).then(function (r) {
      // 400/403/409 = 任务已暂停、停止、过期或被别的页签接手：停工，
      // 未上报的结果仍在服务端 PendingIds 里，重新认领后会重检。
      if (!r.ok) browserCheckStop();
    }).catch(function () {});
  }
  function browserCheckStop() {
    var cur = browserCheckActive;
    browserCheckActive = null;
    if (!cur) return;
    if (cur.heartbeatTimer) clearInterval(cur.heartbeatTimer);
    if (cur.flushTimer) clearTimeout(cur.flushTimer);
  }
  function browserCheckPump() {
    var cur = browserCheckActive;
    if (!cur) return;
    while (cur.inFlight < BROWSER_CHECK_CONCURRENCY && cur.queue.length) {
      var target = cur.queue.shift();
      cur.inFlight++;
      browserCheckProbe(cur, target, 0);
    }
    // 队列空了且没有在途探测时，若上报缓冲还有残留，立刻刷掉。
    if (!cur.queue.length && !cur.inFlight && cur.results.length) browserCheckFlush();
  }
  function browserCheckProbe(cur, target, attempt) {
    var url = target.url || '';
    var t0 = Date.now();
    // 无 scheme 的 URL 不用 location.href 做 base：否则会被解析到管理端
    // 自身并判“可达”（审查 A P3-7），直接按 unsupported 上报。
    if (!/^https?:\/\//i.test(url)) {
      browserCheckFinishOne(cur, { linkId: target.id, result: 'unsupported', latencyMs: 0 });
      return;
    }
    var scheme = '';
    try { scheme = (new URL(url).protocol || '').toLowerCase(); } catch (e) { scheme = ''; }
    if (scheme !== 'http:' && scheme !== 'https:') {
      browserCheckFinishOne(cur, { linkId: target.id, result: 'unsupported', latencyMs: 0 });
      return;
    }
    var ctrl = ('AbortController' in window) ? new AbortController() : null;
    var timer = setTimeout(function () { if (ctrl) ctrl.abort(); }, BROWSER_CHECK_TIMEOUT_MS);
    var opts = { method: 'GET', mode: 'no-cors', redirect: 'follow', credentials: 'omit', cache: 'no-store' };
    if (ctrl) opts.signal = ctrl.signal;
    fetch(url, opts).then(function () {
      clearTimeout(timer);
      browserCheckFinishOne(cur, { linkId: target.id, result: 'ok', latencyMs: Date.now() - t0 });
    }).catch(function (e) {
      clearTimeout(timer);
      var timedOut = (e && e.name === 'AbortError') || (Date.now() - t0 >= BROWSER_CHECK_TIMEOUT_MS);
      if (attempt < BROWSER_CHECK_MAX_RETRIES) {
        setTimeout(function () {
          if (browserCheckActive === cur) browserCheckProbe(cur, target, attempt + 1);
          else browserCheckFinishOne(cur, { linkId: target.id, result: timedOut ? 'timeout' : 'unreachable', latencyMs: Date.now() - t0 });
        }, 500);
        return;
      }
      browserCheckFinishOne(cur, { linkId: target.id, result: timedOut ? 'timeout' : 'unreachable', latencyMs: Date.now() - t0 });
    });
  }
  function browserCheckFinishOne(cur, result) {
    if (browserCheckActive !== cur) return;
    cur.inFlight--;
    cur.results.push(result);
    if (cur.results.length >= BROWSER_CHECK_FLUSH_MAX) browserCheckFlush();
    else if (!cur.flushTimer) {
      cur.flushTimer = setTimeout(function () {
        if (browserCheckActive === cur) { cur.flushTimer = null; browserCheckFlush(); }
      }, BROWSER_CHECK_FLUSH_MS);
    }
    browserCheckPump();
  }
  function browserCheckFlush() {
    var cur = browserCheckActive;
    // 上报串行化（审查 A P1-1）：在途时只攒批不发，避免两份上报在服务端
    // 读-改-写 PendingIds 时互相覆盖；响应回来后由 browserCheckPump
    // 顺带触发下一批。
    if (!cur || !cur.results.length || cur.flushInFlight) return;
    cur.flushInFlight = true;
    var batch = cur.results.splice(0, cur.results.length);
    api('/api/admin/checks/tasks/' + cur.taskId + '/results', 'POST', { claimedBy: browserCheckTabId, results: batch }).then(function (r) {
      cur.flushInFlight = false;
      if (!r.ok) {
        if (r.status === 0) {
          // 网络失败：api() 把 fetch 异常转成 {ok:false, status:0} 的成功
          // 决议、从不 reject，所以重试必须走这里而不是 .catch。把这批
          // 结果放回缓冲头，2 秒后重发；只重武装 flushTimer，不调
          // browserCheckPump()——网络持续不通时 pump 会热循环重试。
          // 400/403/409 以外的非 0 状态沿用停工（见下），对应 id 仍在
          // 服务端 PendingIds 里，重新认领后会重检。
          if (browserCheckActive === cur) {
            cur.results = batch.concat(cur.results);
            if (!cur.flushTimer) {
              cur.flushTimer = setTimeout(function () {
                if (browserCheckActive === cur) { cur.flushTimer = null; browserCheckFlush(); }
              }, BROWSER_CHECK_FLUSH_MS);
            }
          }
          return;
        }
        // 400/403/409 = 任务已停/过期/易主：停工；这批结果丢了也不丢数——
        // 对应 id 仍在服务端 PendingIds 里，重新认领后会重检。
        browserCheckStop();
        return;
      }
      if (browserCheckActive !== cur) return;
      var d = r.data || {};
      if (d.done) {
        browserCheckStop();
        flash((d.task && d.task.message) || '浏览器检测完成');
        loadChecks(checkPage);
        if (window.loadCheckTasks) loadCheckTasks();
        return;
      }
      if (d.nextTargets && d.nextTargets.length) {
        cur.queue = cur.queue.concat(d.nextTargets);
      }
      // 上报响应丢失的自愈（审查 B P1-3）：本地已无事可做（队列空、无在途
      // 探测、无待上报结果）但任务未完成，说明服务端那批 nextTargets 没
      // 收到——停工后重新认领，从服务端 PendingIds 取回下一批。
      if (!(d.nextTargets || []).length && !cur.queue.length && !cur.inFlight && !cur.results.length) {
        browserCheckStop();
        browserCheckClaim(cur.taskId);
        return;
      }
      browserCheckPump();
    }).catch(function () {
      cur.flushInFlight = false;
      // api() 只在 401（已触发登出跳转）时 reject；网络失败走上面 .then
      // 的 status===0 分支，这里不再重试。
    });
  }
  // 每 5s 看一次队首，只在检测面板可见时认领。页面关掉即停：pagehide 时
  // 清掉心跳定时器，租约过期后服务端自动暂停任务；刷新后新页签用新 id
  // 重新发现、认领。
  setInterval(browserCheckDiscover, BROWSER_CHECK_DISCOVER_MS);
  browserCheckDiscover();
  window.addEventListener('pagehide', browserCheckStop);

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
      var pendingN = dedupePendingCount(d);
      if (pendingN > 0) html += '（范围内另有 ' + pendingN + ' 条待审核未扫描）';
      if (d.samples && d.samples.length) {
        html += '<ul>' + d.samples.slice(0, 8).map(function (s) {
          return '<li title="' + esc(s.url || '') + '">' + esc(s.url || '') + ' <b>×' + s.count + '</b></li>';
        }).join('') + '</ul>';
      }
      box.innerHTML = html;
      document.getElementById('dedupeConfirm').disabled = !(d.duplicates > 0);
    });
  };
  // Pending submissions never take part in dedupe; the count rides in the
  // backend message (no structured field yet), so parse it back out for
  // display instead of silently dropping the note.
  function dedupePendingCount(d) {
    if (!d) return 0;
    if (d.pendingSkipped) return d.pendingSkipped;
    var m = /另有 (\d+) 条待审核/.exec(d.message || '');
    return m ? Number(m[1]) : 0;
  }
  window.dedupeRun = function () {
    if (!dedupeState) return;
    var btn = document.getElementById('dedupeConfirm');
    btn.disabled = true; btn.textContent = '处理中…';
    api('/api/admin/links/dedupe', 'POST', dedupePayload(false)).then(function (r) {
      btn.textContent = '确认去重';
      if (r.ok) {
        closeModal('dedupeModal');
        var note = '已清理 ' + (r.data.removed || 0) + ' 条重复';
        var pendingN = dedupePendingCount(r.data);
        if (pendingN > 0) note += '（范围内另有 ' + pendingN + ' 条待审核未扫描）';
        reloadSoon(note, 900);
      }
      else { btn.disabled = false; show('dedupeMsg', r.data.message || '去重失败'); }
    });
  };

  // ---------- Category management ----------
  // Clicking an option row toggles its checkbox and filters the right link panel
  // by that item; clicking it again unchecks it and the panel follows the first
  // still-checked item, or shows all links when nothing is checked. In-row
  // checkboxes and buttons don't trigger navigation.
  // The left option list is its own scroll container and picking a term
  // reloads the page (SSR filter), which used to reset its scrollTop to 0 —
  // the just-clicked group ended up below the fold and had to be hunted down
  // again. Save the scroll offset before navigating and restore it on load.
  function saveCatListScroll() {
    var list = document.querySelector('.category-items');
    if (!list) return;
    try {
      sessionStorage.setItem('catListScroll', JSON.stringify({
        kind: new URL(location.href).searchParams.get('kind') || 'group',
        top: list.scrollTop
      }));
    } catch (err) { }
  }
  window.catPick = function (e, el) {
    if (!el) return;
    if (e && e.target && e.target.closest && e.target.closest('button, input, a')) return;
    saveCatListScroll();
    var box = el.querySelector('.cat-check');
    if (box) {
      box.checked = !box.checked;
      if (box.checked) el.classList.add('selected');
      else el.classList.remove('selected');
      refreshCatSel();
      if (box.checked) {
        var href = el.getAttribute('data-href');
        if (href) { location.href = href; return; }
      }
    }
    var boxes = document.querySelectorAll('.cat-check');
    for (var i = 0; i < boxes.length; i++) {
      if (!boxes[i].checked) continue;
      var item = boxes[i].closest('.category-item');
      var href2 = item && item.getAttribute('data-href');
      if (href2) { location.href = href2; return; }
    }
    var u = new URL(location.href);
    u.searchParams.delete('term');
    u.searchParams.set('lp', '0');
    location.href = u.toString();
  };
  function catSelected() {
    return checkedValues('.cat-check');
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
    // Header clear-selection button: enabled when something is checked or a
    // term filter is active, so it can always reset the panel to all links.
    var clearBtn = document.getElementById('catClearSel');
    if (clearBtn) {
      var hasTerm = false;
      try { hasTerm = !!new URL(location.href).searchParams.get('term'); } catch (err) { hasTerm = false; }
      clearBtn.disabled = !(n > 0 || hasTerm);
    }
    if (!all) return;
    syncTriState(all, document.querySelectorAll('.cat-check'));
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
  // The viewed term stays checked after the reload that follows a text click,
  // so the checkbox, the row highlight and the link panel always agree.
  // The list scroll offset saved by catPick is restored here; when there is
  // none (direct link with ?term= deep in the list), the selected row is
  // scrolled into view instead so it is never below the fold.
  (function () {
    var list = document.querySelector('.category-items');
    if (!list) return;
    var params = null;
    try { params = new URL(location.href).searchParams; } catch (err) { params = null; }
    var term = params && params.get('term');
    var selected = null;
    if (term) {
      var boxes = document.querySelectorAll('.cat-check');
      for (var i = 0; i < boxes.length; i++) {
        if (boxes[i].value === term) {
          boxes[i].checked = true;
          selected = boxes[i].closest('.category-item');
          break;
        }
      }
      refreshCatSel();
    }
    var restored = false;
    try {
      var saved = JSON.parse(sessionStorage.getItem('catListScroll') || 'null');
      var kind = (params && params.get('kind')) || 'group';
      if (saved && saved.kind === kind && typeof saved.top === 'number') {
        list.scrollTop = saved.top;
        restored = true;
      }
    } catch (err) { }
    if (selected) {
      // A selected row past the first 200 is rendered hidden; expand first
      // (expandCat is defined below this IIFE, so unhide inline here).
      if (selected.classList.contains('cat-extra') && selected.style.display === 'none') {
        var extras = document.querySelectorAll('.category-item.cat-extra');
        for (var j = 0; j < extras.length; j++) extras[j].style.display = '';
        var more = document.getElementById('catMore');
        if (more) more.style.display = 'none';
      }
      var top = selected.offsetTop - list.offsetTop;
      if (!restored || top < list.scrollTop || top + selected.offsetHeight > list.scrollTop + list.clientHeight) {
        list.scrollTop = Math.max(0, top - (list.clientHeight - selected.offsetHeight) / 2);
      }
    }
  })();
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
  // Both clear buttons (batch-bar 清空选择 and header 清除选择) mean the
  // same thing: uncheck everything AND drop the ?term= filter so the right
  // panel shows all links again. The batch-bar button used to only uncheck
  // the boxes, leaving term in the URL — the panel stayed filtered and a
  // refresh re-checked the term row, so the click looked dead.
  window.catClear = function () {
    saveCatListScroll();
    var boxes = document.querySelectorAll('.cat-check');
    for (var i = 0; i < boxes.length; i++) { boxes[i].checked = false; var it = boxes[i].closest('.category-item'); if (it) it.classList.remove('selected'); }
    refreshCatSel();
    var u = new URL(location.href);
    if (u.searchParams.get('term')) {
      u.searchParams.delete('term');
      u.searchParams.set('lp', '0');
      location.href = u.toString();
    }
  };
  window.catClearSel = function () { catClear(); };
  function catKind() { return new URL(location.href).searchParams.get('kind') || 'group'; }
  // ---------- Manage categories modal (tabs: create / rename / delete / merge / empty scan) ----------
  var catDictCache = null; // GET /api/admin/categories result, cached per page load
  var catManageActiveTab = 'create';
  // Empty-scan state: results are bound to the kind they were scanned for;
  // seq invalidates in-flight responses after a kind switch or reset.
  function newCatEmptyState(seq) {
    return { kind: '', label: '', total: 0, empty: [], selected: [], scanned: false, busy: false, busyKind: '', notice: '', seq: seq };
  }
  var catEmptyState = newCatEmptyState(0);
  var catEmptyDirty = false; // an empty cleanup deleted items; reload on modal close
  function catManageKind() {
    var sel = document.getElementById('catManageKind');
    return (sel && sel.value) || catKind();
  }
  function catDictFor(kind) {
    if (!catDictCache) return [];
    if (kind === 'platform') return catDictCache.platforms || [];
    if (kind === 'tag') return catDictCache.tags || [];
    if (kind === 'type') return catDictCache.linkTypes || [];
    return catDictCache.groups || [];
  }
  function fillCatManageSelects() {
    var kind = catManageKind();
    var names = catDictFor(kind);
    var ids = ['catRenameFrom', 'catDeleteName', 'catMergeTo'];
    for (var i = 0; i < ids.length; i++) {
      var sel = document.getElementById(ids[i]);
      if (!sel) continue;
      var prev = sel.value;
      sel.innerHTML = '';
      for (var j = 0; j < names.length; j++) {
        var o = document.createElement('option');
        o.value = names[j];
        o.textContent = names[j];
        sel.appendChild(o);
      }
      if (prev && names.indexOf(prev) >= 0) sel.value = prev;
    }
    // Tag tools live inside the manage dialog and only show for the tag kind.
    var tagTools = document.getElementById('catTagTools');
    if (tagTools) tagTools.style.display = kind === 'tag' ? '' : 'none';
    refreshCatMergeSources();
  }
  // Merge tab: the keeper comes first, then a list of source rows. A source can
  // never be the keeper or repeat another row; options are rebuilt whenever the
  // keeper, the kind or any row changes.
  function catMergeSourceRows() {
    var wrap = document.getElementById('catMergeSources');
    if (!wrap) return [];
    return Array.prototype.slice.call(wrap.querySelectorAll('select.cat-merge-src'));
  }
  function catMergeFirstFree(used) {
    var names = catDictFor(catManageKind());
    for (var i = 0; i < names.length; i++) {
      if (used.indexOf(names[i]) < 0) return names[i];
    }
    return '';
  }
  function refreshCatMergeSources() {
    var wrap = document.getElementById('catMergeSources');
    if (!wrap) return;
    var to = (document.getElementById('catMergeTo') || {}).value || '';
    var rows = catMergeSourceRows();
    if (!rows.length) {
      catMergeAddSource();
      return;
    }
    var used = [to];
    for (var i = 0; i < rows.length; i++) {
      var sel = rows[i];
      var cur = sel.value;
      sel.innerHTML = '';
      var names = catDictFor(catManageKind());
      for (var j = 0; j < names.length; j++) {
        if (names[j] === to || (names[j] !== cur && used.indexOf(names[j]) >= 0)) continue;
        var o = document.createElement('option');
        o.value = names[j];
        o.textContent = names[j];
        sel.appendChild(o);
      }
      if (cur && cur !== to) {
        var keep = false;
        for (var k = 0; k < sel.options.length; k++) {
          if (sel.options[k].value === cur) { keep = true; break; }
        }
        if (keep) sel.value = cur;
        else if (sel.options.length) sel.selectedIndex = 0;
      } else if (sel.options.length) {
        sel.selectedIndex = 0;
      }
      if (sel.value) used.push(sel.value);
    }
    var addBtn = document.getElementById('catMergeAddSrc');
    if (addBtn) addBtn.disabled = !catMergeFirstFree(used);
    var xBtns = wrap.querySelectorAll('.cat-merge-src-x');
    for (var k = 0; k < xBtns.length; k++) xBtns[k].disabled = rows.length <= 1;
  }
  window.catMergeAddSource = function () {
    var wrap = document.getElementById('catMergeSources');
    if (!wrap) return;
    var used = [(document.getElementById('catMergeTo') || {}).value || ''];
    var rows = catMergeSourceRows();
    for (var i = 0; i < rows.length; i++) if (rows[i].value) used.push(rows[i].value);
    var next = catMergeFirstFree(used);
    if (!next) return;
    var row = document.createElement('div');
    row.className = 'cat-merge-src-row';
    var sel = document.createElement('select');
    sel.className = 'cat-merge-src';
    sel.addEventListener('change', refreshCatMergeSources);
    row.appendChild(sel);
    var x = document.createElement('button');
    x.type = 'button';
    x.className = 'cat-merge-src-x';
    x.textContent = '×';
    x.title = '移除这组源';
    x.setAttribute('onclick', 'catMergeRemoveSource(this)');
    row.appendChild(x);
    wrap.appendChild(row);
    refreshCatMergeSources();
  };
  window.catMergeRemoveSource = function (btn) {
    var row = btn.closest('.cat-merge-src-row');
    if (row) row.remove();
    refreshCatMergeSources();
  };
  window.catMergeToChanged = function () { refreshCatMergeSources(); };
  function loadCatDict(cb) {
    if (catDictCache) { fillCatManageSelects(); if (cb) cb(); return; }
    api('/api/admin/categories', 'GET').then(function (r) {
      if (r.ok && r.data) catDictCache = r.data;
      fillCatManageSelects();
      if (cb) cb();
    });
  }
  window.catManageKindChanged = function () {
    if (catEmptyState.busy) {
      var sel = document.getElementById('catManageKind');
      if (sel && catEmptyState.kind) sel.value = catEmptyState.kind;
      return;
    }
    fillCatManageSelects();
    resetCatEmpty();
    if (catManageActiveTab === 'empty') catEmptyScan();
  };
  window.catManageTab = function (tab) {
    // While a cleanup delete runs, stay on the empty tab: other tabs'
    // actions reload the page on success and would cut off later chunks.
    if (catEmptyState.busy && catEmptyState.busyKind === 'delete' && tab !== 'empty') return;
    catManageActiveTab = tab;
    var tabs = document.querySelectorAll('.cat-manage-tab');
    for (var i = 0; i < tabs.length; i++) {
      tabs[i].className = 'cat-manage-tab' + (tabs[i].getAttribute('data-tab') === tab ? ' on' : '');
    }
    var panes = { create: 'catTabCreate', rename: 'catTabRename', delete: 'catTabDelete', merge: 'catTabMerge', empty: 'catTabEmpty' };
    for (var k in panes) {
      var el = document.getElementById(panes[k]);
      if (el) el.style.display = k === tab ? '' : 'none';
    }
    // Entering the empty tab scans the current kind (read-only); coming back
    // to an already-scanned kind keeps the results and selection.
    if (tab === 'empty' && !catEmptyState.busy &&
        (!catEmptyState.scanned || catEmptyState.kind !== catManageKind())) {
      catEmptyScan();
    }
  };
  window.openCatManage = function () {
    var modal = document.getElementById('catManageModal');
    if (!modal) return;
    if (catEmptyState.busy && catEmptyState.busyKind === 'delete') {
      modal.style.display = 'flex';
      return;
    }
    var sel = document.getElementById('catManageKind');
    if (sel) sel.value = catKind();
    var input = document.getElementById('catNew');
    if (input) input.value = '';
    var msg = document.getElementById('catManageMsg');
    if (msg) msg.style.display = 'none';
    resetCatEmpty();
    loadCatDict();
    catManageTab('create');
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
    if (!name) { show('catManageMsg', '请输入名称'); return; }
    api('/api/admin/categories/' + catManageKind(), 'POST', { name: name }).then(function (r) {
      if (!r.ok) { show('catManageMsg', r.data.message || '创建失败'); return; }
      closeModal('catManageModal');
      reloadSoon('已创建');
    });
  };
  window.catManageRename = function () {
    var from = (document.getElementById('catRenameFrom') || {}).value || '';
    var to = ((document.getElementById('catRenameTo') || {}).value || '').trim();
    if (!from) { show('catManageMsg', '请先选择要重命名的项'); return; }
    if (!to) { show('catManageMsg', '请输入新名称'); return; }
    if (to === from) { show('catManageMsg', '新名称与原名称相同'); return; }
    api('/api/admin/categories/' + catManageKind(), 'PUT', { oldName: from, newName: to }).then(function (r) {
      if (r.ok) { showUndo(r.data.undo); closeModal('catManageModal'); reloadSoon('已重命名'); }
      else show('catManageMsg', r.data.message || '重命名失败');
    });
  };
  window.catManageDelete = function () {
    var name = (document.getElementById('catDeleteName') || {}).value || '';
    if (!name) { show('catManageMsg', '请先选择要删除的项'); return; }
    var kind = catManageKind();
    function del(force) {
      var url = '/api/admin/categories/' + kind + '?name=' + encodeURIComponent(name) + (force ? '&force=1' : '');
      api(url, 'DELETE').then(function (r) {
        if (r.ok) { closeModal('catManageModal'); reloadSoon(force ? '已删除标签并解除关联' : '已删除'); return; }
        // Tag still in use: server replies 409 + inUse; after a second confirmation, delete again with force
        if (r.status === 409 && r.data && r.data.inUse) {
          ask('标签仍在使用', '「' + name + '」仍被 ' + r.data.inUse + ' 条链接使用。继续删除会解除已发布链接上的该标签关联，且不可撤销；待审核投稿中的标签快照不受影响，通过后会重新生成该标签。确定继续？', 'delete', '', function () { del(true); });
          return;
        }
        show('catManageMsg', r.data.message || '删除失败');
      });
    }
    var tip = kind === 'tag'
      ? '确定删除标签「' + name + '」？若仍被链接使用会再确认一次。'
      : '确定删除「' + name + '」？仍被链接使用的选项会被拒绝删除。';
    ask('删除选项', tip, 'delete', '', function () { del(false); });
  };
  window.catMerge = function () {
    var to = (document.getElementById('catMergeTo') || {}).value || '';
    var sources = [];
    var rows = catMergeSourceRows();
    for (var i = 0; i < rows.length; i++) {
      var v = rows[i].value || '';
      if (v && sources.indexOf(v) < 0) sources.push(v);
    }
    if (!to || !sources.length) { show('catManageMsg', '请先选择保留项和至少一组源'); return; }
    if (sources.indexOf(to) >= 0) { show('catManageMsg', '被合并项和保留项不能相同'); return; }
    ask('合并选项', '将「' + sources.join('」「') + '」的链接关联全部迁移到「' + to + '」，然后删除这些源项。确定继续？', 'confirm', '', function () {
      api('/api/admin/categories/' + catManageKind() + '/merge', 'POST', { to: to, sources: sources }).then(function (r) {
        if (r.ok) { closeModal('catManageModal'); reloadSoon('已合并 ' + sources.length + ' 项：' + (r.data.moved || 0) + ' 条链接已迁移到 ' + to); }
        else show('catManageMsg', r.data.message || '合并失败');
      });
    });
  };
  window.catMergeCase = function () {
    ask('合并大小写重复项', '把当前分类下仅大小写不同的重复项自动合并，保留首字母大写者，关联链接一并迁移。确定继续？', 'confirm', '', function () {
      api('/api/admin/categories/' + catManageKind() + '/merge-case-duplicates', 'POST', {}).then(function (r) {
        if (r.ok) {
          var g = r.data.mergedGroups || 0, m = r.data.moved || 0;
          closeModal('catManageModal');
          reloadSoon(g ? '已合并 ' + g + ' 组大小写重复项，迁移 ' + m + ' 条链接' : '没有大小写重复项');
        }
        else show('catManageMsg', r.data.message || '合并失败');
      });
    });
  };
  // ---------- Empty-item scan (0 undeleted links reference the item) ----------
  function catEmptyKindLabel(kind) {
    var sel = document.getElementById('catManageKind');
    if (sel) {
      for (var i = 0; i < sel.options.length; i++) {
        if (sel.options[i].value === kind) return sel.options[i].textContent.trim();
      }
    }
    return { group: '分组', platform: '平台', tag: '标签', type: '链接形式' }[kind] || '分组';
  }
  function resetCatEmpty() {
    catEmptyState = newCatEmptyState(catEmptyState.seq + 1);
    renderCatEmpty();
  }
  function clearCatEmptyBusy() {
    catEmptyState.busy = false;
    catEmptyState.busyKind = '';
  }
  function markCatEmptyDeleted() {
    catEmptyDirty = true;
    catDictCache = null;
    loadCatDict();
  }
  function updateCatEmptySummary() {
    var st = catEmptyState;
    var summary = document.getElementById('catEmptySummary');
    if (summary) {
      if (st.busy && st.busyKind === 'scan') {
        summary.textContent = '正在检测' + st.label + '空项…';
      } else if (st.busy && st.busyKind === 'delete') {
        summary.textContent = '正在删除空' + st.label + '…';
      } else if (st.scanned) {
        summary.textContent = (st.notice ? st.notice + ' ' : '') +
          st.label + '共 ' + st.total + ' 项，空项 ' + st.empty.length + ' 项，已选 ' + st.selected.length + ' 项。' +
          (st.empty.length ? '勾选后可批量删除，也可一键删除全部空项。' : '没有空项。') +
          (st.empty.length > 1000 ? '列表仅显示前 1000 项，全选与删除全部仍覆盖全部空项。' : '');
      } else {
        summary.textContent = st.notice || '尚未检测。切换上方分类后，检测对应分类的空项。';
      }
    }
    var scanBtn = document.getElementById('catEmptyScanBtn');
    if (scanBtn) {
      scanBtn.disabled = st.busy;
      scanBtn.textContent = st.busy && st.busyKind === 'scan' ? '检测中…' : (st.scanned ? '重新检测' : '开始检测');
    }
    var allSelected = st.empty.length > 0 && st.selected.length === st.empty.length;
    var selectAllBtn = document.getElementById('catEmptySelectAllBtn');
    if (selectAllBtn) {
      selectAllBtn.disabled = st.busy || !st.empty.length;
      selectAllBtn.textContent = allSelected ? '取消全选' : '全选';
    }
    var delSelBtn = document.getElementById('catEmptyDeleteSelectedBtn');
    if (delSelBtn) {
      delSelBtn.disabled = st.busy || !st.selected.length;
      delSelBtn.textContent = st.selected.length ? '删除选中（' + st.selected.length + '）' : '删除选中';
    }
    var delAllBtn = document.getElementById('catEmptyDeleteAllBtn');
    if (delAllBtn) {
      delAllBtn.disabled = st.busy || !st.empty.length;
      delAllBtn.textContent = st.empty.length ? '删除全部空项（' + st.empty.length + '）' : '删除全部空项';
    }
    // The kind selector is locked while a scan/delete is in flight so a
    // response can never land on the wrong kind.
    var kindSel = document.getElementById('catManageKind');
    if (kindSel) kindSel.disabled = st.busy;
  }
  function renderCatEmpty() {
    var st = catEmptyState;
    var list = document.getElementById('catEmptyList');
    if (list) {
      list.innerHTML = '';
      list.style.display = st.scanned && st.empty.length ? '' : 'none';
      var selectedSet = Object.create(null);
      for (var j = 0; j < st.selected.length; j++) selectedSet[st.selected[j]] = true;
      var frag = document.createDocumentFragment();
      var renderCount = Math.min(st.empty.length, 1000);
      for (var i = 0; i < renderCount; i++) {
        (function (name) {
          var row = document.createElement('label');
          row.className = 'cat-empty-item';
          row.title = name;
          var box = document.createElement('input');
          box.type = 'checkbox';
          box.className = 'cat-empty-check';
          box.value = name;
          box.checked = !!selectedSet[name];
          box.disabled = st.busy;
          box.addEventListener('change', function () {
            var at = catEmptyState.selected.indexOf(name);
            if (box.checked && at < 0) catEmptyState.selected.push(name);
            if (!box.checked && at >= 0) catEmptyState.selected.splice(at, 1);
            updateCatEmptySummary();
          });
          var text = document.createElement('span');
          text.textContent = name;
          row.appendChild(box);
          row.appendChild(text);
          frag.appendChild(row);
        })(st.empty[i]);
      }
      list.appendChild(frag);
    }
    updateCatEmptySummary();
  }
  function catEmptyScan(keepNotice) {
    var st = catEmptyState;
    if (st.busy) return;
    var kind = catManageKind();
    var seq = ++st.seq;
    st.kind = kind;
    st.label = catEmptyKindLabel(kind);
    st.total = 0;
    st.empty = [];
    st.selected = [];
    st.scanned = false;
    st.busy = true;
    st.busyKind = 'scan';
    if (!keepNotice) st.notice = '';
    var msg = document.getElementById('catManageMsg');
    if (msg) msg.style.display = 'none';
    renderCatEmpty();
    api('/api/admin/categories/' + kind + '/empty', 'GET').then(function (r) {
      if (seq !== catEmptyState.seq || kind !== catManageKind()) return;
      clearCatEmptyBusy();
      if (!r.ok) {
        catEmptyState.notice = (catEmptyState.notice ? catEmptyState.notice + ' ' : '') + '检测失败，请重试。';
        show('catManageMsg', (r.data && r.data.message) || '空检测失败');
        renderCatEmpty();
        return;
      }
      catEmptyState.label = r.data.label || catEmptyState.label;
      catEmptyState.total = r.data.total || 0;
      catEmptyState.empty = r.data.empty || [];
      catEmptyState.selected = [];
      catEmptyState.scanned = true;
      renderCatEmpty();
    }).catch(function () {
      if (seq !== catEmptyState.seq) return;
      clearCatEmptyBusy();
      renderCatEmpty();
    });
  }
  window.catEmptyScan = function () { catEmptyScan(false); };
  window.catEmptySelectAll = function () {
    var st = catEmptyState;
    if (st.busy || !st.empty.length) return;
    st.selected = st.selected.length === st.empty.length ? [] : st.empty.slice();
    var all = st.selected.length > 0;
    var boxes = document.querySelectorAll('.cat-empty-check');
    for (var i = 0; i < boxes.length; i++) boxes[i].checked = all;
    updateCatEmptySummary();
  };
  // Chunked category batch-delete shared by the empty-scan cleanup and
  // the left-list batch delete: the server caps one request at 1000 names.
  // Resolves {deleted, skipped}; rejects with an Error carrying the
  // already-deleted/skipped names so callers can report partial progress.
  function postCategoryBatchDelete(kind, names) {
    var deleted = [];
    var skipped = [];
    var at = 0;
    function fail(message) {
      var e = new Error(message);
      e.deleted = deleted;
      e.skipped = skipped;
      throw e;
    }
    function next() {
      if (at >= names.length) return Promise.resolve({ deleted: deleted, skipped: skipped });
      var chunk = names.slice(at, at + 1000);
      at += chunk.length;
      return api('/api/admin/categories/' + kind + '/batch-delete', 'POST', { names: chunk }).then(function (r) {
        if (!r.ok) fail((r.data && r.data.message) || '删除失败');
        deleted = deleted.concat(r.data.deleted || []);
        skipped = skipped.concat(r.data.skipped || []);
        return next();
      }).catch(function (e) {
        if (e && e.deleted) throw e;
        fail('网络异常，未能连上服务端');
      });
    }
    return next();
  }
  function deleteCatEmpty(names) {
    var st = catEmptyState;
    if (st.busy || !st.scanned || st.kind !== catManageKind()) return;
    // Only names from the current scan can be deleted from here.
    var emptySet = Object.create(null);
    for (var i = 0; i < st.empty.length; i++) emptySet[st.empty[i]] = true;
    names = names.filter(function (name) { return !!emptySet[name]; });
    if (!names.length) return;
    var kind = st.kind;
    var label = st.label;
    var preview = names.slice(0, 6).join('、') + (names.length > 6 ? ' 等 ' + names.length + ' 项' : '');
    ask('删除空' + label,
      '将删除 ' + names.length + ' 个空' + label + '：' + preview +
      '。删除前服务器会再次核对，仍被未删除链接引用的项会被跳过。此操作不可撤销。确定继续？',
      'delete', '', function () {
        if (catEmptyState.busy || catEmptyState.kind !== kind || kind !== catManageKind()) return;
        var seq = ++catEmptyState.seq;
        catEmptyState.busy = true;
        catEmptyState.busyKind = 'delete';
        catEmptyState.notice = '';
        renderCatEmpty();
        postCategoryBatchDelete(kind, names).then(function (res) {
          if (seq !== catEmptyState.seq) return;
          clearCatEmptyBusy();
          if (res.deleted.length) markCatEmptyDeleted();
          catEmptyState.notice = '已删除 ' + res.deleted.length + ' 项' +
            (res.skipped.length ? '，跳过 ' + res.skipped.length + ' 项（已变为在用或不存在）' : '') + '。';
          // Rescan so skipped-but-now-used items leave the list and the
          // totals reflect the dictionary as it stands.
          catEmptyScan(true);
        }).catch(function (e) {
          if (seq !== catEmptyState.seq) return;
          clearCatEmptyBusy();
          var deletedCount = (e.deleted || []).length;
          if (deletedCount) markCatEmptyDeleted();
          catEmptyState.scanned = false;
          catEmptyState.empty = [];
          catEmptyState.selected = [];
          catEmptyState.notice = '已删除 ' + deletedCount + ' 项后失败：' + e.message + '。请重新检测。';
          show('catManageMsg', e.message);
          renderCatEmpty();
        });
      });
  }
  window.catEmptyDeleteSelected = function () { deleteCatEmpty(catEmptyState.selected.slice()); };
  window.catEmptyDeleteAll = function () { deleteCatEmpty(catEmptyState.empty.slice()); };
  window.catBatchDelete = function () {
    var names = catSelected();
    if (!names.length) return;
    ask('批量删除分类', '将删除选中的 ' + names.length + ' 项。仍被未删除链接使用的会被跳过。', 'delete', '', function () {
      postCategoryBatchDelete(catKind(), names).then(function (res) {
        reloadSoon('已删除 ' + res.deleted.length + ' 项' +
          (res.skipped.length ? '，跳过 ' + res.skipped.length + ' 项（仍在用或已不存在）' : ''));
      }).catch(function (e) {
        if ((e.deleted || []).length) {
          reloadSoon('已删除 ' + e.deleted.length + ' 项后失败：' + e.message);
        } else {
          show('catMsg', e.message || '批量删除失败');
        }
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

  // ---------- Right link panel: search + filter ----------
  // Search narrows the current term/filter result server-side (keyword over
  // name/URL, paginated); the filter popover mirrors the publish toolbar's
  // (toggle, close on outside click / Esc, badge shows the active count).
  window.applyCatLinkSearch = function () {
    var q = ((document.getElementById('catLinkQ') || {}).value || '').trim();
    var p = new URLSearchParams(location.search);
    if (q) p.set('q', q); else p.delete('q');
    p.set('lp', '1');
    location.href = location.pathname + '?' + p.toString();
  };
  function catLinkFilterVal(id) {
    var el = document.getElementById(id);
    return el ? el.value : '';
  }
  window.applyCatLinkFilter = function () {
    var p = new URLSearchParams(location.search);
    function setParam(k, v) { if (v) p.set(k, v); else p.delete(k); }
    setParam('group', catLinkFilterVal('catFGroup'));
    setParam('tag', catLinkFilterVal('catFTag'));
    setParam('platform', catLinkFilterVal('catFPlatform'));
    setParam('linkType', catLinkFilterVal('catFType'));
    setParam('importSource', catLinkFilterVal('catFSrc'));
    setParam('checkStatus', catLinkFilterVal('catFCheck'));
    p.set('lp', '1');
    location.href = location.pathname + '?' + p.toString();
  };
  function closeCatLinkFilterPanel() {
    var panel = document.getElementById('catLinkFilterPanel');
    var btn = document.getElementById('catLinkFilterBtn');
    if (!panel || !btn) return;
    panel.classList.remove('open');
    btn.setAttribute('aria-expanded', 'false');
  }
  window.toggleCatLinkFilterPanel = function (e) {
    if (e && e.stopPropagation) e.stopPropagation();
    var panel = document.getElementById('catLinkFilterPanel');
    var btn = document.getElementById('catLinkFilterBtn');
    if (!panel || !btn) return;
    var show = !panel.classList.contains('open');
    panel.classList.toggle('open', show);
    btn.setAttribute('aria-expanded', show ? 'true' : 'false');
  };
  function updateCatLinkFilterCount() {
    var panel = document.getElementById('catLinkFilterPanel');
    var badge = document.getElementById('catLinkFilterCount');
    if (!panel || !badge) return;
    var n = 0;
    var sels = panel.querySelectorAll('select');
    for (var i = 0; i < sels.length; i++) { if (sels[i].value) n++; }
    badge.textContent = n ? ' · ' + n : '';
    badge.hidden = !n;
  }
  document.addEventListener('click', function (e) {
    var wrap = document.querySelector('.catlinks-filter-wrap');
    if (wrap && !wrap.contains(e.target)) closeCatLinkFilterPanel();
  });
  updateCatLinkFilterCount();

  // ---------- Users ----------
  // The table carries the current login (data-me) and the account-page URL
  // (data-account-url) so re-rendered rows can mark the self row and link
  // "enable MFA" without a global.
  var userTable = document.querySelector('.users-panel table.grid');
  var meUser = userTable ? (userTable.getAttribute('data-me') || '') : '';
  var accountUrl = userTable ? (userTable.getAttribute('data-account-url') || '') : '';
  function userCreatedLabel(iso) {
    // ISO "2026-11-21T08:30:00.000Z" -> "2026-11-21 08:30" (UTC, same as the
    // server-side datetime template func).
    if (!iso || iso.length < 16) return iso || '';
    return iso.slice(0, 10) + ' ' + iso.slice(11, 16);
  }
  function userRow(u) {
    var tr = document.createElement('tr');
    tr.setAttribute('data-username', u.username || '');
    var tdName = document.createElement('td');
    tdName.textContent = u.username || '';
    if (u.username === meUser) {
      var me = document.createElement('span');
      me.className = 'badge check-ok';
      me.textContent = '当前登录';
      tdName.appendChild(document.createTextNode(' '));
      tdName.appendChild(me);
    }
    tr.appendChild(tdName);
    var tdRole = document.createElement('td');
    if (u.username === meUser) {
      var role = document.createElement('span');
      role.className = 'badge ' + (u.role === 'SuperAdmin' ? 'ai' : 'manual');
      role.textContent = u.role || '';
      tdRole.appendChild(role);
    } else {
      // Phase 4-5 item 10: a super admin changes another account's role here;
      // the select reverts on cancel or failure (changeUserRole owns that).
      var sel = document.createElement('select');
      sel.className = 'role-sel';
      sel.setAttribute('data-role', u.role || 'Admin');
      [['SuperAdmin', 'SuperAdmin'], ['Admin', 'Admin']].forEach(function (opt) {
        var o = document.createElement('option');
        o.value = opt[0];
        o.textContent = opt[1];
        if (u.role === opt[0]) o.selected = true;
        sel.appendChild(o);
      });
      sel.addEventListener('change', function () { changeUserRole(u.id, u.username, sel); });
      tdRole.appendChild(sel);
    }
    tr.appendChild(tdRole);
    var tdStatus = document.createElement('td');
    if (u.disabled) {
      var dis = document.createElement('span');
      dis.className = 'badge manual';
      dis.textContent = '已禁用';
      tdStatus.appendChild(dis);
    } else {
      tdStatus.textContent = '正常';
    }
    tr.appendChild(tdStatus);
    var tdMfa = document.createElement('td');
    var mfa = document.createElement('span');
    if (u.mfaEnabled) {
      mfa.className = 'badge ai';
      mfa.textContent = '已开启';
    } else {
      mfa.className = 'badge check-none';
      mfa.textContent = '未开启';
    }
    tdMfa.appendChild(mfa);
    if (!u.mfaEnabled && u.username === meUser && accountUrl) {
      var go = document.createElement('a');
      go.href = accountUrl;
      go.textContent = '去开启';
      tdMfa.appendChild(document.createTextNode(' '));
      tdMfa.appendChild(go);
    }
    tr.appendChild(tdMfa);
    var tdCreated = document.createElement('td');
    tdCreated.textContent = userCreatedLabel(u.createdAt);
    tr.appendChild(tdCreated);
    var tdOps = document.createElement('td');
    if (u.username === meUser) {
      var self = document.createElement('span');
      self.className = 'hint';
      self.textContent = '当前账号';
      tdOps.appendChild(self);
    } else {
      var ops = document.createElement('span');
      ops.className = 'row-actions';
      var reset = document.createElement('button');
      reset.textContent = '重置密码';
      reset.addEventListener('click', function () { openResetPwd(u.id, u.username); });
      var del = document.createElement('button');
      del.className = 'danger';
      del.textContent = '删除';
      del.addEventListener('click', function () { delUser(u.id, u.username); });
      ops.appendChild(reset);
      ops.appendChild(del);
      var disBtn = document.createElement('button');
      disBtn.textContent = u.disabled ? '启用' : '禁用';
      disBtn.addEventListener('click', function () { setUserDisabled(u.id, u.username, !u.disabled); });
      ops.appendChild(disBtn);
      // Phase 4-5 item 12: emergency MFA reset for an Admin who lost their
      // authenticator; SuperAdmin targets are refused server-side, so no
      // button is rendered for them.
      if (u.mfaEnabled && u.role !== 'SuperAdmin') {
        var mfaOff = document.createElement('button');
        mfaOff.textContent = '关闭 MFA';
        mfaOff.addEventListener('click', function () { disableUserMfa(u.id, u.username); });
        ops.appendChild(mfaOff);
      }
      tdOps.appendChild(ops);
    }
    tr.appendChild(tdOps);
    return tr;
  }
  function renderUsers(list) {
    var body = document.getElementById('userRows');
    if (!body) return;
    body.innerHTML = '';
    var count = document.getElementById('userCount');
    if (count) count.textContent = '共 ' + list.length + ' 位管理员';
    if (!list.length) {
      var tr = document.createElement('tr');
      var td = document.createElement('td');
      td.colSpan = 6;
      td.className = 'hint';
      td.textContent = '暂无管理员账号';
      tr.appendChild(td);
      body.appendChild(tr);
    } else {
      list.forEach(function (u) { body.appendChild(userRow(u)); });
    }
    filterUsers();
  }
  function loadUsers() {
    api('/api/auth/users', 'GET').then(function (r) {
      if (r.ok) renderUsers(Array.isArray(r.data) ? r.data : []);
      else flash(r.data.message || '刷新用户列表失败', true);
    });
  }
  window.filterUsers = function () {
    var body = document.getElementById('userRows');
    var input = document.getElementById('userSearch');
    if (!body || !input) return;
    var q = (input.value || '').trim().toLowerCase();
    var visible = 0;
    var rows = body.querySelectorAll('tr[data-username]');
    for (var i = 0; i < rows.length; i++) {
      var hit = !q || (rows[i].getAttribute('data-username') || '').toLowerCase().indexOf(q) >= 0;
      rows[i].style.display = hit ? '' : 'none';
      if (hit) visible++;
    }
    var empty = document.getElementById('userNoMatch');
    if (!visible && rows.length) {
      if (!empty) {
        empty = document.createElement('tr');
        empty.id = 'userNoMatch';
        var td = document.createElement('td');
        td.colSpan = 6;
        td.className = 'hint';
        td.textContent = '没有匹配的用户';
        empty.appendChild(td);
        body.appendChild(empty);
      }
      empty.style.display = '';
    } else if (empty) {
      empty.style.display = 'none';
    }
  };
  window.createUser = function () {
    var u = (document.getElementById('newUser').value || '').trim();
    var p = (document.getElementById('newPwd').value || '');
    if (!u || !p) { flash('用户名与密码都要填', true); return; }
    // Same rule as the server (trimmed length in runes >= 8): catch a short
    // password here instead of failing the round trip.
    if (Array.from(p.trim()).length < 8) { flash('密码至少 8 位', true); return; }
    api('/api/auth/users', 'POST', { username: u, password: p }).then(function (r) {
      if (r.ok) {
        document.getElementById('newUser').value = '';
        document.getElementById('newPwd').value = '';
        flash('已创建 ' + u);
        loadUsers();
      } else flash(r.data.message || '创建失败', true);
    });
  };
  var resetUserId = 0;
  window.openResetPwd = function (id, username) {
    resetUserId = id;
    document.getElementById('userPwdTitle').textContent = '重置密码 · ' + username;
    document.getElementById('userPwdName').textContent = username;
    document.getElementById('userPwdNew').value = '';
    var msg = document.getElementById('userPwdMsg');
    msg.style.display = 'none';
    document.getElementById('userPwdModal').style.display = '';
    document.getElementById('userPwdNew').focus();
  };
  window.doResetUserPwd = function () {
    var p = (document.getElementById('userPwdNew').value || '');
    if (Array.from(p.trim()).length < 8) { show('userPwdMsg', '密码至少 8 位'); return; }
    if (userOpBusy) return;
    userOpBusy = true;
    api('/api/auth/users/' + resetUserId + '/reset-password', 'POST', { password: p }).then(function (r) {
      userOpBusy = false;
      if (r.ok) {
        closeModal('userPwdModal');
        flash(r.data.message || '密码已重置');
        loadUsers();
      } else show('userPwdMsg', r.data.message || '重置失败');
    }).catch(function () { userOpBusy = false; });
  };
  // D3: delete confirmations use the custom ask() modal like every other
  // irreversible action; the native confirm() is not used here (no
  // modal-stacking reason to keep it). D5: this call also moves to subApi.
  window.delUser = function (id, username) {
    if (userOpBusy) return;
    ask('删除管理员', '确定删除管理员 ' + username + ' 吗？该账号将立即无法登录，此操作不可恢复。', 'delete', '', function () {
      userOpBusy = true;
      subApi('/api/auth/users/' + id, 'DELETE')
        .then(function (d) { userOpBusy = false; flash(d.message || '已删除'); loadUsers(); })
        .catch(function (e) { userOpBusy = false; flash(e.message || '删除失败', true); });
    });
  };
  // Phase 4-5 item 10: role change. The select reverts to its previous value
  // when the dialog is dismissed or the request fails, so the row never
  // shows a role the server refused (e.g. demoting the last SuperAdmin).
  // userOpBusy is the in-flight guard for the five user-admin ops (role,
  // disable/enable, MFA-off, delete, reset password): a second click while
  // a request is running is dropped instead of firing a duplicate POST
  // (the server would 400/404 it, but the flash would confuse).
  var userOpBusy = false;
  window.changeUserRole = function (id, username, sel) {
    var role = sel.value;
    var prev = sel.getAttribute('data-role') || 'Admin';
    if (role === prev) return;
    if (userOpBusy) { sel.value = prev; return; }
    var verb = role === 'SuperAdmin' ? '提升为超级管理员' : '降级为普通管理员';
    ask('更改角色', '确定把 ' + username + verb + ' 吗？该账号需重新登录，新角色立即生效。', 'confirm', '', function () {
      userOpBusy = true;
      api('/api/auth/users/' + id + '/role', 'POST', { role: role }).then(function (r) {
        userOpBusy = false;
        if (r.ok) { flash(r.data.message || '角色已更改'); loadUsers(); }
        else { flash(r.data.message || '更改失败', true); sel.value = prev; }
      }).catch(function () { userOpBusy = false; });
    }, function () { sel.value = prev; });
  };
  // Phase 4-5 item 11: suspend / resume. Disabling cuts the account off
  // immediately; enabling is restorative and needs no confirmation.
  window.setUserDisabled = function (id, username, disabled) {
    if (userOpBusy) return;
    if (!disabled) {
      userOpBusy = true;
      api('/api/auth/users/' + id + '/disabled', 'POST', { disabled: false }).then(function (r) {
        userOpBusy = false;
        if (r.ok) { flash(r.data.message || '已启用'); loadUsers(); }
        else flash(r.data.message || '启用失败', true);
      }).catch(function () { userOpBusy = false; });
      return;
    }
    ask('禁用账号', '确定禁用 ' + username + ' 吗？该账号将立即无法登录，所有已登录会话立即失效。', 'delete', '', function () {
      userOpBusy = true;
      api('/api/auth/users/' + id + '/disabled', 'POST', { disabled: true }).then(function (r) {
        userOpBusy = false;
        if (r.ok) { flash(r.data.message || '已禁用'); loadUsers(); }
        else flash(r.data.message || '禁用失败', true);
      }).catch(function () { userOpBusy = false; });
    });
  };
  // Phase 4-5 item 12: emergency MFA reset for an Admin who lost their
  // authenticator. The account must re-enroll from its own account settings.
  window.disableUserMfa = function (id, username) {
    if (userOpBusy) return;
    ask('关闭 MFA', '确定关闭 ' + username + ' 的 MFA 吗？关闭后该账号登录时不再要求动态码，需重新登录，并由本人在「个人设置」中重新绑定。', 'delete', '', function () {
      userOpBusy = true;
      api('/api/auth/users/' + id + '/mfa-disable', 'POST', {}).then(function (r) {
        userOpBusy = false;
        if (r.ok) { flash(r.data.message || 'MFA 已关闭'); loadUsers(); }
        else flash(r.data.message || '关闭失败', true);
      }).catch(function () { userOpBusy = false; });
    });
  };

  // ---------- LLM ----------
  var pfModels = [], pfActive = '', pfHasKey = false;
  // API Key is masked by default (revealSecrets flips the input to password on
  // open); the toggle lets the admin verify what they just typed, and only
  // affects this one input. closeModal clears the value via hideSecrets.
  window.togglePfKey = function () {
    var input = document.getElementById('pfKey');
    var btn = document.getElementById('pfKeyToggle');
    if (!input || !btn) return;
    if (input.type === 'password') { input.type = 'text'; btn.textContent = '隐藏'; }
    else { input.type = 'password'; btn.textContent = '显示'; }
  };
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
    pfHasKey = isEdit && btn.getAttribute('data-haskey') === '1';
    document.getElementById('pfKeyToggle').textContent = '显示';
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
    if (!isEdit) setRetryDefaults();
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
    // An incomplete config is still a valid draft, but saving one (especially
    // as default) silently breaks recognition/refill, so name what's missing
    // and confirm instead of failing only after the save.
    var missing = [];
    if (!payload.apiEndpoint) missing.push('接口地址');
    if (!payload.apiKey && !pfHasKey) missing.push('API Key');
    if (!payload.models.length) missing.push('模型');
    if (missing.length) {
      ask('保存未完成配置', '当前配置缺少：' + missing.join('、') + '。保存后将标记为「未完成」' +
        (payload.isDefault ? '，且作为默认提供商时链接识别与批量补料将无法使用。' : '，识别与补料暂不可用。') + '仍要保存吗？',
        '', '', function () { doSaveProvider(payload); });
      return;
    }
    doSaveProvider(payload);
  };
  function doSaveProvider(payload) {
    var btn = document.getElementById('pfSaveBtn');
    btn.disabled = true; btn.textContent = '保存中…';
    api('/api/admin/llm/configs', 'POST', payload).then(function (r) {
      btn.disabled = false; btn.textContent = '保存';
      if (r.ok) { closeModal('providerModal'); reloadSoon('已保存'); }
      else show('pfMsg', r.data.message || '保存失败');
    }).catch(function () { btn.disabled = false; btn.textContent = '保存'; });
  }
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
    }).catch(function () {
      btn.disabled = false; btn.textContent = t0;
      var el = document.getElementById('pfTestMsg');
      el.className = 'msg err';
      el.style.display = '';
      el.textContent = '✗ 检测失败：网络异常，请重试';
    });
  };
  // Card-level test: result goes to the tested card's own status line (not the
  // shared #llmMsg at the panel bottom), and the button is disabled while the
  // probe runs so double clicks can't fire duplicate probes.
  window.testProvider = function (id, btn) {
    var el = document.getElementById('providerTest-' + id);
    if (btn) { btn.disabled = true; btn.textContent = '检测中…'; }
    if (el) { el.className = 'msg provider-test'; el.style.display = ''; el.textContent = '检测中…'; }
    api('/api/admin/llm/test', 'POST', { id: id }).then(function (r) {
      if (btn) { btn.disabled = false; btn.textContent = '检测'; }
      if (!el) return;
      var ok = r.ok && r.data && r.data.ok;
      el.className = 'msg provider-test' + (ok ? '' : ' err');
      el.textContent = (ok ? '✓ 检测成功' : '✗ 检测失败') + '：' + ((r.data && r.data.message) || '') +
        (ok && r.data.latencyMs ? ' · ' + r.data.latencyMs + ' ms' : '');
    }).catch(function () {
      if (btn) { btn.disabled = false; btn.textContent = '检测'; }
      if (el) { el.className = 'msg provider-test err'; el.textContent = '✗ 检测失败：网络异常，请重试'; }
    });
  };
  // One-click test: the backend probes every saved provider once with its
  // currently selected model (concurrency capped server-side); each card
  // shows 检测中… up front, then its own success (latency) / failure reason.
  window.testAllProviders = function (btn) {
    var lines = document.querySelectorAll('[id^="providerTest-"]');
    var summary = document.getElementById('llmTestAllSummary');
    var singles = document.querySelectorAll('.provider-test-btn');
    if (btn) { btn.disabled = true; btn.textContent = '检测中…'; }
    singles.forEach(function (b) { b.disabled = true; });
    lines.forEach(function (el) {
      el.className = 'msg provider-test'; el.style.display = ''; el.textContent = '检测中…';
    });
    if (summary) {
      summary.className = 'msg'; summary.style.display = '';
      summary.textContent = '检测中… 0/' + lines.length;
    }
    function finish() {
      if (btn) { btn.disabled = false; btn.textContent = '一键检测'; }
      singles.forEach(function (b) { b.disabled = false; });
    }
    api('/api/admin/llm/test-all', 'POST', {}).then(function (r) {
      finish();
      if (!r.ok || !r.data || !r.data.results) {
        var msg = (r.data && r.data.message) || '检测失败';
        lines.forEach(function (el) {
          el.className = 'msg provider-test err';
          el.textContent = '✗ 检测失败：' + msg;
        });
        if (summary) { summary.className = 'msg err'; summary.textContent = '检测失败：' + msg; }
        return;
      }
      r.data.results.forEach(function (res) {
        var el = document.getElementById('providerTest-' + res.id);
        if (!el) return;
        el.className = 'msg provider-test' + (res.ok ? '' : ' err');
        el.style.display = '';
        el.textContent = (res.ok ? '✓ 模型可用' : '✗ 检测失败') +
          (res.model ? '（' + res.model + '）' : '') +
          (res.ok ? '' : '：' + (res.message || '')) +
          (res.latencyMs ? ' · ' + res.latencyMs + ' ms' : '');
      });
      if (summary) {
        summary.className = 'msg' + (r.data.okCount === r.data.total ? '' : ' err');
        summary.textContent = '成功 ' + r.data.okCount + '/' + r.data.total;
      }
    }).catch(function () {
      finish();
      lines.forEach(function (el) {
        el.className = 'msg provider-test err';
        el.textContent = '✗ 检测失败：网络异常，请重试';
      });
      if (summary) { summary.className = 'msg err'; summary.textContent = '检测失败：网络异常'; }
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
  window.delProvider = function (btn) {
    var id = Number(btn.getAttribute('data-id'));
    var name = btn.getAttribute('data-name') || '';
    var isDefault = btn.getAttribute('data-default') === '1';
    var total = Number(btn.getAttribute('data-total') || '1');
    // Deleting the default silently promotes another provider (backend), and
    // deleting the only provider leaves recognition/refill with no default —
    // name the consequence in the confirm instead of a generic prompt.
    var msg;
    if (isDefault && total > 1) {
      msg = '确定删除默认提供商「' + name + '」吗？删除后，另一提供商将自动成为默认提供商；已配置的密钥会一并删除。';
    } else if (isDefault) {
      msg = '确定删除默认提供商「' + name + '」吗？这是唯一的提供商，删除后将没有默认提供商，链接识别与批量补料将无法使用，直到配置新的提供商；已配置的密钥会一并删除。';
    } else {
      msg = '确定删除提供商「' + name + '」吗？已配置的密钥会一并删除。';
    }
    ask('删除提供商', msg, 'delete', '', function () {
      api('/api/admin/llm/configs/' + id, 'DELETE').then(function (r) {
        if (r.ok) reloadSoon('已删除'); else flash(r.data.message || '删除失败', true);
      });
    });
  };

  // ---------- Account ----------
  var mfaSecretText = '';
  var mfaSetupBusy = false;
  function showMfaSetup(r) {
    mfaSecretText = r.data.secret;
    document.getElementById('mfaSecret').textContent = mfaSecretText;
    var qr = document.getElementById('mfaQrUri');
    if (qr) qr.textContent = r.data.qrUri || '';
    var img = document.getElementById('mfaQrImg');
    if (img) {
      if (r.data.qrImage) { img.src = r.data.qrImage; img.style.display = ''; }
      else img.style.display = 'none';
    }
    document.getElementById('mfaSetup').style.display = '';
    document.getElementById('mfaEnableBtn').style.display = 'none';
  }
  function mfaSetupPassword() {
    var el = document.getElementById('mfaPwdSetup');
    return el ? el.value || '' : '';
  }
  window.mfaStart = function () {
    if (mfaSetupBusy) return;
    var pwd = mfaSetupPassword();
    if (!pwd) { show('mfaMsg', '请输入当前密码'); return; }
    mfaSetupBusy = true;
    api('/api/auth/mfa/setup', 'POST', { password: pwd }).then(function (r) {
      mfaSetupBusy = false;
      if (!r.ok || !r.data.secret) { show('mfaMsg', (r.data && r.data.message) || '获取密钥失败'); return; }
      showMfaSetup(r);
    });
  };
  // Regenerate the pending secret (e.g. the authenticator entry was lost).
  // The old secret and QR code become invalid immediately, so confirm first.
  window.mfaRegenerate = function () {
    if (!mfaSetupPassword()) { show('mfaMsg', '请输入当前密码'); return; }
    ask('重新生成密钥', '重新生成后，之前显示的密钥和二维码立即作废，已录入验证器 App 的旧条目将无法使用。确定重新生成吗？', 'delete', '', function () {
      if (mfaSetupBusy) return;
      mfaSetupBusy = true;
      api('/api/auth/mfa/setup', 'POST', { regenerate: true, password: mfaSetupPassword() }).then(function (r) {
        mfaSetupBusy = false;
        if (!r.ok || !r.data.secret) { show('mfaMsg', (r.data && r.data.message) || '重新生成失败'); return; }
        showMfaSetup(r);
        flash('已重新生成，请用新二维码或新密钥重新添加');
      });
    });
  };
  window.mfaCancel = function () {
    document.getElementById('mfaSetup').style.display = 'none';
    document.getElementById('mfaEnableBtn').style.display = '';
    var pwdEl = document.getElementById('mfaPwdSetup');
    if (pwdEl) pwdEl.value = '';
    var codeEl = document.getElementById('mfaCode');
    if (codeEl) codeEl.value = '';
    mfaSecretText = '';
  };
  window.copySecret = function () {
    if (!mfaSecretText) return;
    copyText(mfaSecretText, function () { flash('已复制密钥'); });
  };
  window.copyQrUri = function () {
    var el = document.getElementById('mfaQrUri');
    if (!el || !el.textContent) return;
    copyText(el.textContent, function () { flash('已复制绑定链接'); });
  };
  // Show/hide toggle for a page-level password field (notify secrets). Unlike
  // the modal data-secret inputs, these are not touched by hideSecrets() /
  // revealSecrets(), so opening or closing a modal never wipes them.
  window.toggleSecret = function (inputId, btnId) {
    var input = document.getElementById(inputId);
    var btn = document.getElementById(btnId);
    if (!input || !btn) return;
    if (input.type === 'password') { input.type = 'text'; btn.textContent = '隐藏'; }
    else { input.type = 'password'; btn.textContent = '显示'; }
  };
  var mfaVerifyBusy = false;
  window.mfaConfirm = function () {
    if (mfaVerifyBusy) return;
    var code = (document.getElementById('mfaCode').value || '').trim();
    if (!code) { show('mfaMsg', '请输入动态码'); return; }
    var pwd = mfaSetupPassword();
    if (!pwd) { show('mfaMsg', '请输入当前密码'); return; }
    mfaVerifyBusy = true;
    var btn = document.getElementById('mfaConfirmBtn');
    if (btn) btn.disabled = true;
    api('/api/auth/mfa/verify', 'POST', { code: code, password: pwd }).then(function (r) {
      mfaVerifyBusy = false;
      if (btn) btn.disabled = false;
      if (r.ok) reloadSoon('MFA 已开启', 700);
      else show('mfaMsg', r.data.message || '验证失败');
    }).catch(function () {
      mfaVerifyBusy = false;
      if (btn) btn.disabled = false;
      show('mfaMsg', '网络异常，请重试');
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
    apiBlob('/api/admin/export/package', { password: pwd }).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok) { show('exportMsg', r.data.message || '导出失败'); return; }
      var a = document.createElement('a');
      a.href = URL.createObjectURL(r.blob);
      var d = new Date();
      var ymd = d.getFullYear() + String(d.getMonth() + 1).padStart(2, '0') + String(d.getDate()).padStart(2, '0');
      a.download = 'durlinks-demo-export-' + ymd + '.zip';
      document.body.appendChild(a); a.click(); a.remove();
      setTimeout(function () { URL.revokeObjectURL(a.href); }, 4000);
      document.getElementById('exportPwd').value = '';
      flash('导出包已生成，开始下载');
    }).catch(function () { btn.disabled = false; btn.textContent = t0; });
  };
  window.importPackage = function () {
    var fileInput = document.getElementById('importPkgFile');
    var file = fileInput && fileInput.files ? fileInput.files[0] : null;
    if (!file) { show('importMsg', '请先选择备份包文件（.zip）'); return; }
    var pwd = document.getElementById('importPkgPwd').value || '';
    if (!pwd) { show('importMsg', '请输入当前密码'); return; }
    var lib = document.getElementById('importPkgLib');
    var makeFd = function () {
      var fd = new FormData();
      fd.append('file', file);
      fd.append('password', pwd);
      if (lib && lib.value) fd.append('libraryId', lib.value);
      return fd;
    };
    var btn = document.getElementById('importPkgBtn');
    var t0 = btn.textContent;
    btn.disabled = true; btn.textContent = '预演中…';
    apiForm('/api/admin/import/package?dryRun=1', makeFd()).then(function (r) {
      btn.disabled = false; btn.textContent = t0;
      if (!r.ok || !r.data.dryRun) { show('importMsg', r.data.message || '预演失败'); return; }
      showDryReport('pkgDryReport', r.data, function () {
        btn.disabled = true; btn.textContent = '正在恢复…';
        apiForm('/api/admin/import/package', makeFd()).then(function (r2) {
          btn.disabled = false; btn.textContent = t0;
          show('importMsg', r2.data.message || (r2.ok ? '导入完成' : '导入失败'));
          if (r2.ok) {
            fileInput.value = '';
            document.getElementById('importPkgPwd').value = '';
            flash(r2.data.message || '导入完成');
          }
        }).catch(function () { btn.disabled = false; btn.textContent = t0; show('importMsg', '导入失败，请重试'); });
      });
    }).catch(function () { btn.disabled = false; btn.textContent = t0; show('importMsg', '预演失败，请重试'); });
  };
  // Live password feedback while typing: length, match and same-as-current.
  // The save-time checks in changePwd stay as the authority; this only surfaces
  // problems earlier, in the hint line under the confirm box.
  window.pwdLiveCheck = function () {
    var o = document.getElementById('oldPwd').value || '';
    var n1 = document.getElementById('newPwd1').value || '';
    var n2 = document.getElementById('newPwd2').value || '';
    var hint = document.getElementById('pwdHint');
    if (!hint) return;
    var msg = '';
    // Same rule as the server and as create/reset (trimmed length in runes):
    // n1.length counts UTF-16 code units, so 4 CJK chars would wrongly pass.
    if (n1 && Array.from(n1.trim()).length < 8) msg = '新密码至少 8 位';
    else if (n1 && o && n1 === o) msg = '新密码不能与当前密码相同';
    else if (n1 && n2 && n1 !== n2) msg = '两次新密码不一致';
    else if (n1 && Array.from(n1.trim()).length >= 8 && n2 && n1 === n2) msg = '✓ 两次输入一致，可以保存';
    hint.style.display = msg ? '' : 'none';
    hint.textContent = msg;
  };
  window.changePwd = function () {
    var o = document.getElementById('oldPwd').value || '';
    var n1 = document.getElementById('newPwd1').value || '';
    var n2 = document.getElementById('newPwd2').value || '';
    if (!o || !n1) { show('pwdMsg', '请填写完整'); return; }
    if (n1 !== n2) { show('pwdMsg', '两次新密码不一致'); return; }
    if (Array.from(n1.trim()).length < 8) { show('pwdMsg', '新密码至少 8 位'); return; }
    if (n1 === o) { show('pwdMsg', '新密码不能与当前密码相同'); return; }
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
  function bindColResizer() {
    var table = document.querySelector('.links-grid');
    if (!table || table.dataset.colBound) return;
    table.dataset.colBound = '1';
    var cols = table.querySelectorAll('colgroup col');
    var heads = table.querySelectorAll('thead th');
    if (!cols.length || cols.length !== heads.length) return;

    // v2: 操作 collapsed to the 更多 button (2026-12-16); widths saved
    // under v1 would resurrect the old wide 操作 column at the same
    // column count, so they are deliberately not read.
    // Per-view key: publish and featured are both 13 columns since the
    // checkbox column landed on featured/categories, so a shared key
    // would apply one page's widths to the other.
    var STORE_KEY = 'durlinks_link_col_widths_v3_' +
      (new URLSearchParams(location.search).get('view') || 'publish');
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
    /* The last column is 操作: its buttons must always fit, so its floor
       is the template default width (publish/featured/categories differ).
       --ops-w mirrors the applied width so the sticky 编辑 column keeps
       sitting flush against 操作 while scrolling or after a drag. */
    var opsMin = defaults[defaults.length - 1] || 190;
    function applyWidths(list) {
      for (var j = 0; j < cols.length; j++) {
        if (list[j] > 0) cols[j].style.width = (j === cols.length - 1 ? Math.max(list[j], opsMin) : list[j]) + 'px';
      }
      if (list[list.length - 1] > 0) {
        table.style.setProperty('--ops-w', Math.max(list[list.length - 1], opsMin) + 'px');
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
      if (!drag || !document.contains(table)) return;
      var min = drag.idx === 0 ? 28 : (drag.idx === cols.length - 1 ? opsMin : 48);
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
  }
  bindColResizer();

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
  var subQuery = '', subSelected = makePageSel({ idOf: function (b) { return Number(b.getAttribute('data-subid')); } }), subSearchTimer = null;
  var subRecogBatchRunning = false, subRecogBatchRun = 0, subAutoRecognize = false;
  // subRecogMap holds the recognition results currently displayed in the
  // batch modal, keyed by link id (1C): when the reviewer checks "采用 AI
  // 识别结果" and approves, exactly these values are sent to the backend.
  // Results are archived server-side per pending entry (AiRecogJson), so
  // reopening the batch restores the preview into this map without a
  // second model call; only pending, non-stale results are stashed.
  var subRecogMap = {};
  // subEditId is the pending submission link currently open in the shared
  // link editor (0 = not a review edit). Declared here with the other
  // submission state; closeModal and the editor functions read it through
  // the same closure.
  var subEditId = 0;
  // subReviewInPlace: the batch dialog was opened from a pending row's
  // 去审核 entry on publish/featured/categories (not from the 前端管理
  // list). A decision then closes the dialog and syncs the list behind
  // it in place instead of reloading the batch list.
  var subReviewInPlace = false;
  // finishInPlaceReview closes the dialog after an in-place decision
  // and refreshes the current list rows behind it (no reload/flash).
  function finishInPlaceReview() {
    subReviewInPlace = false;
    closeModal('subBatchModal');
    refreshPublishBackground(location.href).then(function (ok) {
      if (!ok) flash('已处理，列表未能同步，请刷新页面查看', true);
    });
  }
  // lfManualOkInitial is the 人工可用 switch value as loaded into the
  // shared link editor (null = not loaded / new-link form). The save
  // payload carries manualOk only when the switch differs from it.
  var lfManualOkInitial = null;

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

  // Item badges must not reuse stateBadge: an item's SubmissionState uses
  // 1=pending / 2=approved / 3=rejected, while a batch status uses 0=pending /
  // 1=approved / 2=rejected / 3=partial. Reusing stateBadge showed every
  // pending item as "已通过" in the detail dialog.
  function itemStateBadge(s) {
    var cls = s === 2 ? 'ok' : s === 3 ? 'no' : 'wait';
    var text = s === 2 ? '已通过' : s === 3 ? '已拒绝' : '待审核';
    return '<span class="sub-state ' + cls + '">' + text + '</span>';
  }

  function subEmptyText() {
    if (subQuery) return '没有匹配「' + subQuery + '」的投稿，换个关键词试试。';
    switch (subState) {
      case 1: return '还没有已通过的投稿。';
      case 2: return '还没有已拒绝的投稿。';
      case 3: return '还没有部分通过的投稿。部分通过指同一投稿内部分条目通过、部分拒绝。';
      default: return '没有待审核的投稿，新投稿提交后会显示在这里。';
    }
  }

  function subUpdateBatchBar() {
    var n = subSelected.count();
    var c = document.getElementById('subSelCount');
    if (c) c.textContent = String(n);
    var ap = document.getElementById('subBatchApproveBtn');
    if (ap) ap.disabled = n === 0;
    var rj = document.getElementById('subBatchRejectBtn');
    if (rj) rj.disabled = n === 0;
    var cl = document.getElementById('subClearSelBtn');
    if (cl) cl.disabled = n === 0;
    var rc = document.getElementById('subBatchRecognizeBtn');
    if (rc) rc.disabled = n === 0 || subRecogBatchRunning;
    // 全选框三态按当页勾选同步（跨页勾选不影响当页全选框）。
    syncTriState(document.getElementById('subCheckAll'), document.querySelectorAll('#subBatchList input[data-subid]'));
  }

  window.subToggleOne = function (cb) {
    var id = Number(cb.getAttribute('data-subid'));
    subSelected.set(id, cb.checked);
    subUpdateBatchBar();
  };

  window.subToggleAll = function (checked) {
    subSelected.toggleAll(document.querySelectorAll('#subBatchList input[data-subid]'), checked);
    subUpdateBatchBar();
  };

  window.subClearSel = function () {
    subSelected.clear();
    var boxes = document.querySelectorAll('#subBatchList input[data-subid]');
    for (var i = 0; i < boxes.length; i++) boxes[i].checked = false;
    var all = document.getElementById('subCheckAll');
    if (all) all.checked = false;
    subUpdateBatchBar();
  };

  window.loadBatches = function () {
    var list = document.getElementById('subBatchList');
    var line = document.getElementById('subTotalLine');
    if (!list) return;
    list.innerHTML = '<div class="sub-empty">正在加载…</div>';
    subApi('/api/admin/submissions/batches?state=' + subState + '&page=' + subPage + '&size=' + subSize + '&q=' + encodeURIComponent(subQuery), 'GET')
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
        var badge = document.getElementById('subIpRuleCount');
        if (badge) badge.textContent = (d.ipRules > 0) ? String(d.ipRules) : '';
        // 跨页保留：只有换 Tab（状态）或改搜索词才清空勾选（筛选签名变了）；
        // 翻页、改每页条数签名不变，勾选保留（见 makePageSel）。
        if (subSelected.clearIfFilterChanged(subState + '|' + subQuery)) subClearSel();
        subUpdateBatchBar();
        var bar = document.getElementById('subBatchBar');
        if (bar) bar.style.display = subState === 0 ? '' : 'none';
        if (!items.length) {
          list.innerHTML = '<div class="sub-empty">' + esc(subEmptyText()) + '</div>';
          var pg0 = document.getElementById('subBatchPager');
          if (pg0) pg0.style.display = 'none';
          return;
        }
        var selectable = subState === 0;
        var html = '<div class="table-scroll"><table class="grid sub-batch"><colgroup>' +
          (selectable
            ? '<col style="width:4%"><col style="width:9%"><col style="width:11%"><col style="width:12%"><col style="width:7%">'
            : '<col style="width:9%"><col style="width:11%"><col style="width:13%"><col style="width:7%">') +
          '<col style="width:25%"><col style="width:10%"><col style="width:8%"><col style="width:14%"></colgroup>' +
          '<thead><tr>' + (selectable ? '<th class="sel"><input type="checkbox" id="subCheckAll" onchange="subToggleAll(this.checked)" aria-label="全选本页"></th>' : '') +
          '<th>投稿ID</th><th>提交时间</th><th>提交 IP</th><th>条数</th><th>内容</th>' +
          '<th>发布库</th><th>状态</th><th>操作</th></tr></thead><tbody>';
        for (var i = 0; i < items.length; i++) {
          var b = items[i];
          html += '<tr>' +
            (selectable ? '<td class="sel"><input type="checkbox" data-subid="' + b.id + '"' + (subSelected.has(b.id) ? ' checked' : '') + ' onchange="subToggleOne(this)" aria-label="选择投稿 ' + esc(b.code) + '"></td>' : '') +
            '<td class="nowrap"><b>' + esc(b.code) + '</b></td>' +
            '<td class="nowrap" title="' + esc(b.createdFull || b.createdAt) + '">' + esc(b.createdAt) + '</td>' +
            '<td class="nowrap"><a href="javascript:void(0)" class="sub-ip-link" title="填入 IP 规则表单" onclick="subGotoIp(\'' + escJs(b.ip) + '\')">' + esc(b.ip) + '</a></td>' +
            '<td>' + b.itemCount + '</td>' +
            '<td><div class="sub-title" title="' + esc(b.preview || '') + '" onclick="openBatch(' + b.id + ')">' + esc(b.preview || '') +
            (b.itemCount > 1 ? ' <span class="sub-more">共 ' + b.itemCount + ' 条</span>' : '') + '</div></td>' +
            '<td>' + esc(b.libraryName || '') + '</td>' +
            '<td>' + stateBadge(b.status) + '</td>' +
            '<td class="row-actions"><button onclick="openBatchAndRecognize(' + b.id + ')">AI 识别</button>' +
            '<button onclick="openBatch(' + b.id + ')">查看</button>' +
            (b.status === 0 ? '<button onclick="decideBatchId(' + b.id + ',1)">通过</button>' +
              '<button class="danger" onclick="decideBatchId(' + b.id + ',0)">拒绝</button>' : '') +
            '</td></tr>';
        }
        html += '</tbody></table></div>';
        list.innerHTML = html;
        subUpdateBatchBar();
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

  // Row-level entry: open the detail dialog and auto-run the same in-dialog
  // recognition (recognizeSubBatch), instead of a second results view.
  window.openBatchAndRecognize = function (id) {
    subAutoRecognize = true;
    openBatch(id);
  };

  // Every field in the two review columns shows at most FOLD_LIMIT
  // characters; longer values fold behind an explicit 展开/收起 toggle.
  // (Named toggleFoldText, not toggleFold: that name belongs to the
  // nav/library column fold defined near the top of this file.)
  var FOLD_LIMIT = 50;
  // URL / 附属链接 get a wider budget: links are long by nature.
  var FOLD_LIMIT_LINK = 100;
  function foldChars(str) { return Array.from(String(str == null ? '' : str)); }
  function foldTrunc(str, limit) {
    var chars = foldChars(str);
    return chars.length <= limit ? String(str) : chars.slice(0, limit).join('') + '…';
  }
  // foldWrapHTML wraps a short (<=limit chars) and a full rendering of
  // the same value; plain is the value's plain-text form for the
  // threshold. limit defaults to FOLD_LIMIT.
  function foldWrapHTML(plain, shortHTML, fullHTML, limit) {
    if (foldChars(plain).length <= (limit || FOLD_LIMIT)) return fullHTML;
    return '<span class="fold-text folded"><span class="fold-short">' + shortHTML + '</span>' +
      '<span class="fold-full">' + fullHTML + '</span></span>' +
      '<button type="button" class="fold-toggle" onclick="toggleFoldText(this)">展开</button>';
  }
  // foldPlainHTML is the plain-text field case （形式/分组/平台/版本/备注…).
  function foldPlainHTML(value) {
    var v = String(value == null ? '' : value);
    if (!v) return '—';
    return foldWrapHTML(v, esc(foldTrunc(v, FOLD_LIMIT)), esc(v));
  }
  // foldLinkHTML truncates the visible text at FOLD_LIMIT_LINK chars;
  // the link stays clickable in both states.
  function foldLinkHTML(url) {
    var u = String(url == null ? '' : url);
    var a = function (text) {
      return '<a href="' + esc(u) + '" target="_blank" rel="noopener noreferrer">' + esc(text) + '</a>';
    };
    return foldWrapHTML(u, a(foldTrunc(u, FOLD_LIMIT_LINK)), a(u), FOLD_LIMIT_LINK);
  }
  // foldTagsHTML caps the whole tag row at 50 plain chars ("#tag " per
  // tag); the folded state keeps as many whole chips as fit, plus ….
  function foldTagsHTML(tags) {
    var list = (tags || []).filter(function (t) { return (t || '').trim() !== ''; });
    if (!list.length) return '—';
    var chip = function (t) { return '<span class="sub-tag">#' + esc(t) + '</span>'; };
    var plain = list.map(function (t) { return '#' + t; }).join(' ');
    var budget = FOLD_LIMIT, short = '';
    for (var i = 0; i < list.length; i++) {
      var cost = foldChars('#' + list[i]).length + (i ? 1 : 0);
      if (cost > budget) {
        // A single over-long tag still shows, truncated to the budget.
        if (!short) short = chip(foldTrunc('#' + list[i], budget).replace(/^#/, ''));
        short += ' …';
        break;
      }
      budget -= cost;
      short += (short ? ' ' : '') + chip(list[i]);
      if (i === list.length - 1) break;
      if (budget <= 1) { short += ' …'; break; }
    }
    return foldWrapHTML(plain, short, list.map(chip).join(' '));
  }
  // foldSubLinksHTML caps the 附属链接 field at FOLD_LIMIT_LINK plain
  // chars across
  // all links; folded links stay clickable, each truncated to the
  // remaining budget.
  function foldSubLinksHTML(subs) {
    var list = (subs || []).filter(function (u) { return (u || '').trim() !== ''; });
    if (!list.length) return '—';
    var link = function (u, text) {
      return '<div><a href="' + esc(u) + '" target="_blank" rel="noopener noreferrer">' + esc(text) + '</a></div>';
    };
    var plain = list.join(' ');
    var budget = FOLD_LIMIT_LINK, short = '';
    for (var i = 0; i < list.length; i++) {
      var len = foldChars(list[i]).length + (i ? 1 : 0);
      if (len <= budget) {
        budget -= len;
        short += link(list[i], list[i]);
        if (i < list.length - 1 && budget <= 1) { short += '<div>…</div>'; break; }
      } else {
        short += link(list[i], foldTrunc(list[i], Math.max(budget - (i ? 1 : 0), 1)));
        break;
      }
    }
    return foldWrapHTML(plain, short, list.map(function (u) { return link(u, u); }).join(''), FOLD_LIMIT_LINK);
  }
  window.toggleFoldText = function (btn) {
    var t = btn.previousElementSibling;
    if (!t) return;
    var folded = t.classList.toggle('folded');
    btn.textContent = folded ? '展开' : '收起';
  };
  // toggleAdoptFields is the per-entry 全选/取消 for the 采用的内容
  // chips: only this entry's checkboxes (data-linkid) are touched.
  window.toggleAdoptFields = function (linkId, checked) {
    document.querySelectorAll('.recog-adopt-field[data-linkid="' + linkId + '"]')
      .forEach(function (b) { b.checked = !!checked; });
  };
  // setAdoptMode flips the per-entry 覆盖原内容/追加到原内容 toggle
  // (default 覆盖）: edit-prefill and approval adoption both follow it.
  window.setAdoptMode = function (linkId, mode) {
    document.querySelectorAll('.recog-adopt-mode[data-linkid="' + linkId + '"] button')
      .forEach(function (b) {
        var on = b.getAttribute('data-mode') === mode;
        b.classList.toggle('on', on);
        b.setAttribute('aria-pressed', on ? 'true' : 'false');
      });
  };
  function recogAdoptMode(linkId) {
    var on = document.querySelector('.recog-adopt-mode[data-linkid="' + linkId + '"] button.on');
    return on && on.getAttribute('data-mode') === 'append' ? 'append' : 'overwrite';
  }

  // batchItemInnerHTML builds one review entry as a compact two-column
  // block (without the outer .batch-item div): left 投稿内容， right
  // AI 识别的内容 + 采用的内容 (the .batch-recog area, filled by
  // renderRecogResult). Shared by the initial render and the in-place
  // refresh after a manual edit.
  function batchItemInnerHTML(it, idx) {
    // Per-item review (item 4): pending items get their own edit / approve /
    // reject buttons; decided items show only the state badge.
    var itemPending = it.state !== 2 && it.state !== 3;
    return '<div class="batch-item-head"><b>' + (idx + 1) + '. ' + esc(it.title) + '</b>' +
      '<span class="batch-item-right">' + itemStateBadge(it.state) +
      (itemPending ? '<span class="batch-item-actions"><button onclick="editSubItem(' + it.id + ')">编辑</button>' +
      '<button onclick="decideItem(' + it.id + ',1)">通过</button>' +
      '<button class="danger" onclick="decideItem(' + it.id + ',0)">拒绝</button></span>' : '') +
      '</span></div>' +
      '<div class="batch-item-cols">' +
      '<section class="batch-col batch-col-sub">' +
      '<div class="batch-col-title">投稿内容</div>' +
      '<div class="batch-item-grid">' +
      '<div><label>链接形式</label><div>' + foldPlainHTML(it.linkType) + '</div></div>' +
      '<div><label>分组</label><div>' + foldPlainHTML(it.groupName) + '</div></div>' +
      '<div><label>平台</label><div>' + foldPlainHTML(it.platform) + '</div></div>' +
      '<div><label>版本</label><div>' + foldPlainHTML(it.version) + '</div></div>' +
      '<div class="span2"><label>URL</label><div>' + foldLinkHTML(it.url) + '</div></div>' +
      '<div class="span2"><label>标签</label><div>' + foldTagsHTML(it.tags) + '</div></div>' +
      '<div class="span2"><label>备注</label><div>' + foldPlainHTML(it.remark) + '</div></div>' +
      '<div class="span2"><label>附属链接</label><div>' + foldSubLinksHTML(it.subLinks) + '</div></div>' +
      '</div></section>' +
      '<section class="batch-col batch-col-ai">' +
      '<div class="batch-recog" id="sub-recog-' + it.id + '">' +
      '<div class="batch-col-title">AI 识别的内容</div>' +
      '<span class="hint">尚未识别，点上方「AI 识别」生成</span>' +
      '</div></section>' +
      '</div>';
  }

  window.openBatch = function (id, focusLinkId, inPlace) {
    subCurrent = id;
    subReviewInPlace = !!inPlace;
    // A new batch starts with no recognition results: clear the stash and
    // the adopt checkbox (unchecked + disabled) so nothing stale can leak
    // into this batch's approval.
    subRecogMap = {};
    var adoptLabel0 = document.getElementById('subAdoptAiLabel');
    var adoptBox0 = document.getElementById('subAdoptAi');
    if (adoptLabel0) adoptLabel0.style.display = 'none';
    if (adoptBox0) { adoptBox0.checked = false; adoptBox0.disabled = true; }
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
          '<span id="subBatchStateBadge">' + stateBadge(b.status) + '</span></div>' +
          '<div class="batch-recog-bar"><button class="primary" id="subRecogBtn" onclick="recognizeSubBatch()">AI 识别</button>' +
          '<span id="subRecogStatus" class="hint"></span></div>';
        for (var i = 0; i < items.length; i++) {
          var it = items[i];
          html += '<div class="batch-item" data-linkid="' + it.id + '">' +
            batchItemInnerHTML(it, i) + '</div>';
        }
        body.innerHTML = html;
        // Opened via a pending row's 去审核 entry (in place, or the
        // ?batch=&link= deep link): highlight that link inside the
        // batch and scroll it into view.
        if (focusLinkId > 0) {
          var focusEl = body.querySelector('.batch-item[data-linkid="' + focusLinkId + '"]');
          if (focusEl) {
            focusEl.classList.add('review-focus');
            focusEl.scrollIntoView({ block: 'center' });
          }
        }
        // Restore archived recognition previews (识别→关闭→重开仍在）:
        // pending + fresh archives go back into subRecogMap so 采用勾选
        // and 编辑预填 work exactly as right after recognition; stale
        // ones (URL changed since) only show the expired hint.
        var restored = 0;
        items.forEach(function (it) {
          if (it.aiRecog && it.aiRecog.hasInfo) {
            renderRecogResult(it.aiRecog, it.aiRecogStale);
            if (!it.aiRecogStale && it.state === 1) { subRecogMap[it.id] = it.aiRecog; restored++; }
          }
        });
        if (restored > 0) {
          var st0 = document.getElementById('subRecogStatus');
          if (st0) st0.textContent = '已恢复上次 AI 识别结果 ' + restored + ' 条，可直接采用/编辑，或重新识别';
          updateAdoptBox();
        }
        if (subAutoRecognize) { subAutoRecognize = false; recognizeSubBatch(); }
        var canAct = b.status === 0;
        document.getElementById('subBatchApprove').style.display = canAct ? '' : 'none';
        document.getElementById('subBatchReject').style.display = canAct ? '' : 'none';
        // A recognition run left over from a previous batch (or a dialog
        // closed mid-recognition) may have left the decide buttons disabled;
        // a fresh batch always starts with them enabled.
        document.getElementById('subBatchApprove').disabled = false;
        document.getElementById('subBatchReject').disabled = false;
        // The adopt checkbox makes sense while entries are still pending
        // (batch pending or partially approved, status 3 — S1); it stays
        // disabled until recognition yields at least one result.
        var adoptLabel = document.getElementById('subAdoptAiLabel');
        if (adoptLabel) adoptLabel.style.display = (canAct || b.status === 3) ? '' : 'none';
      })
      .catch(function (e) {
        subAutoRecognize = false;
        body.innerHTML = '<div class="sub-empty">' + esc(e.message) + '</div>';
      });
  };

  // RECOG_FIELDS is the adoptable field list of a recognition result, in
  // display order. Keys match the backend aiAdoptItem field names.
  var RECOG_FIELDS = [
    { key: 'title', label: '标题' },
    { key: 'summary', label: '摘要' },
    { key: 'linkType', label: '链接形式' },
    { key: 'groupName', label: '分组' },
    { key: 'platform', label: '平台' },
    { key: 'version', label: '版本' },
    { key: 'tags', label: '标签' },
    { key: 'remark', label: '备注' },
    { key: 'memoryPoint', label: '记忆点' },
    { key: 'extractCode', label: '提取码' },
    { key: 'expireAt', label: '有效期' },
    { key: 'subLinks', label: '附属链接' }
  ];
  // recogFieldValue renders one field's AI value (escaped HTML, folded
  // at 50 chars like the left column), or '' when the recognition
  // produced nothing for it.
  function recogFieldValue(r, key) {
    if (key === 'tags') {
      var tags = (r.tags || []).filter(function (t) { return (t || '').trim() !== ''; });
      return tags.length ? foldTagsHTML(tags) : '';
    }
    if (key === 'subLinks') {
      var subs = (r.subLinks || []).filter(function (u) { return (u || '').trim() !== ''; });
      return subs.length ? foldSubLinksHTML(subs) : '';
    }
    var v = (r[key] || '').trim();
    return v ? foldPlainHTML(v) : '';
  }
  // recogCheckedFields reads the per-field checkboxes currently painted
  // for one entry; null when no checkboxes are in the DOM (result not
  // displayed), which callers treat as "all fields" for prefill and as
  // "nothing" for the adopt payload.
  function recogCheckedFields(linkId) {
    var boxes = document.querySelectorAll('.recog-adopt-field[data-linkid="' + linkId + '"]');
    if (!boxes.length) return null;
    var out = [];
    boxes.forEach(function (b) { if (b.checked) out.push(b.getAttribute('data-field')); });
    return out;
  }

  // renderRecogResult paints one recognition result into the entry's
  // right column — AI 识别的内容 on top (long values fold behind
  // 展开/收起）, 采用的内容 below. Shared by a fresh recognition run
  // and by restoring the server-side archive when the batch is
  // reopened. Stale archives (the entry URL changed after recognition)
  // show the expired hint instead of the draft, and are never stashed
  // for adoption/prefill.
  function renderRecogResult(r, stale) {
    var box = document.getElementById('sub-recog-' + r.linkId);
    if (!box) return;
    if (stale) {
      box.innerHTML = '<div class="batch-col-title">AI 识别的内容</div>' +
        '<span class="hint">AI 识别结果已失效（URL 已变更），请重新识别</span>';
      return;
    }
    if (!r.hasInfo) {
      box.innerHTML = '<div class="batch-col-title">AI 识别的内容</div>' +
        '<span class="hint">未识别出信息' + (r.reason ? '（' + esc(r.reason) + '）' : '') + '</span>';
      return;
    }
    var when = '';
    if (r.recognizedAt) {
      var d = new Date(r.recognizedAt);
      if (!isNaN(d.getTime())) {
        var pad = function (n) { return (n < 10 ? '0' : '') + n; };
        when = ' <span class="batch-col-when">' + pad(d.getMonth() + 1) + '-' + pad(d.getDate()) + ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes()) + '</span>';
      }
    }
    var values = '', checks = '';
    // Per-field adopt checkboxes, all checked by default: approval and
    // edit-prefill only take the checked fields, unchecked fields keep
    // the submitted values. Only fields the recognition actually
    // produced get a value row and a checkbox.
    RECOG_FIELDS.forEach(function (f) {
      var v = recogFieldValue(r, f.key);
      if (!v) return;
      values += '<div class="recog-kv"><span class="recog-field-name">' + f.label + '</span>' +
        '<span class="recog-field-val">' + v + '</span></div>';
      checks += '<label class="recog-adopt-chip"><input type="checkbox" class="recog-adopt-field" data-linkid="' + r.linkId +
        '" data-field="' + f.key + '" checked> ' + f.label + '</label>';
    });
    box.innerHTML = '<div class="batch-col-title">AI 识别的内容' + when + '</div>' +
      '<div class="recog-values">' + values + '</div>' +
      '<div class="recog-adopt"><div class="recog-adopt-head">' +
      '<span class="batch-col-title">采用的内容</span>' +
      '<span class="recog-adopt-mode" data-linkid="' + r.linkId + '" role="group" aria-label="采用方式">' +
      '<button type="button" class="on" data-mode="overwrite" aria-pressed="true" onclick="setAdoptMode(' + r.linkId + ',\'overwrite\')">覆盖原内容</button>' +
      '<button type="button" data-mode="append" aria-pressed="false" onclick="setAdoptMode(' + r.linkId + ',\'append\')">追加到原内容</button>' +
      '</span>' +
      '<span class="recog-adopt-bulk">' +
      '<button type="button" onclick="toggleAdoptFields(' + r.linkId + ',true)">全选</button>' +
      '<button type="button" onclick="toggleAdoptFields(' + r.linkId + ',false)">取消</button>' +
      '</span></div>' +
      '<div class="recog-adopt-list">' + checks + '</div></div>';
  }

  // updateAdoptBox enables the 采用 AI 识别结果 master checkbox only when
  // at least one stashed result has an adoptable field. Shared by
  // recognition, archive restore and edits.
  function updateAdoptBox() {
    var adoptBox = document.getElementById('subAdoptAi');
    if (!adoptBox) return;
    var adoptable = Object.keys(subRecogMap).some(function (k) {
      var r = subRecogMap[k];
      return !!r && RECOG_FIELDS.some(function (f) { return recogFieldValue(r, f.key) !== ''; });
    });
    adoptBox.disabled = !adoptable;
    if (!adoptable) adoptBox.checked = false;
    var tip = adoptable
      ? '通过时只采用每条识别结果里勾选的字段（覆盖/追加按各条切换），未勾选的保留投稿原值'
      : '先点 AI 识别，识别出结果后可勾选';
    adoptBox.title = tip;
    var adoptLabel = document.getElementById('subAdoptAiLabel');
    if (adoptLabel) adoptLabel.title = tip;
  }

  // recognizeSubBatch runs the task-center recognizer over this batch's URLs
  // and shows each result under its row. Recognition itself never writes to
  // the links or the batch; but with 1C, checking "采用 AI 识别结果" makes
  // the next approval write the displayed titles/tags to the library.
  window.recognizeSubBatch = function () {
    var bid = subCurrent;
    var btn = document.getElementById('subRecogBtn');
    var status = document.getElementById('subRecogStatus');
    if (!bid || !btn || btn.disabled) return;
    btn.disabled = true;
    btn.textContent = '识别中…';
    if (status) { status.textContent = '正在识别…'; status.classList.remove('err'); }
    // M2/P2-1: a fresh recognition round starts from an empty stash — a link
    // that had info last round but none this round must not keep its old
    // result. The adopt checkbox goes back to unchecked + disabled, and the
    // decide buttons stay disabled until this round finishes, so an approval
    // can never race a half-applied recognition result.
    subRecogMap = {};
    var adoptBox0 = document.getElementById('subAdoptAi');
    if (adoptBox0) {
      adoptBox0.checked = false;
      adoptBox0.disabled = true;
      adoptBox0.title = '先点 AI 识别，识别出结果后可勾选';
    }
    var adoptLabel0 = document.getElementById('subAdoptAiLabel');
    if (adoptLabel0) adoptLabel0.title = '先点 AI 识别，识别出结果后可勾选';
    setDecideDisabled(true);
    subApi('/api/admin/submissions/batches/' + bid + '/recognize', 'POST')
      .then(function (d) {
        // The dialog may have been closed or switched to another batch while
        // the request was in flight; never touch a stale dialog.
        if (subCurrent !== bid || !subModalOpen()) return;
        var items = (d && d.items) || [];
        var ok = 0;
        items.forEach(function (r) {
          // Stash what is displayed (1C): only pending results with
          // info can be adopted; the server archived the same set.
          if (r.hasInfo) { ok++; if (r.state === 1) subRecogMap[r.linkId] = r; }
          renderRecogResult(r, false);
        });
        btn.disabled = false;
        btn.textContent = 'AI 识别';
        if (status) status.textContent = '识别完成：' + ok + ' 条有结果，' + (items.length - ok) + ' 条未识别出信息（结果已保存，关闭后重开仍可查看）';
        setDecideDisabled(false);
        updateAdoptBox();
      })
      .catch(function (e) {
        if (subCurrent !== bid || !subModalOpen()) return;
        btn.disabled = false;
        btn.textContent = 'AI 识别';
        setDecideDisabled(false);
        if (status) { status.textContent = '识别失败：' + e.message; status.classList.add('err'); }
      });
  };

  // recognizeSelected runs the single-batch recognize endpoint over every
  // selected batch (4 concurrent) and shows live per-batch progress in a
  // summary dialog. Display only, like the in-dialog recognition: nothing
  // is written, approve/reject are untouched. One batch failing (network /
  // 500 / 404) only marks that row failed and never stops the others.
  function subBatchCode(id) {
    var box = document.querySelector('input[data-subid="' + id + '"]');
    if (box && box.closest) {
      var tr = box.closest('tr');
      if (tr) {
        var b = tr.querySelector('td b');
        if (b) return b.textContent;
      }
    }
    return '#' + id;
  }

  window.recognizeSelected = function () {
    var ids = subSelected.ids();
    if (!ids.length || subRecogBatchRunning) return;
    subRecogBatchRunning = true;
    subUpdateBatchBar();
    var run = ++subRecogBatchRun;
    var modal = document.getElementById('subRecogBatchModal');
    var body = document.getElementById('subRecogBatchBody');
    var summary = document.getElementById('subRecogBatchSummary');
    if (!modal || !body) { subRecogBatchRunning = false; subUpdateBatchBar(); return; }
    if (summary) summary.textContent = '';
    var html = '';
    ids.forEach(function (id) {
      html += '<div class="sub-recog-batch-row" id="sub-recog-batch-' + id + '">' +
        '<b>' + esc(subBatchCode(id)) + '</b>' +
        '<span class="sub-recog-batch-status">识别中…</span>' +
        '<button onclick="closeModal(\'subRecogBatchModal\');openBatch(' + id + ')">查看</button></div>';
    });
    body.innerHTML = html;
    modal.style.display = 'flex';
    var done = 0, okItems = 0, noInfo = 0, failed = 0;
    function rowOpen() { return run === subRecogBatchRun && modal.style.display !== 'none'; }
    function finishOne() {
      done++;
      if (done >= ids.length) {
        subRecogBatchRunning = false;
        subUpdateBatchBar();
        if (rowOpen() && summary) {
          summary.textContent = '完成：共 ' + ids.length + ' 批，' + okItems + ' 条有识别结果，' + noInfo + ' 条未识别出信息' +
            (failed ? '，' + failed + ' 批识别失败' : '');
        }
      }
    }
    function recogOne(id) {
      return subApi('/api/admin/submissions/batches/' + id + '/recognize', 'POST')
        .then(function (d) {
          var items = (d && d.items) || [], ok = 0;
          items.forEach(function (r) { if (r.hasInfo) ok++; });
          okItems += ok;
          noInfo += items.length - ok;
          if (rowOpen()) {
            var st = document.querySelector('#sub-recog-batch-' + id + ' .sub-recog-batch-status');
            if (st) st.textContent = '已识别 ' + ok + ' / 共 ' + items.length + ' 条';
          }
        })
        .catch(function (e) {
          failed++;
          if (rowOpen()) {
            var st = document.querySelector('#sub-recog-batch-' + id + ' .sub-recog-batch-status');
            if (st) { st.textContent = '识别失败：' + e.message; st.classList.add('fail'); }
          }
        })
        .then(finishOne);
    }
    // 4 workers over the id queue.
    var next = 0;
    function worker() {
      if (next >= ids.length) return Promise.resolve();
      var id = ids[next++];
      return recogOne(id).then(worker);
    }
    var workers = [];
    for (var i = 0; i < Math.min(4, ids.length); i++) workers.push(worker());
  };

  function subModalOpen() {
    var m = document.getElementById('subBatchModal');
    return !!m && m.style.display !== 'none';
  }

  // setDecideDisabled toggles the modal's approve/reject buttons: disabled
  // while recognition runs (P2-1) or a decision request is in flight (L5).
  // L3: the per-item buttons follow the same rule — no decisions while
  // recognition is running.
  function setDecideDisabled(disabled) {
    ['subBatchApprove', 'subBatchReject'].forEach(function (id) {
      var b = document.getElementById(id);
      if (b) b.disabled = disabled;
    });
    document.querySelectorAll('.batch-item-actions button').forEach(function (b) { b.disabled = disabled; });
  }

  // Builds the 1C adopt body from the displayed recognition results: the
  // master checkbox must be checked and enabled, and each entry carries
  // only its per-field checked fields. Shared by the batch approve and
  // the per-item approve (narrow single-adopt logic L1).
  function adoptPayload(linkIds) {
    var adoptBox = document.getElementById('subAdoptAi');
    if (!adoptBox || !adoptBox.checked || adoptBox.disabled) return null;
    var items = [];
    linkIds.forEach(function (linkId) {
      var r = subRecogMap[linkId];
      if (!r) return;
      var fields = recogCheckedFields(linkId);
      if (!fields || !fields.length) return;
      var item = { linkId: Number(linkId), fields: fields, mode: recogAdoptMode(linkId) };
      fields.forEach(function (key) {
        if (key === 'tags' || key === 'subLinks') {
          item[key] = (r[key] || []).filter(function (t) { return (t || '').trim() !== ''; });
        } else {
          item[key] = (r[key] || '').trim();
        }
      });
      items.push(item);
    });
    return items.length ? { useAi: true, items: items } : null;
  }

  function decideBatchReq(id, approve) {
    // Reject soft-deletes the batch's links; ask once before doing it.
    // D3: custom ask() modal, like every other irreversible action.
    var run = function () {
      // L5: no double submit — a second click while the request is in flight
      // would come back 409 "该批次已处理" and flash as an error.
      setDecideDisabled(true);
      // 1C: only when approving from the open modal with the adopt checkbox
      // checked, send the displayed recognition results along. The backend
      // applies them only to still-pending links of this batch.
      var body;
      if (approve && subModalOpen()) body = adoptPayload(Object.keys(subRecogMap));
      return subApi('/api/admin/submissions/batches/' + id + (approve ? '/approve' : '/reject'), 'POST', body)
        .then(function (d) {
          var msg = approve ? '已通过 ' + (d.affected || 0) + ' 条' : '已拒绝 ' + (d.affected || 0) + ' 条';
          if (approve && d.adopted) msg += '，其中 ' + d.adopted + ' 条采用 AI 识别结果';
          flash(msg);
          if (subReviewInPlace) { finishInPlaceReview(); return; }
          closeModal('subBatchModal');
          loadBatches();
        })
        .catch(function (e) { setDecideDisabled(false); flash(e.message, true); });
    };
    if (!approve) {
      ask('拒绝投稿', '确定拒绝这批投稿吗？被拒绝的链接将被软删除，不会出现在前台。', 'delete', '', run);
      return;
    }
    return run();
  }

  window.decideSelected = function (approve) {
    var ids = subSelected.ids();
    if (!ids.length) return;
    var doDecide = function (sendIds) {
      var run = function () {
        subApi('/api/admin/submissions/batches/decide', 'POST', { ids: sendIds, approve: !!approve })
          .then(function (d) {
            var msg = (approve ? '已通过 ' : '已拒绝 ') + (d.affected || 0) + ' 条';
            if (d.failed && d.failed.length) msg += '，' + d.failed.length + ' 批处理失败';
            // P3-6/L3: already-decided batches are reported separately.
            if (d.already && d.already.length) msg += '，其中 ' + d.already.length + ' 批已处理过';
            flash(msg, !!(d.failed && d.failed.length));
            subSelected.clear();
            loadBatches();
          })
          .catch(function (e) { flash(e.message, true); });
      };
      // D3: custom ask() modal, like every other irreversible action.
      if (!approve) {
        ask('拒绝投稿', '确定拒绝选中的 ' + sendIds.length + ' 批投稿吗？被拒绝的链接将被软删除，不会出现在前台。', 'delete', '', run);
        return;
      }
      run();
    };
    // 投稿批量审核每批上限 100（后端超限直接 400）：超限先确认，确认后只发前 100 批。
    if (ids.length > 100) {
      ask('批量审核', subSelected.overLimitText(ids.length, 100, '批', '处理'), 'confirm', '', function () { doDecide(subSelected.first(100)); });
      return;
    }
    doDecide(ids);
  };

  window.decideBatch = function (approve) {
    if (!subCurrent) return;
    decideBatchReq(subCurrent, !!approve);
  };
  window.decideBatchId = function (id, approve) {
    decideBatchReq(id, !!approve);
  };

  // decideItem approves/rejects one entry of the open batch (item 4, per-item
  // review). It reuses the single-entry endpoints; the row is updated in
  // place so the displayed recognition results (and the adopt checkbox) are
  // not lost, then the batch status is refreshed from the server. When the
  // adopt box is checked, a per-item approval carries that item's displayed
  // AI title/tags (same body shape as the batch endpoint).
  window.decideItem = function (linkId, approve) {
    var run = function () {
      // L1: no double submit — disable this row's buttons until the request
      // settles; success removes them, failure restores them.
      var row = document.querySelector('.batch-item[data-linkid="' + linkId + '"]');
      var btns = row ? row.querySelectorAll('.batch-item-actions button') : [];
      btns.forEach(function (b) { b.disabled = true; });
      // Single-entry adoption (1C): same payload shape as the batch approve,
      // but only this link's displayed result, and only when the box is checked.
      var body = null;
      if (approve) body = adoptPayload([linkId]);
      subApi('/api/admin/submissions/' + linkId + (approve ? '/approve' : '/reject'), 'POST', body)
        .then(function (d) {
          if (row) {
            var badge = row.querySelector('.batch-item-head .sub-state');
            if (badge) badge.outerHTML = itemStateBadge(d.state);
            var acts = row.querySelector('.batch-item-actions');
            if (acts) acts.remove();
            // Decided entries lose their archived preview server-side;
            // drop the stash + painted result to match.
            var recogBox = row.querySelector('.batch-recog');
            if (recogBox) recogBox.innerHTML = '<div class="batch-col-title">AI 识别的内容</div><span class="hint">已处理</span>';
          }
          delete subRecogMap[linkId];
          updateAdoptBox();
          flash(d.adopted > 0 ? '已通过 1 条，采用 AI 识别结果' :
            approve ? '已通过 1 条' : '已拒绝 1 条');
          // In-place 去审核： the entry is decided, close the dialog
          // and sync the list row behind it. From 前端管理 the dialog
          // stays open for the rest of the batch.
          if (subReviewInPlace) { finishInPlaceReview(); return; }
          loadBatches();
          refreshSubBatchStatus();
        })
        .catch(function (e) { btns.forEach(function (b) { b.disabled = false; }); flash(e.message, true); });
    };
    if (!approve) {
      ask('拒绝投稿', '确定拒绝这条投稿吗？被拒绝的链接将被软删除，不会出现在前台。', 'delete', '', run);
      return;
    }
    run();
  };

  // appendAdoptValueJS mirrors the backend appendAdoptValue: how a
  // checked AI value merges into the submitted original in
  // 追加到原内容 mode. Title space-joins, summary/remark/memoryPoint
  // newline-join (skipped when already contained), group/platform
  // comma-merge deduped （未分类 drops out), version "原 / AI",
  // extractCode space-joins; linkType/expireAt are single-value — the
  // original wins unless blank/default （普通网址）.
  function appendAdoptValueJS(field, orig, ai) {
    orig = String(orig || '').trim();
    ai = String(ai || '').trim();
    if (!orig) return ai;
    var contains = function (hay, needle) { return hay.toLowerCase().indexOf(needle.toLowerCase()) >= 0; };
    var atoms = function (v) {
      var out = [];
      String(v || '').replace(/，/g, ',').split(',').forEach(function (x) {
        x = x.trim();
        if (x && !out.some(function (y) { return y.toLowerCase() === x.toLowerCase(); })) out.push(x);
      });
      return out;
    };
    switch (field) {
      case 'title':
        return contains(orig, ai) ? orig : orig + ' ' + ai;
      case 'summary': case 'remark': case 'memoryPoint':
        return contains(orig, ai) ? orig : orig + '\n' + ai;
      case 'groupName': case 'platform': {
        var list = atoms(orig);
        if (field === 'groupName') list = list.filter(function (g) { return g !== '未分类'; });
        atoms(ai).forEach(function (g) {
          if (!list.some(function (y) { return y.toLowerCase() === g.toLowerCase(); })) list.push(g);
        });
        return list.length ? list.join(',') : ai;
      }
      case 'version':
        return contains(orig, ai) ? orig : orig + ' / ' + ai;
      case 'extractCode':
        return contains(orig, ai) ? orig : orig + ' ' + ai;
      case 'linkType':
        return orig === '普通网址' ? ai : orig;
      default: // expireAt and anything else single-value
        return orig;
    }
  }
  function mergeAdoptListJS(orig, ai) {
    var out = [];
    (orig || []).concat(ai || []).forEach(function (v) {
      v = String(v || '').trim();
      if (v && !out.some(function (y) { return y.toLowerCase() === v.toLowerCase(); })) out.push(v);
    });
    return out;
  }

  // subEditPrefill merges the displayed AI recognition result into the
  // pending link's values for the review editor, so 编辑 starts from the
  // checked AI fields. 口径跟随各条的覆盖/追加切换（默认覆盖）:
  // 覆盖 = 勾选字段用 AI 值替换原值；追加 = 勾选字段按
  // appendAdoptValueJS 合并进原值（标签/附属链接合并去重）。
  // 未勾选字段保留原值；AI 值为空不覆盖。标题仍有守卫：AI 名称只是
  // URL/域名/slug 占位时不采用。无识别结果原样返回。保存后
  // saveSubEdit 把该条从 subRecogMap 摘掉，手工表单为准；取消编辑
  // 则识别结果保留，勾选采用照常可用。
  function subEditPrefill(l) {
    var ai = (typeof subRecogMap !== 'undefined' && subRecogMap) ? subRecogMap[l.id] : null;
    if (!ai) return l;
    var out = {};
    for (var k in l) out[k] = l[k];
    var blank = function (v) { return !v || String(v).trim() === ''; };
    // Per-field checkboxes: only checked fields prefill. No checkboxes
    // in the DOM (result not painted) keeps the old all-fields prefill.
    var checkedFields = recogCheckedFields(l.id);
    var on = function (field) { return !checkedFields || checkedFields.indexOf(field) >= 0; };
    var append = recogAdoptMode(l.id) === 'append';
    var apply = function (field, aiVal) {
      if (!on(field) || blank(aiVal)) return;
      aiVal = String(aiVal).trim();
      out[field] = append ? appendAdoptValueJS(field, out[field], aiVal) : aiVal;
    };
    if (!subTitleIsPlaceholder(ai.title, out.url)) apply('title', ai.title);
    apply('linkType', ai.linkType);
    apply('groupName', ai.groupName);
    apply('platform', ai.platform);
    apply('version', ai.version);
    apply('summary', ai.summary);
    apply('memoryPoint', ai.memoryPoint);
    apply('remark', ai.remark);
    apply('extractCode', ai.extractCode);
    apply('expireAt', ai.expireAt);
    if (on('tags') && ai.tags && ai.tags.length) {
      out.tags = append ? mergeAdoptListJS(out.tags, ai.tags) : mergeAdoptListJS([], ai.tags);
    }
    if (on('subLinks') && ai.subLinks && ai.subLinks.length) {
      var origUrls = (out.subLinks || []).map(function (x) { return x && x.url; });
      var urls = append ? mergeAdoptListJS(origUrls, ai.subLinks) : mergeAdoptListJS([], ai.subLinks);
      out.subLinks = urls.map(function (u) { return { url: u }; });
    }
    return out;
  }

  // subTitleIsPlaceholder: the submitted title carries no information —
  // empty, the URL itself, the bare domain, or just the URL's last path
  // segment (repo slug), compared punctuation/case-insensitively so
  // "multi agent account manager" also counts as the slug.
  function subTitleIsPlaceholder(title, url) {
    var t = String(title || '').trim();
    if (!t) return true;
    var u = String(url || '').trim();
    if (t === u) return true;
    var norm = function (s) {
      return String(s || '').toLowerCase().replace(/[-_\s]+/g, ' ')
        .replace(/[^\p{L}\p{N} ]/gu, '').replace(/\s+/g, ' ').trim();
    };
    try {
      var parsed = new URL(u);
      var host = parsed.hostname.toLowerCase();
      var lt = t.toLowerCase();
      if (lt === host || lt === 'www.' + host) return true;
      var segs = parsed.pathname.split('/').filter(Boolean).map(function (s) {
        try { return decodeURIComponent(s); } catch (e) { return s; }
      });
      if (segs.length) {
        var last = segs[segs.length - 1].replace(/\.[a-z0-9]{1,8}$/i, '');
        if (norm(t) === norm(last)) return true;
        if (segs.length > 1 && norm(t) === norm(segs[segs.length - 2] + ' ' + last)) return true;
      }
    } catch (e) { /* unparsable URL: only the equality checks above apply */ }
    return false;
  }

  // editSubItem opens the shared link editor over the review dialog for one
  // pending entry (1A). The editor's mask covers the review dialog, so its
  // decide buttons cannot be reached while editing.
  window.editSubItem = function (linkId) {
    subEditId = linkId;
    window.openLinkEdit(linkId, true);
  };

  // refreshSubItemRow re-reads the open batch and rebuilds one row in
  // place after a manual edit (or edit+approve), including its
  // recognition area from the server archive (see below).
  function refreshSubItemRow(linkId) {
    if (!subCurrent || !subModalOpen()) return;
    var bid = subCurrent;
    subApi('/api/admin/submissions/batches/' + bid, 'GET')
      .then(function (d) {
        if (subCurrent !== bid || !subModalOpen()) return;
        var items = (d && d.items) || [];
        var row = document.querySelector('.batch-item[data-linkid="' + linkId + '"]');
        if (!row) return;
        for (var i = 0; i < items.length; i++) {
          if (items[i].id !== linkId) continue;
          row.innerHTML = batchItemInnerHTML(items[i], i);
          // Rebuild the recognition area from the server archive: a
          // manual save cleared it (empty), a URL change left it stale
          // (expired hint), anything else restores the preview.
          delete subRecogMap[linkId];
          if (items[i].aiRecog && items[i].aiRecog.hasInfo) {
            renderRecogResult(items[i].aiRecog, items[i].aiRecogStale);
            if (!items[i].aiRecogStale && items[i].state === 1) subRecogMap[linkId] = items[i].aiRecog;
          }
          updateAdoptBox();
          return;
        }
      })
      .catch(function () { /* row refresh is best-effort; reopening the batch re-reads everything */ });
  }

  // saveSubEdit saves the review-dialog manual edit (2C): approve=false
  // keeps the entry pending in the open dialog; approve=true then runs the
  // single-entry approval, importing as a submission (source stays 投稿,
  // target library is the one the submission named). Manual values win
  // over AI adoption: the entry's recognition result is dropped from
  // subRecogMap so a later batch approval cannot overwrite the edit.
  function saveSubEdit(approve) {
    if (!subEditId) return;
    flushMultis(document.getElementById('linkModal'));
    var payload = linkFormPayload();
    if (!payload.url) { show('lfMsg', 'URL 不能为空'); return; }
    var linkId = subEditId;
    var btns = [document.getElementById('lfSave'), document.getElementById('lfSaveApprove')];
    btns.forEach(function (b) { if (b) b.disabled = true; });
    var done = function () { btns.forEach(function (b) { if (b) b.disabled = false; }); };
    // P2-2: 取消/× stay enabled while the save is in flight, and the user
    // may reopen the editor for another entry before this request lands.
    // The PUT itself cannot be undone once sent, but its completion must
    // not close whatever editor is open now, and a cancelled
    // 保存并通过 must not go on to approve.
    var stillCurrent = function () { return subEditId === linkId; };
    api('/api/admin/links/' + linkId, 'PUT', payload)
      .then(function (r) {
        if (!r.ok) {
          done();
          if (stillCurrent()) show('lfMsg', (r.data && r.data.message) || '保存失败');
          else flash('保存失败：' + ((r.data && r.data.message) || '请重试'), true);
          return;
        }
        delete subRecogMap[linkId];
        updateAdoptBox();
        if (!stillCurrent()) {
          // Saved, but the user already left this editor: refresh the row
          // and the batch list preview, report plainly, never approve.
          done();
          refreshSubItemRow(linkId);
          loadBatches();
          flash(approve ? '已保存，未通过导入（保存时已取消）' : '已保存，仍待审核');
          return;
        }
        if (!approve) {
          done();
          closeModal('linkModal'); // also clears subEditId
          refreshSubItemRow(linkId);
          // C4: the batch list preview shows the first entry's title.
          loadBatches();
          // In-place 去审核： keep the review dialog open, but sync the
          // edited row in the list behind it.
          if (subReviewInPlace) refreshPublishBackground(location.href);
          flash('已保存，仍待审核');
          return;
        }
        // No useAi body: the manual values just saved are the final ones.
        subApi('/api/admin/submissions/' + linkId + '/approve', 'POST', null)
          .then(function () {
            done();
            // P2-2: approval already landed server-side; only close the
            // editor if it is still this entry's.
            if (stillCurrent()) closeModal('linkModal');
            flash('已保存并通过导入');
            // In-place 去审核： decided, close the review dialog too
            // and sync the list behind it.
            if (subReviewInPlace) { finishInPlaceReview(); return; }
            refreshSubItemRow(linkId);
            loadBatches();
            refreshSubBatchStatus();
          })
          .catch(function (e) {
            // The edit is saved even when approval fails (e.g. another
            // admin decided it meanwhile) — say so plainly.
            done();
            if (stillCurrent()) closeModal('linkModal');
            refreshSubItemRow(linkId);
            loadBatches();
            refreshSubBatchStatus();
            flash('已保存，但通过失败：' + e.message, true);
          });
      })
      .catch(function () {
        done();
        if (stillCurrent()) show('lfMsg', '保存失败，请重试');
        else flash('保存失败，请重试', true);
      });
  }
  window.saveSubEdit = saveSubEdit;

  // refreshSubBatchStatus re-reads the open batch's status after a per-item
  // decision and updates the modal's status badge and batch-level buttons.
  // The item list itself is not re-rendered, so recognition results stay.
  function refreshSubBatchStatus() {
    if (!subCurrent || !subModalOpen()) return;
    var bid = subCurrent;
    subApi('/api/admin/submissions/batches/' + bid, 'GET')
      .then(function (d) {
        if (!d.batch || subCurrent !== bid || !subModalOpen()) return;
        subCurrentStatus = d.batch.status;
        var badge = document.getElementById('subBatchStateBadge');
        if (badge) badge.innerHTML = stateBadge(d.batch.status);
        var canAct = d.batch.status === 0;
        document.getElementById('subBatchApprove').style.display = canAct ? '' : 'none';
        document.getElementById('subBatchReject').style.display = canAct ? '' : 'none';
        // S1: the adopt checkbox must stay visible while per-item
        // approvals can still adopt (pending or partially approved,
        // status 3) — adoptPayload only checks checked/disabled, so
        // hiding it at partial approval would keep adopting silently
        // with no way to uncheck. Hide only once fully decided (1/2).
        var adoptLabel = document.getElementById('subAdoptAiLabel');
        if (adoptLabel) adoptLabel.style.display = (canAct || d.batch.status === 3) ? '' : 'none';
      })
      .catch(function () { /* status refresh is best-effort; the list behind already reloaded */ });
  }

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
        var badge = document.getElementById('subIpRuleCount');
        if (badge) badge.textContent = rules.length ? String(rules.length) : '';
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
                '<span class="row-actions"><button onclick="removeIpRule(\'' + escJs(r.IP) + '\')">移除</button></span></div>';
            }
            ruleBox.innerHTML = rh;
          }
        }
        if (!stats.length) {
          statBox.innerHTML = '<div class="sub-empty">' + (onlyWhite ? '还没有白名单 IP 的投稿记录。' : '还没有投稿记录。') + '</div>';
          return;
        }
        var h = '<div class="table-scroll"><table class="grid sub-batch"><colgroup>' +
          '<col style="width:5%"><col style="width:22%"><col style="width:11%"><col style="width:9%">' +
          '<col style="width:9%"><col style="width:13%"><col style="width:17%"><col style="width:14%"></colgroup>' +
          '<thead><tr><th>#</th><th>IP</th><th>投稿次数</th><th>链接条数</th><th>标记</th><th>最近提交</th><th>备注</th><th>操作</th></tr></thead><tbody>';
        for (var j = 0; j < stats.length; j++) {
          var s = stats[j];
          var noteEnc = esc(encodeURIComponent(s.note || ''));
          h += '<tr><td>' + (j + 1) + '</td><td><b>' + esc(s.ip) + '</b></td>' +
            '<td>' + s.batches + '</td><td>' + s.items + '</td>' +
            '<td>' + (s.kind === 1 ? '<span class="sub-state ok">白名单</span>' : s.kind === 2 ? '<span class="sub-state no">黑名单</span>' : '—') + '</td>' +
            '<td class="nowrap">' + esc(s.lastAt) + '</td>' +
            '<td>' + esc(s.note || '—') + '</td>' +
            '<td class="row-actions">' +
            (s.kind === 1 ? '' : '<button onclick="setIpRuleQuick(\'' + escJs(s.ip) + '\',1,\'' + noteEnc + '\')">加白</button>') +
            (s.kind === 2 ? '' : '<button class="danger" onclick="setIpRuleQuick(\'' + escJs(s.ip) + '\',2,\'' + noteEnc + '\')">拉黑</button>') +
            '</td></tr>';
        }
        h += '</tbody></table></div>';
        statBox.innerHTML = h;
      })
      .catch(function (e) {
        statBox.innerHTML = '<div class="sub-empty">' + esc(e.message) + '</div>';
      });
  };

  // Clicking a row's IP jumps to the IP panel with that IP prefilled in the rule form.
  window.subGotoIp = function (ip) {
    subSwitchTab('ips');
    var input = document.getElementById('ipRuleIp');
    if (input) {
      input.value = ip;
      input.focus();
      input.scrollIntoView({ block: 'nearest' });
    }
  };

  // Quick allow/deny from the IP ranking table. The stored note is carried through
  // (percent-encoded so a quote in it cannot break the inline handler) instead of
  // being wiped by an empty note.
  window.setIpRuleQuick = function (ip, kind, noteEnc) {
    var note = '';
    try { note = decodeURIComponent(noteEnc || ''); } catch (e) { note = ''; }
    subApi('/api/admin/submissions/ips', 'POST', { ip: ip, kind: kind, note: note })
      .then(function () {
        flash((kind === 1 ? '已加白 ' : '已拉黑 ') + ip);
        loadIpStats(document.getElementById('ipOnlyWhite').checked);
      })
      .catch(function (e) { flash(e.message, true); });
  };

  function subSwitchTab(tab) {
    var tabs = document.getElementById('subTabs');
    if (tabs) {
      Array.prototype.forEach.call(tabs.querySelectorAll('button'), function (x) { x.classList.remove('on'); });
      var btn = tabs.querySelector('button[data-tab="' + tab + '"]');
      if (btn) btn.classList.add('on');
    }
    var batchPane = document.getElementById('subBatchPane');
    var ipPane = document.getElementById('subIpPane');
    var toolbar = document.getElementById('subToolbar');
    var hint = document.getElementById('subHint');
    if (tab === 'ips') {
      batchPane.style.display = 'none';
      ipPane.style.display = '';
      if (toolbar) toolbar.style.display = 'none';
      if (hint) hint.style.display = 'none';
      document.getElementById('subTotalLine').textContent = '';
      loadIpStats(document.getElementById('ipOnlyWhite').checked);
      return;
    }
    batchPane.style.display = '';
    ipPane.style.display = 'none';
    if (toolbar) toolbar.style.display = '';
    if (hint) hint.style.display = '';
    subState = Number(tab);
    subPage = 1;
    loadBatches();
  }

  window.initSubmissions = function () {
    var list = document.getElementById('subBatchList');
    if (!list) return;
    var tabs = document.getElementById('subTabs');
    if (tabs) {
      tabs.addEventListener('click', function (e) {
        var b = e.target.closest ? e.target.closest('button[data-tab]') : null;
        if (!b) return;
        subSwitchTab(b.getAttribute('data-tab'));
      });
    }
    var search = document.getElementById('subSearch');
    var clearBtn = document.getElementById('subSearchClear');
    if (search) {
      search.addEventListener('input', function () {
        if (clearBtn) clearBtn.style.display = search.value ? '' : 'none';
        if (subSearchTimer) clearTimeout(subSearchTimer);
        subSearchTimer = setTimeout(function () {
          subQuery = search.value.trim();
          subPage = 1;
          loadBatches();
        }, 300);
      });
    }
    if (clearBtn) {
      clearBtn.addEventListener('click', function () {
        if (search) { search.value = ''; search.focus(); }
        clearBtn.style.display = 'none';
        subQuery = '';
        subPage = 1;
        loadBatches();
      });
    }
    var sizeSel = document.getElementById('subPageSize');
    if (sizeSel) {
      sizeSel.addEventListener('change', function () {
        subSize = Number(sizeSel.value) || 20;
        subPage = 1;
        loadBatches();
      });
    }
    loadBatches();
    // 去审核 jump from a pending row elsewhere: auto-open its batch
    // review dialog (highlighting the link), then drop the params so a
    // refresh after closing does not reopen it.
    var jump = new URLSearchParams(location.search);
    var jumpBatch = Number(jump.get('batch')) || 0;
    if (jumpBatch > 0) {
      var jumpLink = Number(jump.get('link')) || 0;
      jump.delete('batch');
      jump.delete('link');
      history.replaceState(null, '', location.pathname + '?' + jump.toString());
      openBatch(jumpBatch, jumpLink);
    }
  };
  if (document.getElementById('subBatchList')) {
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', initSubmissions);
    else initSubmissions();
  }

  // ---------- 前端管理：问题反馈子标签 ----------
  var fbStatus = 'all';
  var fbPage = 1;
  var fbLoaded = false;

  function fbSyncBadges(unread) {
    var sub = document.getElementById('frontSubBadge');
    var pending = sub ? (parseInt(sub.textContent, 10) || 0) : 0;
    var fbBadge = document.getElementById('frontFbBadge');
    if (fbBadge) {
      fbBadge.textContent = unread;
      fbBadge.style.display = unread > 0 ? '' : 'none';
    }
    var cnt = document.getElementById('fbUnreadCount');
    if (cnt) cnt.textContent = unread;
    var nav = document.getElementById('frontNavCount');
    if (nav) {
      nav.textContent = pending + unread;
      nav.title = pending + ' 条待审核投稿 · ' + unread + ' 条未读反馈';
      nav.style.display = (pending + unread) > 0 ? '' : 'none';
    }
  }

  function fbTime(s) {
    if (!s) return '';
    // Stored as UTC ISO; show local time.
    var d = new Date(s);
    if (isNaN(d.getTime())) return s;
    var p = function (n) { return (n < 10 ? '0' : '') + n; };
    return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) +
      ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
  }

  function loadFeedback() {
    var list = document.getElementById('fbList');
    if (!list) return;
    api('/api/admin/feedback?status=' + fbStatus + '&page=' + fbPage + '&pageSize=20', 'GET').then(function (r) {
      if (!r.ok) { flash((r.data && r.data.message) || '问题反馈加载失败', true); return; }
      var d = r.data || {};
      fbLoaded = true;
      fbSyncBadges(d.unread || 0);
      var totalLine = document.getElementById('fbTotalLine');
      if (totalLine) totalLine.textContent = '共 ' + (d.total || 0) + ' 条';
      var items = d.items || [];
      if (!items.length) {
        list.innerHTML = '<div class="sub-empty">暂无问题反馈</div>';
      } else {
        list.innerHTML = items.map(function (it) {
          var unread = it.status === 0;
          var meta = '<span class="fb-type">' + esc(it.typeLabel || it.type) + '</span>' +
            '<span class="fb-state">' + (unread ? '未读' : '已处理') + '</span>' +
            '<span>' + esc(fbTime(it.createdAt)) + '</span>' +
            (it.ip ? '<span>IP ' + esc(it.ip) + '</span>' : '') +
            (!unread && it.handledBy ? '<span>' + esc(it.handledBy) + ' 处理于 ' + esc(fbTime(it.handledAt)) + '</span>' : '');
          return '<div class="fb-item' + (unread ? ' unread' : '') + '" data-fb-id="' + it.id + '">' +
            '<div class="fb-meta">' + meta + '</div>' +
            '<p class="fb-content">' + esc(it.content) + '</p>' +
            (it.contact ? '<div class="fb-contact">联系方式：' + esc(it.contact) + '</div>' : '') +
            '<div class="fb-actions">' +
            (unread ? '<button type="button" class="primary" onclick="markFeedbackHandled(' + it.id + ')">标记已处理</button>' : '') +
            '<button type="button" onclick="deleteFeedback(' + it.id + ')">删除</button>' +
            '</div></div>';
        }).join('');
      }
      var pager = document.getElementById('fbPager');
      var maxPage = Math.max(1, Math.ceil((d.total || 0) / (d.pageSize || 20)));
      if (pager) {
        if (maxPage > 1) {
          pager.style.display = '';
          pager.innerHTML =
            '<button type="button" ' + (fbPage <= 1 ? 'disabled' : '') + ' onclick="fbGoPage(' + (fbPage - 1) + ')">上一页</button>' +
            '<span>第 ' + fbPage + ' / ' + maxPage + ' 页</span>' +
            '<button type="button" ' + (fbPage >= maxPage ? 'disabled' : '') + ' onclick="fbGoPage(' + (fbPage + 1) + ')">下一页</button>';
        } else {
          pager.style.display = 'none';
          pager.innerHTML = '';
        }
      }
    });
  }
  window.fbGoPage = function (p) { fbPage = Math.max(1, p); loadFeedback(); };

  window.markFeedbackHandled = function (id) {
    api('/api/admin/feedback/' + id + '/handled', 'POST', {}).then(function (r) {
      if (!r.ok) { flash((r.data && r.data.message) || '操作失败', true); return; }
      flash('已标记为已处理');
      loadFeedback();
    });
  };
  window.deleteFeedback = function (id) {
    ask('删除反馈', '删除这条问题反馈？删除后不可恢复。', 'confirm', '', function () {
      api('/api/admin/feedback/' + id, 'DELETE').then(function (r) {
        if (!r.ok) { flash((r.data && r.data.message) || '删除失败', true); return; }
        flash('已删除');
        loadFeedback();
      });
    });
  };

  window.switchFrontTab = function (tab) {
    var btns = document.querySelectorAll('[data-ftab-btn]');
    for (var i = 0; i < btns.length; i++) {
      btns[i].classList.toggle('on', btns[i].getAttribute('data-ftab-btn') === tab);
    }
    var subPane = document.getElementById('frontSubPane');
    var fbPane = document.getElementById('frontFbPane');
    if (subPane) subPane.style.display = tab === 'feedback' ? 'none' : '';
    if (fbPane) fbPane.style.display = tab === 'feedback' ? '' : 'none';
    try {
      var u = new URL(location.href);
      if (tab === 'feedback') u.searchParams.set('ftab', 'feedback');
      else u.searchParams.delete('ftab');
      history.replaceState(null, '', u);
    } catch (e) {}
    if (tab === 'feedback') loadFeedback();
  };

  (function initFeedback() {
    var tabs = document.getElementById('fbTabs');
    if (!tabs) return;
    tabs.addEventListener('click', function (e) {
      var b = e.target.closest ? e.target.closest('button[data-fb-status]') : null;
      if (!b) return;
      Array.prototype.forEach.call(tabs.querySelectorAll('button'), function (x) { x.classList.remove('on'); });
      b.classList.add('on');
      fbStatus = b.getAttribute('data-fb-status');
      fbPage = 1;
      loadFeedback();
    });
    // Deep link ?ftab=feedback lands on the feedback pane (SSR shows
    // it); load its list right away.
    var fbPane = document.getElementById('frontFbPane');
    if (fbPane && fbPane.style.display !== 'none' && !fbLoaded) loadFeedback();
  })();

  // ---------- Notification channels (DingTalk / email) ----------
  function notifyEl(id) { return document.getElementById(id); }
  function notifyVal(id) { var e = notifyEl(id); return e ? e.value.trim() : ''; }
  function notifyOn(id) { var e = notifyEl(id); return !!(e && e.checked); }

  // ---------- 系统设置标签页 (站点信息/外观主题/通知/数据与备份/个人设置) ----------
  // Floating save bar (bottom-right): 保存设置 saves the ACTIVE tab via
  // that tab's existing endpoint (site-info / theme / notify); the
  // 数据与备份 / 个人设置 tabs hold action panels with their own
  // buttons, so the save button disables there.
  var settingsTab = 'site';
  var settingsDirty = false;
  function settingsEl(id) { return document.getElementById(id); }
  function markSettingsDirty() {
    settingsDirty = true;
    var h = settingsEl('settingsDirtyHint');
    if (h) h.textContent = '有未保存的改动，点右侧「保存设置」生效；刷新页面会丢失。';
  }
  function clearSettingsDirty() {
    settingsDirty = false;
    var h = settingsEl('settingsDirtyHint');
    if (h) h.textContent = '修改后点右侧保存，未保存的改动刷新后会丢失。';
  }
  window.switchSettingsTab = function (tab) {
    settingsTab = tab;
    var btns = document.querySelectorAll('[data-stab-btn]');
    for (var i = 0; i < btns.length; i++) {
      btns[i].classList.toggle('on', btns[i].getAttribute('data-stab-btn') === tab);
    }
    var panes = document.querySelectorAll('[data-stab-pane]');
    for (var j = 0; j < panes.length; j++) {
      panes[j].hidden = panes[j].getAttribute('data-stab-pane') !== tab;
    }
    var saveable = tab !== 'data' && tab !== 'profile';
    var b = settingsEl('settingsSaveBtn2');
    if (b) { b.disabled = !saveable; b.title = saveable ? '' : (tab === 'profile' ? '个人设置使用面板内的按钮操作' : '数据与备份使用面板内的按钮操作'); }
    try {
      var u = new URL(location.href);
      u.searchParams.set('stab', tab);
      history.replaceState(null, '', u);
    } catch (e) {}
  };
  window.saveSettingsTab = function () {
    if (settingsTab === 'site') saveSiteInfo();
    else if (settingsTab === 'theme') { if (window.saveThemes) saveThemes(); clearSettingsDirty(); }
    else if (settingsTab === 'notify') { if (window.saveNotify) saveNotify(); clearSettingsDirty(); }
    else if (settingsTab === 'profile') flash('个人设置使用面板内的按钮操作');
    else flash('数据与备份使用面板内的按钮操作');
  };

  // ---------- 站点信息 ----------
  function updateSitePreview() {
    var name = (settingsEl('siteName') || {}).value || '';
    var short = (settingsEl('siteShortName') || {}).value || '';
    var sub = (settingsEl('siteSubtitle') || {}).value || '';
    var pn = settingsEl('sitePreviewName'), ps = settingsEl('sitePreviewSub'), pb = settingsEl('sitePreviewBadge');
    if (pn) pn.textContent = name.trim() || 'DurLinks-demo';
    if (ps) ps.textContent = sub.trim() || '链接仓库';
    if (pb) pb.textContent = short.trim() || (name.trim() ? name.trim().slice(0, 2) : '链');
  }
  window.loadSiteInfo = function () {
    if (!settingsEl('siteName')) return;
    api('/api/admin/site-info', 'GET').then(function (r) {
      if (!r.ok) return;
      var d = r.data || {};
      settingsEl('siteName').value = d.name || '';
      settingsEl('siteShortName').value = d.shortName || '';
      settingsEl('siteSubtitle').value = d.subtitle || '';
      settingsEl('siteContact').value = d.contact || '';
      settingsEl('siteIcp').value = d.icp || '';
      settingsEl('siteCopyright').value = d.copyright || '';
      var sdl = settingsEl('siteShareDailyLimit');
      if (sdl) sdl.value = (d.shareDailyLimit == null ? 10 : d.shareDailyLimit);
      var sbe = settingsEl('siteShareBoxEnabled');
      if (sbe) sbe.checked = d.shareBoxEnabled !== false;
      var fbe = settingsEl('siteFeedbackEnabled');
      if (fbe) fbe.checked = d.feedbackEnabled !== false;
      var fhl = settingsEl('siteFeedbackHourlyLimit');
      if (fhl) fhl.value = (d.feedbackHourlyLimit == null ? 5 : d.feedbackHourlyLimit);
      var sdl2 = settingsEl('siteDefaultLanguage');
      if (sdl2) sdl2.value = d.defaultLanguage || 'zh-CN';
      var fc = d.frontControls || {};
      var sed = settingsEl('siteShareExpireDays');
      if (sed) sed.value = (fc.shareExpireDays == null ? 90 : fc.shareExpireDays);
      [['fcSubmit', fc.submitEnabled], ['fcFeaturedTab', fc.featuredTabEnabled], ['fcHotTab', fc.hotTabEnabled], ['fcRss', fc.rssEnabled]].forEach(function (pair) {
        var e = settingsEl(pair[0]); if (e) e.checked = pair[1] !== false;
      });
      var fao = settingsEl('fcAnnounceOn'); if (fao) fao.checked = !!fc.announcementEnabled;
      var fan = settingsEl('fcAnnounce'); if (fan) fan.value = fc.announcement || '';
      var fmn = settingsEl('fcMaintenance'); if (fmn) fmn.checked = !!fc.maintenanceEnabled;
      var fmt = settingsEl('fcMaintenanceText'); if (fmt) fmt.value = fc.maintenanceText || '';
      var fps = settingsEl('fcPageSize'); if (fps) fps.value = (fc.pageSize == null ? 20 : fc.pageSize);
      var fds = settingsEl('fcDefaultSort'); if (fds) fds.value = fc.defaultSort || 'latest';
      applyBrandIconState(d);
      updateSitePreview();
    }).catch(function () {});
  };
  // ---------- 站点 Logo / favicon 上传 ----------
  function applyBrandIconState(d) {
    d = d || {};
    var lp = settingsEl('siteLogoPreview'), fp = settingsEl('siteFaviconPreview');
    var lr = settingsEl('siteLogoReset'), fr = settingsEl('siteFaviconReset');
    if (lp) lp.src = d.logoUrl || '/console/assets/logo.png';
    if (fp) fp.src = d.faviconUrl || '/console/assets/favicon.ico';
    if (lr) lr.hidden = !d.logoUrl;
    if (fr) fr.hidden = !d.faviconUrl;
    // Sidebar brand follows immediately; other pages pick the
    // versioned URL up on their next load.
    var side = document.querySelector('.side-logo img');
    if (side && d.logoUrl) side.src = d.logoUrl;
  }
  window.uploadBrandIcon = function (kind, input) {
    var file = input && input.files && input.files[0];
    if (!file) return;
    if (file.size > 512 * 1024) { flash('图片过大（上限 512KB）', true); input.value = ''; return; }
    var fd = new FormData();
    fd.append('file', file);
    apiForm('/api/admin/site-info/' + kind, fd).then(function (r) {
      input.value = '';
      if (r.ok) { applyBrandIconState(r.data); flash((kind === 'logo' ? 'Logo' : 'favicon') + ' 已更新，全站刷新后生效'); }
      else flash((r.data && r.data.message) || '上传失败', true);
    }).catch(function () { input.value = ''; flash('上传失败', true); });
  };
  window.resetBrandIcon = function (kind) {
    ask('恢复内置图标', '恢复内置' + (kind === 'logo' ? ' Logo' : ' favicon') + '？自定义图片将被删除。', 'confirm', '', function () {
      api('/api/admin/site-info/' + kind, 'DELETE').then(function (r) {
        if (r.ok) {
          applyBrandIconState(r.data);
          var side = document.querySelector('.side-logo img');
          if (side && kind === 'logo') side.src = '/console/assets/logo.png';
          flash('已恢复内置图标，刷新后生效');
        } else flash((r.data && r.data.message) || '恢复失败', true);
      }).catch(function () { flash('恢复失败', true); });
    });
  };
  window.saveSiteInfo = function () {
    if (!settingsEl('siteName')) { flash('站点信息仅超级管理员可修改', true); return; }
    var payload = {
      name: settingsEl('siteName').value.trim(),
      shortName: settingsEl('siteShortName').value.trim(),
      subtitle: settingsEl('siteSubtitle').value.trim(),
      contact: settingsEl('siteContact').value.trim(),
      icp: settingsEl('siteIcp').value.trim(),
      copyright: settingsEl('siteCopyright').value.trim()
    };
    var sbeEl = settingsEl('siteShareBoxEnabled');
    if (sbeEl) payload.shareBoxEnabled = !!sbeEl.checked;
    var sdlEl = settingsEl('siteShareDailyLimit');
    if (sdlEl) {
      var sdl = parseInt(sdlEl.value, 10);
      if (isNaN(sdl) || sdl < 0 || sdl > 1000) { flash('分享链接每日上限须在 0–1000 之间（0 表示不限）', true); return; }
      payload.shareDailyLimit = sdl;
    }
    var fbeEl = settingsEl('siteFeedbackEnabled');
    if (fbeEl) payload.feedbackEnabled = !!fbeEl.checked;
    var fhlEl = settingsEl('siteFeedbackHourlyLimit');
    if (fhlEl) {
      var fhl = parseInt(fhlEl.value, 10);
      if (isNaN(fhl) || fhl < 0 || fhl > 1000) { flash('问题反馈每小时上限须在 0–1000 之间（0 表示不限）', true); return; }
      payload.feedbackHourlyLimit = fhl;
    }
    var langEl = settingsEl('siteDefaultLanguage');
    if (langEl) payload.defaultLanguage = langEl.value || 'zh-CN';
    if (settingsEl('fcSubmit')) {
      var sed = parseInt((settingsEl('siteShareExpireDays') || {}).value, 10);
      if (isNaN(sed) || sed < 1 || sed > 3650) { flash('分享链接有效期须在 1–3650 天之间', true); return; }
      var fps = parseInt((settingsEl('fcPageSize') || {}).value, 10);
      if (isNaN(fps) || fps < 10 || fps > 100) { flash('前台每页条数须在 10–100 之间', true); return; }
      var chk = function (id) { var e = settingsEl(id); return !!(e && e.checked); };
      payload.frontControls = {
        submitEnabled: chk('fcSubmit'),
        announcementEnabled: chk('fcAnnounceOn'),
        announcement: (settingsEl('fcAnnounce') || {}).value ? settingsEl('fcAnnounce').value.trim() : '',
        featuredTabEnabled: chk('fcFeaturedTab'),
        hotTabEnabled: chk('fcHotTab'),
        rssEnabled: chk('fcRss'),
        pageSize: fps,
        defaultSort: (settingsEl('fcDefaultSort') || {}).value || 'latest',
        maintenanceEnabled: chk('fcMaintenance'),
        maintenanceText: (settingsEl('fcMaintenanceText') || {}).value ? settingsEl('fcMaintenanceText').value.trim() : '',
        shareExpireDays: sed
      };
    }
    api('/api/admin/site-info', 'PUT', payload).then(function (r) {
      if (r.ok) { flash('站点信息已保存，前台与管理端刷新后生效'); clearSettingsDirty(); }
      else flash(r.data.message || '站点信息保存失败', true);
    }).catch(function () { flash('站点信息保存失败', true); });
  };
  if (settingsEl('settingsWrap')) {
    var wrap = settingsEl('settingsWrap');
    // 数据与备份/个人设置 are action panels with their own buttons: typing
    // a confirmation password there is not an unsaved settings change.
    var inActionPane = function (e) {
      return e.target && e.target.closest && e.target.closest('[data-stab-pane="data"], [data-stab-pane="profile"]');
    };
    wrap.addEventListener('input', function (e) { if (!inActionPane(e)) { markSettingsDirty(); updateSitePreview(); } });
    wrap.addEventListener('change', function (e) { if (!inActionPane(e)) markSettingsDirty(); });
    window.addEventListener('beforeunload', function (e) {
      if (settingsDirty) { e.preventDefault(); e.returnValue = ''; }
    });
    var initSettings = function () {
      switchSettingsTab(wrap.getAttribute('data-stab') || 'site');
      loadSiteInfo();
    };
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', initSettings);
    else initSettings();
  }

  // ---------- Site + personal themes (系统设置) ----------
  // Site themes are super-admin only; every admin may set a personal
  // theme that wins over the site default for their own account.
  var themeState = null;
  function applyEffectiveTheme() {
    if (!themeState) return;
    var my = document.getElementById('myThemeSel');
    var site = document.getElementById('adminThemeSel');
    var eff = (my && my.value) || (site && site.value) || themeState.effectiveTheme;
    if (eff) document.documentElement.setAttribute('data-theme', eff);
  }
  window.previewAdminTheme = applyEffectiveTheme;
  window.previewMyTheme = applyEffectiveTheme;
  window.loadThemes = function () {
    if (!document.getElementById('themePanel') && !document.getElementById('myThemeSel')) return;
    api('/api/admin/theme', 'GET').then(function (r) {
      if (!r.ok) return;
      themeState = r.data;
      var a = document.getElementById('adminThemeSel');
      var b = document.getElementById('publicThemeSel');
      var my = document.getElementById('myThemeSel');
      if (a && r.data.adminTheme) a.value = r.data.adminTheme;
      if (b && r.data.publicTheme) b.value = r.data.publicTheme;
      if (my) my.value = r.data.myTheme || '';
    }).catch(function () {});
  };
  window.saveThemes = function () {
    var a = document.getElementById('adminThemeSel');
    var b = document.getElementById('publicThemeSel');
    if (!a || !b) return;
    api('/api/admin/theme', 'PUT', { adminTheme: a.value, publicTheme: b.value }).then(function (r) {
      if (r.ok) {
        themeState = r.data;
        applyEffectiveTheme();
        flash('全站主题已保存，前台刷新后生效');
      } else {
        flash(r.data.message || '主题保存失败', true);
        loadThemes();
      }
    }).catch(function () { flash('主题保存失败', true); });
  };
  window.saveMyTheme = function () {
    var my = document.getElementById('myThemeSel');
    if (!my) return;
    api('/api/admin/theme/me', 'PUT', { theme: my.value }).then(function (r) {
      if (r.ok) {
        themeState = r.data;
        applyEffectiveTheme();
        flash(my.value ? '个人主题已保存' : '已恢复跟随全站主题');
      } else {
        flash(r.data.message || '主题保存失败', true);
        loadThemes();
      }
    }).catch(function () { flash('主题保存失败', true); });
  };
  if (document.getElementById('themePanel') || document.getElementById('myThemeSel')) {
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', loadThemes);
    else loadThemes();
  }

  // ---------- API Token （个人设置） ----------
  // Native-client tokens: list/create/revoke in place (no page reload).
  // The plaintext comes back only in the create response and is shown
  // once in apiTokenModal; the list never carries it.
  function apiTokenTime(iso) {
    if (!iso) return '';
    var d = new Date(iso);
    if (isNaN(d.getTime())) return iso;
    return d.toLocaleString('zh-CN', { hour12: false });
  }
  window.loadApiTokens = function () {
    var box = document.getElementById('apiTokenList');
    if (!box) return;
    api('/api/admin/api-tokens', 'GET').then(function (r) {
      if (!r.ok) {
        box.innerHTML = '<p class="hint">加载失败：' + esc(r.data.message || '') + '</p>';
        return;
      }
      var items = (r.data && r.data.items) || [];
      if (!items.length) {
        box.innerHTML = '<p class="hint">还没有 Token，在下方创建一个。</p>';
        return;
      }
      box.innerHTML = items.map(function (t) {
        var scopeBadge = t.scope === 'write'
          ? '<span class="badge ai">可写</span>'
          : '<span class="badge manual">只读</span>';
        var statusBadge = t.status === 'expired'
          ? '<span class="badge muted">已过期</span>'
          : '<span class="badge check-ok">有效</span>';
        var meta = [];
        if (t.ownerUsername) meta.push('所属 ' + esc(t.ownerUsername));
        if (t.remark) meta.push(esc(t.remark));
        meta.push(t.expiresAt ? '到期 ' + esc(apiTokenTime(t.expiresAt)) : '长期有效');
        meta.push(t.lastUsedAt ? '最后使用 ' + esc(apiTokenTime(t.lastUsedAt)) : '从未使用');
        meta.push('创建于 ' + esc(apiTokenTime(t.createdAt)));
        return '<div class="api-token-row">' +
          '<div class="api-token-main">' +
          '<div class="api-token-name">' + esc(t.name) + ' ' + scopeBadge + ' ' + statusBadge + '</div>' +
          '<div class="api-token-meta">' + meta.join(' · ') + '</div>' +
          '</div>' +
          '<button type="button" class="danger" onclick="revokeApiToken(' + t.id + ', this)" data-name="' + esc(t.name) + '">吊销</button>' +
          '</div>';
      }).join('');
    }).catch(function () {
      box.innerHTML = '<p class="hint">加载失败，请刷新重试。</p>';
    });
  };
  window.apiTokenExpiryChange = function () {
    var sel = document.getElementById('apiTokenExpiry');
    var wrap = document.getElementById('apiTokenCustomWrap');
    if (sel && wrap) wrap.style.display = sel.value === 'custom' ? '' : 'none';
  };
  window.createApiToken = function () {
    var name = (document.getElementById('apiTokenName').value || '').trim();
    var remark = (document.getElementById('apiTokenRemark').value || '').trim();
    var scope = document.getElementById('apiTokenScope').value;
    var expiry = document.getElementById('apiTokenExpiry').value;
    if (!name) { show('apiTokenMsg', '名称不能为空'); return; }
    var payload = { name: name, remark: remark, scope: scope };
    if (expiry === 'custom') {
      var v = document.getElementById('apiTokenCustomExpiry').value;
      if (!v) { show('apiTokenMsg', '请选择到期时间'); return; }
      var when = new Date(v);
      if (isNaN(when.getTime()) || when.getTime() <= Date.now()) {
        show('apiTokenMsg', '到期时间须为未来时间');
        return;
      }
      payload.expiresAt = when.toISOString();
    } else if (expiry) {
      payload.expiresAt = new Date(Date.now() + Number(expiry) * 24 * 3600 * 1000).toISOString();
    }
    var btn = document.getElementById('apiTokenCreateBtn');
    btn.disabled = true;
    api('/api/admin/api-tokens', 'POST', payload).then(function (r) {
      btn.disabled = false;
      if (!r.ok) { show('apiTokenMsg', r.data.message || '创建失败'); return; }
      document.getElementById('apiTokenName').value = '';
      document.getElementById('apiTokenRemark').value = '';
      document.getElementById('apiTokenMsg').style.display = 'none';
      document.getElementById('apiTokenPlain').textContent = r.data.token || '';
      document.getElementById('apiTokenModal').style.display = 'flex';
      loadApiTokens();
    }).catch(function () {
      btn.disabled = false;
      show('apiTokenMsg', '创建失败，请重试');
    });
  };
  window.copyApiToken = function () {
    var plain = document.getElementById('apiTokenPlain').textContent || '';
    copyText(plain, function () { flash('已复制 Token'); });
  };
  window.revokeApiToken = function (id, btn) {
    var name = (btn && btn.getAttribute('data-name')) || '';
    ask('吊销 Token', '确定吊销「' + name + '」吗？吊销后使用它的客户端立即失去管理权限，此操作不可恢复。', 'delete', '', function () {
      api('/api/admin/api-tokens/' + id, 'DELETE').then(function (r) {
        if (!r.ok) { flash(r.data.message || '吊销失败', true); return; }
        flash('Token 已吊销');
        loadApiTokens();
      }).catch(function () { flash('吊销失败，请重试', true); });
    });
  };
  if (document.getElementById('apiTokenPanel')) {
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', loadApiTokens);
    else loadApiTokens();
  }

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
        var mx = d.matrix || {};
        [['mxSubmissionDing', mx.submissionDing], ['mxSubmissionMail', mx.submissionMail],
         ['mxCheckDing', mx.checkDing], ['mxCheckMail', mx.checkMail],
         ['mxFeedbackDing', mx.feedbackDing], ['mxFeedbackMail', mx.feedbackMail]].forEach(function (pair) {
          var e = notifyEl(pair[0]); if (e) e.checked = pair[1] !== false;
        });
        var nct = notifyEl('notifyCheckTemplate'); if (nct) nct.value = d.checkTemplate || '';
        var nft = notifyEl('notifyFeedbackTemplate'); if (nft) nft.value = d.feedbackTemplate || '';
        notifyEl('digestEnabled').checked = !!d.digestEnabled;
        notifyEl('digestCron').value = d.digestCron || '0 9 * * 1';
        // "上次推送" shows the last SUCCESSFUL delivery, not the last attempt:
        // a failed week leaves this unchanged, so it never looks delivered.
        notifyEl('digestLastDeliveredAt').value = d.digestLastDeliveredAt ? new Date(d.digestLastDeliveredAt).toLocaleString() : '—';
        notifyEl('digestNextRun').value = d.digestNextRun ? new Date(d.digestNextRun).toLocaleString() : '—';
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
      template: notifyVal('notifyTemplate'),
      matrix: {
        submissionDing: notifyOn('mxSubmissionDing'),
        submissionMail: notifyOn('mxSubmissionMail'),
        checkDing: notifyOn('mxCheckDing'),
        checkMail: notifyOn('mxCheckMail'),
        feedbackDing: notifyOn('mxFeedbackDing'),
        feedbackMail: notifyOn('mxFeedbackMail')
      },
      checkTemplate: notifyVal('notifyCheckTemplate'),
      feedbackTemplate: notifyVal('notifyFeedbackTemplate'),
      digestEnabled: notifyOn('digestEnabled'),
      digestCron: notifyVal('digestCron')
    };
    subApi('/api/admin/notify', 'PUT', payload)
      .then(function (d) {
        flash('通知设置已保存');
        // Backfill from the response; password fields become masks, avoiding saving plaintext as a new password next time
        notifyEl('smtpPassword').value = d.smtpPassword || '';
        notifyEl('dingSecret').value = d.dingSecret || '';
        // P3-9: backfill the masked webhook too, so the plaintext token the
        // admin just typed does not stay visible in the input until refresh.
        notifyEl('dingWebhook').value = d.dingWebhook || '';
        // Refresh the digest display fields too, so a changed cron updates
        // "下次推送" without a page reload.
        notifyEl('digestLastDeliveredAt').value = d.digestLastDeliveredAt ? new Date(d.digestLastDeliveredAt).toLocaleString() : '—';
        notifyEl('digestNextRun').value = d.digestNextRun ? new Date(d.digestNextRun).toLocaleString() : '—';
      })
      .catch(function (e) { flash(e.message, true); });
  };

  window.testNotify = function () {
    subApi('/api/admin/notify/test', 'POST')
      .then(function () { flash('测试通知已发送，请查看钉钉 / 邮箱'); })
      .catch(function (e) { flash(e.message, true); });
  };

  window.testDigest = function () {
    // Use api() directly instead of subApi: the test endpoint returns the
    // built text as "preview" on success AND on failure (502), and the
    // preview is what tells the admin whether the content or the channel is
    // at fault. subApi throws away the body on failure, so the preview
    // would never reach the console.
    api('/api/admin/notify/digest/test', 'POST')
      .then(function (r) {
        var d = r.data || {};
        var preview = notifyEl('digestPreview');
        var label = notifyEl('digestPreviewLabel');
        if (d.preview) {
          if (preview) { preview.value = d.preview; preview.style.display = ''; }
          if (label) { label.style.display = ''; }
        }
        if (r.ok) flash('测试汇总已发送（新增失效 ' + (d.count || 0) + ' 条），请查看钉钉 / 邮箱');
        else flash(d.message || '通知发送失败，请检查服务端日志', true);
      })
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

    function pollIconJob() {
      var bar = document.getElementById('iconProgress');
      pollJobStatus('/api/admin/link-icons/status', 1200, function (s) {
        if (bar) {
          bar.style.display = '';
          bar.textContent = s.done + '/' + s.total + '  ✓' + s.ok + '  ✗' + s.failed + (s.message ? '  ' + s.message : '');
        }
        if (!s.running && s.done > 0) setTimeout(function () { location.reload(); }, 900);
        return !!s.running;
      });
    }
    // Back-fills existing rows: the table selection wins, otherwise the 200 least
    // recently attempted links (hosts are cached, so a big library is cheap).
    window.startIconBackfill = function () {
      var ids = selectedIds();
      var run = function (runIds) {
        var payload = runIds.length ? { ids: runIds, scope: 'selected' } : { scope: 'all', limit: 200 };
        api('/api/admin/link-icons/run', 'POST', payload).then(function (r) {
          if (!r.ok) {
            var msg = r.data.message || '补图标启动失败';
            if (runIds.length && msg.indexOf('没有缺少图标') >= 0) {
              msg = '所选链接中没有可补图标的（已有图标，或为待审核/全站隐藏库/已删除等不可处理状态）';
            }
            flash(msg, true); return;
          }
          pollIconJob();
        });
      };
      if (ids.length > 400) {
        // P3-4 (global review 2026-12-10): the backend caps a run at 400
        // — confirm first and send only the first 400 (same over-limit
        // pattern as the check selection), so the rest are not silently
        // dropped while the bar claims 400/400 done.
        ask('补图标', '已选 ' + ids.length + ' 条，本轮最多补前 400 条（按编号顺序），其余 ' + (ids.length - 400) + ' 条本次不补，补完后可再勾选跑下一轮。继续？', 'confirm', '', function () { run(ids.slice(0, 400)); });
        return;
      }
      run(ids);
    };
    if (document.getElementById('iconProgress')) {
      api('/api/admin/link-icons/status', 'GET').then(function (r) {
        if (r.ok && r.data.running) pollIconJob();
      }).catch(function () {});
    }
  })();
})();
