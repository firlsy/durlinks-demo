/* ============================================================
   DurLinks 管理端 · 原型交互（纯静态，无后端依赖）
   包含：侧边栏注入、标签页、弹窗、表格全选、Toast
   ============================================================ */
(function () {
  'use strict';

  var PAGES = [
    { key: 'dashboard',   file: 'dashboard.html',        label: '数据看板',   icon: 'grid' },
    { key: 'publish',     file: 'publish-management.html', label: '发布管理', icon: 'folder' },
    { key: 'tasks',       file: 'task-center.html',       label: '任务中心',   icon: 'list', badge: 3 },
    { key: 'submissions', file: 'submission-review.html', label: '投稿管理',   icon: 'inbox', badge: 6 },
    { key: 'categories',  file: 'category-management.html', label: '分组管理', icon: 'tag' },
    { key: 'users',       file: 'user-management.html',   label: '用户管理',   icon: 'users' },
    { key: 'llm',         file: 'llm-settings.html',      label: 'LLM 设置',   icon: 'spark' },
    { key: 'account',     file: 'account-security.html',  label: '账号设置',   icon: 'gear' }
  ];

  var ICONS = {
    grid: '<rect x="3" y="3" width="7.5" height="7.5" rx="1.6"/><rect x="13.5" y="3" width="7.5" height="7.5" rx="1.6"/><rect x="3" y="13.5" width="7.5" height="7.5" rx="1.6"/><rect x="13.5" y="13.5" width="7.5" height="7.5" rx="1.6"/>',
    folder: '<path d="M3 7.5A2.5 2.5 0 0 1 5.5 5h3.8l2 2.6h7.2A2.5 2.5 0 0 1 21 10.1v7.4A2.5 2.5 0 0 1 18.5 20h-13A2.5 2.5 0 0 1 3 17.5z"/>',
    list: '<path d="M9 4.8h9.2A1.8 1.8 0 0 1 20 6.6v12.6a1.8 1.8 0 0 1-1.8 1.8H9"/><path d="M9 4.8A1.8 1.8 0 0 0 7.2 3H5.4A1.8 1.8 0 0 0 3.6 4.8v14.4A1.8 1.8 0 0 0 5.4 21h1.8A1.8 1.8 0 0 0 9 19.2z"/><path d="M12.2 9.2h4.4M12.2 13h4.4M12.2 16.8h2.6"/><path d="M5 8.4h2.4M5 12.2h2.4M5 16h2.4"/>',
    inbox: '<path d="M4 13.5V6.2A2.2 2.2 0 0 1 6.2 4h11.6A2.2 2.2 0 0 1 20 6.2v7.3"/><path d="M4 13.5h4l1.2 2h5.6l1.2-2h4v4.3A2.2 2.2 0 0 1 17.8 20H6.2A2.2 2.2 0 0 1 4 17.8z"/>',
    tag: '<rect x="3" y="4" width="18" height="16" rx="2.2"/><path d="M7 9.5h10M7 14.5h6"/>',
    users: '<circle cx="9.2" cy="8" r="3.2"/><path d="M3.6 19c0-2.9 2.5-4.7 5.6-4.7s5.6 1.8 5.6 4.7"/><path d="M16.2 5.6a3 3 0 0 1 0 5.6M17.8 14.8c2 .5 3.4 1.9 3.4 4.2"/>',
    spark: '<path d="M11 3.5l1.7 4.8 4.8 1.7-4.8 1.7L11 16.5 9.3 11.7 4.5 10l4.8-1.7z"/><path d="M18 15.5l.8 2 2 .8-2 .8-.8 2-.8-2-2-.8 2-.8z"/>',
    gear: '<circle cx="12" cy="12" r="3.1"/><path d="M12 3.2v2.3M12 18.5v2.3M4.8 4.8l1.6 1.6M17.6 17.6l1.6 1.6M3.2 12h2.3M18.5 12h2.3M4.8 19.2l1.6-1.6M17.6 6.4l1.6-1.6"/>'
  };

  function svg(name) {
    return '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" ' +
      'stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' + (ICONS[name] || '') + '</svg>';
  }

  function buildSidebar(host) {
    var active = host.getAttribute('data-active') || '';
    var items = PAGES.map(function (p) {
      return '<a class="nav-item' + (p.key === active ? ' active' : '') + '" href="' + p.file + '">' +
        svg(p.icon) + '<span class="txt">' + p.label + '</span>' +
        (p.badge ? '<span class="nav-badge">' + p.badge + '</span>' : '') +
        '</a>';
    }).join('');

    host.innerHTML =
      '<div class="brand">' +
        '<div class="brand-logo">DL</div>' +
        '<div class="brand-text">' +
          '<div class="brand-name">durlinks-demo</div>' +
          '<div class="brand-sub">链接仓库 · 管理控制台</div>' +
        '</div>' +
      '</div>' +
      '<nav class="nav">' +
        '<div class="nav-label">主菜单</div>' + items +
      '</nav>' +
      '<div class="side-foot">' +
        '<div class="lang-row"><span>语言</span><button class="on">中文</button>' +
          '<button class="off" title="英文界面暂未迁移">EN</button>' +
          '<button class="icon-btn" data-fold title="收起菜单" style="margin-left:auto">«</button>' +
        '</div>' +
        '<div class="user-card">' +
          '<div class="avatar">A</div>' +
          '<div class="user-meta">' +
            '<div class="user-name">admin</div>' +
            '<div class="user-role">超级管理员</div>' +
          '</div>' +
          '<button class="icon-btn" data-toast="演示：退出登录" title="退出">⇥</button>' +
        '</div>' +
      '</div>';
  }

  /* ---------- 侧边栏折叠 ---------- */
  function bindFold() {
    document.addEventListener('click', function (e) {
      var btn = e.target.closest('[data-fold]');
      if (!btn) return;
      var app = document.querySelector('.app');
      if (!app) return;
      app.classList.toggle('nav-mini');
      btn.textContent = app.classList.contains('nav-mini') ? '»' : '«';
    });
  }

  /* ---------- 标签页 ---------- */
  function bindTabs() {
    document.addEventListener('click', function (e) {
      var tab = e.target.closest('[data-tab]');
      if (!tab) return;
      var group = tab.closest('[data-tabs]');
      if (!group) return;
      var key = tab.getAttribute('data-tab');
      group.querySelectorAll('[data-tab]').forEach(function (t) {
        t.classList.toggle('on', t === tab);
        t.setAttribute('aria-selected', t === tab ? 'true' : 'false');
      });
      var scope = group.getAttribute('data-scope');
      var root = scope ? document.getElementById(scope) : document;
      root.querySelectorAll('[data-panel]').forEach(function (p) {
        p.hidden = p.getAttribute('data-panel') !== key;
      });
    });
  }

  /* ---------- 弹窗 ---------- */
  function openModal(id) {
    var m = document.getElementById(id);
    if (!m) return;
    m.classList.add('open');
    document.body.style.overflow = 'hidden';
    var first = m.querySelector('input, textarea, select');
    if (first) setTimeout(function () { first.focus(); }, 60);
  }
  function closeModal(el) {
    var m = el && el.closest ? el.closest('.modal-mask') : document.getElementById(el);
    if (!m) return;
    m.classList.remove('open');
    if (!document.querySelector('.modal-mask.open')) document.body.style.overflow = '';
  }

  function bindModals() {
    document.addEventListener('click', function (e) {
      var opener = e.target.closest('[data-open]');
      if (opener) {
        e.preventDefault();
        openModal(opener.getAttribute('data-open'));
        return;
      }
      var closer = e.target.closest('[data-close]');
      if (closer) { e.preventDefault(); closeModal(closer); return; }
      if (e.target.classList.contains('modal-mask')) closeModal(e.target);
    });
    document.addEventListener('keydown', function (e) {
      if (e.key === 'Escape') {
        var m = document.querySelector('.modal-mask.open');
        if (m) closeModal(m);
      }
    });
  }

  /* ---------- 表格全选 ---------- */
  function bindCheckAll() {
    document.addEventListener('change', function (e) {
      var all = e.target.closest('[data-checkall]');
      if (!all) return;
      var table = all.closest('table') || document;
      table.querySelectorAll('tbody .row-check').forEach(function (c) { c.checked = all.checked; });
      syncSelected(table);
    });
    document.addEventListener('change', function (e) {
      if (!e.target.classList.contains('row-check')) return;
      syncSelected(e.target.closest('table'));
    });
  }

  function syncSelected(table) {
    if (!table) return;
    var checks = table.querySelectorAll('.row-check');
    var on = table.querySelectorAll('.row-check:checked');
    checks.forEach(function (c) { c.closest('tr').classList.toggle('is-selected', c.checked); });
    var all = table.querySelector('[data-checkall]');
    if (all) {
      all.checked = checks.length > 0 && on.length === checks.length;
      all.indeterminate = on.length > 0 && on.length < checks.length;
    }
    var counter = document.querySelector('[data-sel-count]');
    if (counter) counter.textContent = on.length;
    var bar = document.querySelector('[data-sel-bar]');
    if (bar) bar.hidden = on.length === 0;
  }

  /* ---------- Toast ---------- */
  var toastEl, toastTimer;
  function toast(msg) {
    if (!toastEl) {
      toastEl = document.createElement('div');
      toastEl.className = 'toast';
      document.body.appendChild(toastEl);
    }
    toastEl.textContent = msg;
    requestAnimationFrame(function () { toastEl.classList.add('show'); });
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { toastEl.classList.remove('show'); }, 1800);
  }
  window.toast = toast;

  function bindToast() {
    document.addEventListener('click', function (e) {
      var t = e.target.closest('[data-toast]');
      if (!t) return;
      toast(t.getAttribute('data-toast'));
    });
  }

  /* ---------- 启动 ---------- */
  document.addEventListener('DOMContentLoaded', function () {
    var host = document.querySelector('[data-sidebar]');
    if (host) buildSidebar(host);
    bindFold();
    bindTabs();
    bindModals();
    bindCheckAll();
    bindToast();
    var d = document.querySelector('[data-sel-count]');
    if (d) d.textContent = '0';

    // 便于设计评审：?open=modalId 可直接打开某个弹窗（如 publish-management.html?open=importModal）
    var openId = (location.search.match(/[?&]open=([\w-]+)/) || [])[1];
    if (openId) openModal(openId);
  });
})();
