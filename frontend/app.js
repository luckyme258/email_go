(function () {
  var pending = {};
  var seq = 1;

  function setStatus(s) { document.getElementById('status').textContent = s; }

  // 桥函数是页面初始化后才注入的，早调用会静默失败，这里等它出现。
  function api(method, args) {
    return new Promise(function (resolve, reject) {
      var waited = 0;
      function fire() {
        if (typeof window.bridge !== 'function') {
          waited += 60;
          if (waited > 8000) { reject(new Error('桥接未就绪')); return; }
          setTimeout(fire, 60);
          return;
        }
        var id = seq++;
        pending[id] = { resolve: resolve, reject: reject };
        try {
          window.bridge(JSON.stringify({ id: id, method: method, args: args || {} }));
        } catch (e) {
          delete pending[id];
          reject(e);
        }
      }
      fire();
    });
  }

  window.__resp = function (id, ok, payload) {
    var p = pending[id];
    if (!p) return;
    delete pending[id];
    if (ok) {
      var v = null;
      if (payload) { try { v = JSON.parse(payload); } catch (e) { v = payload; } }
      p.resolve(v);
    } else {
      p.reject(new Error(payload || 'unknown error'));
    }
  };

  var state = {
    account: null,
    mailbox: 'INBOX',
    mails: [],
    selectedUID: 0,
    keyword: ''
  };

  function folderLabel(name) {
    if (name === 'INBOX') return '收件箱';
    if (/^(Sent|Sent Messages|已发送)/i.test(name)) return '已发送';
    if (/^(Drafts|草稿)/i.test(name)) return '草稿箱';
    if (/^(Trash|Deleted|已删除|垃圾箱)/i.test(name)) return '垃圾箱';
    return name;
  }

  function resetReader() {
    state.mails = [];
    state.selectedUID = 0;
    state.keyword = '';
    document.getElementById('search').value = '';
    document.getElementById('attachments').innerHTML = '';
    document.getElementById('body').style.display = 'none';
    document.getElementById('empty').style.display = 'flex';
    document.getElementById('subject').className = 'placeholder';
    document.getElementById('subject').textContent = '选择一封邮件开始阅读';
    document.getElementById('meta').textContent = '';
    updateActions();
  }

  function pad(n) { return n < 10 ? '0' + n : '' + n; }

  function fmtDate(s) {
    if (!s) return '';
    var d = new Date(s);
    if (isNaN(d.getTime())) return '';
    var now = new Date();
    var sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
    if (sameDay) return pad(d.getHours()) + ':' + pad(d.getMinutes());
    return pad(d.getMonth() + 1) + '-' + pad(d.getDate());
  }

  function fmtBytes(n) {
    if (!n || n < 0) return '';
    if (n < 1024) return n + ' B';
    if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
    return (n / 1024 / 1024).toFixed(1) + ' MB';
  }

  function fail(e) {
    setStatus('出错：' + (e && e.message ? e.message : e));
  }

  function parseErr(e) {
    var msg = (e && e.message) ? e.message : String(e);
    if (typeof msg !== 'string') msg = JSON.stringify(msg);
    try {
      var p = JSON.parse(msg);
      if (p && p.code) return { code: p.code, message: String(p.message || msg) };
    } catch (_) { /* 不是 JSON 错误体 */ }
    return { code: 'err', message: msg };
  }

  var pwdCtx = null;

  function openPwdModal(message, retry) {
    pwdCtx = { retry: retry || null };
    var sel = document.getElementById('account');
    var opt = sel.options[sel.selectedIndex];
    var desc = message ? message + '\n\n' : '';
    desc += '账户：' + (opt ? opt.textContent.replace(' ⚠️', '') : state.account) + '\n更新后会立即用新凭据重连。';
    document.getElementById('modalDesc').textContent = desc;
    document.getElementById('pwdInput').value = '';
    document.getElementById('modal').className = '';
    setTimeout(function () { document.getElementById('pwdInput').focus(); }, 30);
  }

  function closePwdModal() {
    document.getElementById('modal').className = 'hidden';
    pwdCtx = null;
  }

  // 统一的错误出口：凭据被拒就走更新授权码弹窗，其他错误只更新状态栏。
  function handleErr(e, retry) {
    var info = parseErr(e);
    if (info.code === 'auth') {
      openPwdModal('服务器拒绝了这个账户的授权码，可能已过期、被重置或填错。', retry);
    } else {
      setStatus('出错：' + info.message);
    }
  }

  function renderList() {
    var listEl = document.getElementById('list');
    var kw = state.keyword.trim().toLowerCase();
    var items = state.mails.filter(function (m) {
      if (!kw) return true;
      return (m.subject || '').toLowerCase().indexOf(kw) >= 0 || (m.from || '').toLowerCase().indexOf(kw) >= 0;
    });

    listEl.innerHTML = '';
    document.getElementById('listMeta').textContent =
      (state.mails.length && state.mails.length) + ' 封' + (kw ? '｜匹配 ' + items.length : '');

    items.forEach(function (m) {
      var li = document.createElement('li');
      li.className = (m.seen ? 'read' : '') + (m.uid === state.selectedUID ? ' active' : '');
      li.dataset.uid = m.uid;
      li.innerHTML =
        '<div class="row1"><div class="dot ' + (m.seen ? 'read' : '') + '"></div>' +
        '<span class="from"></span><span class="date">' + fmtDate(m.date) + '</span></div>' +
        '<div class="subj"></div>';
      li.querySelector('.from').textContent = m.from || '(未知发件人)';
      li.querySelector('.subj').textContent = m.subject || '(无主题)';
      li.addEventListener('click', function () { openMail(m); });
      listEl.appendChild(li);
    });

    document.getElementById('listFoot').className = items.length ? '' : '';
  }

  function updateActions() {
    var on = state.selectedUID !== 0;
    document.getElementById('btnRead').disabled = !on;
    document.getElementById('btnDelete').disabled = !on;
  }

  function openMail(m) {
    state.selectedUID = m.uid;
    renderList();
    updateActions();

    document.getElementById('subject').className = '';
    document.getElementById('subject').textContent = m.subject || '(无主题)';
    document.getElementById('meta').textContent =
      (m.from || '') + '　·　' + (m.date ? new Date(m.date).toLocaleString('zh-CN') : '') +
      (m.size ? '　·　' + fmtBytes(m.size) : '');

    var attEl = document.getElementById('attachments');
    attEl.innerHTML = '';

    setStatus('正在读取正文…');
    api('body', { account: state.account, mailbox: state.mailbox, uid: m.uid }).then(function (b) {
      showBody(b);
      setStatus('已加载');
      // GUI 里看过就算已读，和 CLI 的自动标记行为保持一致
      if (!m.seen) {
        m.seen = true;
        renderList();
        api('mark', { account: state.account, mailbox: state.mailbox, uid: m.uid }).catch(function () {});
      }
    }).catch(function (e) {
      handleErr(e, function () { openMail(m); });
    });
  }

  function showBody(b) {
    var iframe = document.getElementById('body');
    var empty = document.getElementById('empty');
    empty.style.display = 'none';
    iframe.style.display = 'block';

    var content;
    if (b && b.html) {
      content = b.html;
    } else {
      var text = (b && b.text) || '[无正文内容]';
      content = '<pre style="white-space:pre-wrap;word-break:break-word;margin:0;padding:20px;font:14px/1.7 \'Microsoft YaHei UI\',sans-serif;color:#222">' +
        text.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;') + '</pre>';
    }
    iframe.srcdoc = '<!doctype html><meta charset="utf-8">' +
      '<style>html,body{margin:0;padding:16px 22px;background:#fff;color:#222;font:14px/1.65 "Microsoft YaHei UI",sans-serif}' +
      'img{max-width:100%;height:auto}table{max-width:100%}' +
      'body::-webkit-scrollbar{width:10px}body::-webkit-scrollbar-thumb{background:#c9ced6;border-radius:6px}</style>' +
      content;

    var attEl = document.getElementById('attachments');
    attEl.innerHTML = '';
    (b && b.attachments ? b.attachments : []).forEach(function (a) {
      var chip = document.createElement('div');
      chip.className = 'chip';
      chip.title = '点击保存到下载目录';
      chip.innerHTML = '<span class="name"></span><span class="size"></span>';
      chip.querySelector('.name').textContent = a.name || '附件';
      chip.querySelector('.size').textContent = a.size > 0 ? fmtBytes(a.size) : '(未下载)';
      chip.addEventListener('click', function () {
        setStatus('正在保存 ' + (a.name || '') + ' …');
        api('save', { account: state.account, mailbox: state.mailbox, uid: state.selectedUID, index: a.index }).then(function (r) {
          setStatus('已保存到 ' + r.path);
        }).catch(function (e) { handleErr(e, null); });
      });
      attEl.appendChild(chip);
    });
  }

  function loadAccounts() {
    return api('accounts').then(function (accs) {
      var sel = document.getElementById('account');
      sel.innerHTML = '';
      accs.forEach(function (a) {
        var opt = document.createElement('option');
        opt.value = a.name;
        opt.textContent = a.name + ' · ' + a.email + (a.plaintext ? ' ⚠️' : '');
        sel.appendChild(opt);
      });
      state.account = sel.value = accs.length ? accs[0].name : '';
      if (accs.some(function (a) { return a.plaintext; })) {
        setStatus('提示：login.json 里有明文密码，建议改用 password_env');
      }
    });
  }

  function loadList(more) {
    setStatus(more ? '加载更多…' : '正在连接服务器…');
    return api(more ? 'more' : 'list', { account: state.account, mailbox: state.mailbox }).then(function (mails) {
      var got = mails || [];
      state.mails = more ? state.mails.concat(got) : got;
      document.getElementById('listFoot').className = state.mails.length ? 'show' : '';
      renderList();
      setStatus('共 ' + state.mails.length + ' 封');
    }).catch(function (e) {
      var info = parseErr(e);
      // 有些服务商（比如网易）限制第三方客户端访问非收件箱文件夹，
      // 切过去会直接 SELECT 失败，这里自动退回收件箱而不是留一个空列表。
      if (state.mailbox !== 'INBOX' && !more) {
        state.mailbox = 'INBOX';
        var sel = document.getElementById('folder');
        if (sel.querySelector('option[value="INBOX"]')) sel.value = 'INBOX';
        resetReader();
        setStatus('无法打开该文件夹：' + info.message + '，已回到收件箱');
        return loadList(false);
      }
      handleErr(e, function () { loadList(more); });
    });
  }

  function loadFolders() {
    return api('folders', { account: state.account }).then(function (names) {
      var sel = document.getElementById('folder');
      var list = (names || []).slice();
      if (list.indexOf('INBOX') < 0) list.unshift('INBOX');
      sel.innerHTML = '';
      list.forEach(function (n) {
        var opt = document.createElement('option');
        opt.value = n;
        opt.textContent = folderLabel(n);
        sel.appendChild(opt);
      });
      if (list.indexOf(state.mailbox) >= 0) sel.value = state.mailbox;
      else { state.mailbox = 'INBOX'; sel.value = 'INBOX'; }
    }).catch(function () {
      // 服务器不支持 LIST 或者权限不足时，至少保住收件箱可用
      document.getElementById('folder').innerHTML = '<option value="INBOX">收件箱</option>';
      state.mailbox = 'INBOX';
    });
  }

  document.getElementById('account').addEventListener('change', function (e) {
    state.account = e.target.value;
    state.mailbox = 'INBOX';
    resetReader();
    loadFolders().then(function () { return loadList(false); });
  });

  document.getElementById('folder').addEventListener('change', function (e) {
    state.mailbox = e.target.value || 'INBOX';
    resetReader();
    loadList(false);
  });

  document.getElementById('refresh').addEventListener('click', function () { loadList(false); });
  document.getElementById('more').addEventListener('click', function () { loadList(true); });

  document.getElementById('search').addEventListener('input', function (e) {
    state.keyword = e.target.value;
    renderList();
  });

  document.getElementById('btnRead').addEventListener('click', function () {
    var uid = state.selectedUID;
    if (!uid) return;
    api('mark', { account: state.account, mailbox: state.mailbox, uid: uid }).then(function () {
      var m = state.mails.filter(function (x) { return x.uid === uid; })[0];
      if (m) { m.seen = true; renderList(); }
      setStatus('已标记为已读');
    }).catch(function (e) { handleErr(e, null); });
  });

  document.getElementById('btnDelete').addEventListener('click', function () {
    var uid = state.selectedUID;
    if (!uid) return;
    if (!confirm('确认删除这封邮件？')) return;
    setStatus('正在删除…');
    api('delete', { account: state.account, mailbox: state.mailbox, uid: uid }).then(function () {
      state.mails = state.mails.filter(function (x) { return x.uid !== uid; });
      state.selectedUID = 0;
      renderList();
      updateActions();
      document.getElementById('body').style.display = 'none';
      document.getElementById('empty').style.display = 'flex';
      document.getElementById('subject').className = 'placeholder';
      document.getElementById('subject').textContent = '选择一封邮件开始阅读';
      document.getElementById('meta').textContent = '';
      document.getElementById('attachments').innerHTML = '';
      setStatus('已删除');
    }).catch(function (e) { handleErr(e, null); });
  });

  // 列表宽度可拖拽，记在本地存储里，下次打开保持
  (function () {
    var pane = document.getElementById('listPane');
    var sp = document.getElementById('splitter');
    var dragging = false;

    try {
      var saved = parseInt(localStorage.getItem('listWidth'), 10);
      if (saved >= 220 && saved <= 620) pane.style.width = saved + 'px';
    } catch (_) { /* 无 localStorage 就算了 */ }

    sp.addEventListener('mousedown', function (e) {
      dragging = true;
      sp.classList.add('dragging');
      document.body.style.cursor = 'col-resize';
      document.body.style.userSelect = 'none';
      e.preventDefault();
    });
    window.addEventListener('mousemove', function (e) {
      if (!dragging) return;
      var w = Math.max(220, Math.min(620, e.clientX));
      pane.style.width = w + 'px';
    });
    window.addEventListener('mouseup', function () {
      if (!dragging) return;
      dragging = false;
      sp.classList.remove('dragging');
      document.body.style.cursor = '';
      document.body.style.userSelect = '';
      try { localStorage.setItem('listWidth', parseInt(pane.style.width, 10)); } catch (_) {}
    });
  })();

  // 专注模式：置顶全屏，压住桌面上的监控浮窗之类的遮挡
  var focusOn = false;
  function toggleFocus() {
    api('fullscreen').then(function (r) {
      focusOn = !!(r && r.fullscreen);
      document.getElementById('focusBtn').textContent = focusOn ? '退出专注' : '专注';
      setStatus(focusOn ? '专注模式：F11 / Esc 退出' : '已退出专注模式');
    }).catch(function (e) { handleErr(e, null); });
  }
  document.getElementById('focusBtn').addEventListener('click', toggleFocus);
  window.addEventListener('keydown', function (e) {
    if (e.key === 'F11') { e.preventDefault(); toggleFocus(); }
    else if (e.key === 'Escape' && focusOn) { toggleFocus(); }
  });

  document.getElementById('pwdBtn').addEventListener('click', function () {
    if (!state.account) return;
    openPwdModal('手动更新当前账户的授权码。', null);
  });

  document.getElementById('pwdCancel').addEventListener('click', closePwdModal);

  document.getElementById('pwdSave').addEventListener('click', function () {
    var input = document.getElementById('pwdInput');
    var val = input.value.trim();
    if (!val) {
      document.getElementById('modalDesc').textContent = '授权码不能为空。';
      return;
    }
    var retry = pwdCtx && pwdCtx.retry;
    var btn = document.getElementById('pwdSave');
    btn.disabled = true;
    setStatus('正在保存授权码…');
    api('updatePwd', { account: state.account, password: val }).then(function (r) {
      btn.disabled = false;
      document.getElementById('modal').className = 'hidden';
      pwdCtx = null;
      setStatus('授权码已保存到 ' + (r && r.path ? r.path : 'login.json') + '，正在重连…');
      if (retry) retry(); else loadList(false);
    }).catch(function (e) {
      btn.disabled = false;
      var info = parseErr(e);
      document.getElementById('modalDesc').textContent = '保存失败：' + info.message;
    });
  });

  document.getElementById('pwdInput').addEventListener('keydown', function (e) {
    if (e.key === 'Enter') document.getElementById('pwdSave').click();
  });

  loadAccounts()
    .then(function () { return loadFolders(); })
    .then(function () { return loadList(false); })
    .catch(function (e) { handleErr(e, null); });
})();


