// Bellwether dashboard. Plain JavaScript, no build step, no dependencies.
// Everything from the API is written with textContent, never innerHTML,
// so a hostile run id or model output can't inject markup.
(function () {
  'use strict';

  var KEY_HEADER = 'X-Bellwether-Key';
  var STORE = 'bellwether.key';
  var STATUS_EVERY = 5000;   // live state is cheap: memory only
  var HISTORY_EVERY = 30000; // incidents and usage hit the database

  var key = '';
  var days = 7;
  var openIncidents = {};    // ids of postmortems the person has expanded
  var timers = { status: 0, history: 0 };

  function $(id) { return document.getElementById(id); }
  function el(tag, cls, text) {
    var n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = text;
    return n;
  }
  function clear(n) { while (n.firstChild) n.removeChild(n.firstChild); }

  // Session storage may be unavailable (private windows); the page still works.
  function loadKey() { try { return sessionStorage.getItem(STORE) || ''; } catch (e) { return ''; } }
  function saveKey(k) { try { if (k) sessionStorage.setItem(STORE, k); else sessionStorage.removeItem(STORE); } catch (e) { /* ignore */ } }

  function api(path) {
    var headers = {};
    if (key) headers[KEY_HEADER] = key;
    return fetch(path, { headers: headers, cache: 'no-store' }).then(function (r) {
      if (r.status === 401) { var u = new Error('unauthorized'); u.status = 401; throw u; }
      if (!r.ok) { var e = new Error('http ' + r.status); e.status = r.status; throw e; }
      return r.json();
    });
  }

  // ---------- formatting ----------
  function usd(n) {
    if (!n) return '$0.00';
    if (n < 1) return '$' + n.toFixed(4).replace(/0+$/, '').replace(/\.$/, '.00');
    return '$' + n.toLocaleString(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  }
  function num(n) { return Number(n || 0).toLocaleString(); }
  function ago(iso) {
    var s = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
    if (s < 60) return 'just now';
    if (s < 3600) return Math.floor(s / 60) + ' min ago';
    if (s < 86400) return Math.floor(s / 3600) + ' h ago';
    return Math.floor(s / 86400) + ' d ago';
  }
  function whenText(iso) {
    return new Date(iso).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
  }
  var REASONS = {
    budget_exceeded: { label: 'Budget reached', cls: '' },
    loop_detected: { label: 'Loop detected', cls: 'loop' },
    budget_warning: { label: 'Budget warning', cls: '' },
    unpriced_model: { label: 'Model not priced', cls: '' }
  };

  // ---------- screens ----------
  function showLogin(message) {
    stopPolling();
    $('app').hidden = true;
    $('bar-right').hidden = true;
    $('login').hidden = false;
    var err = $('login-error');
    err.hidden = !message;
    err.textContent = message || '';
    $('key').focus();
  }
  function showApp() {
    $('login').hidden = true;
    $('app').hidden = false;
    $('bar-right').hidden = false;
    $('signout').hidden = !key; // with auth off there is nothing to sign out of
  }
  function banner(text) {
    var b = $('banner');
    b.hidden = !text;
    b.textContent = text || '';
  }

  // ---------- right now ----------
  var DEGRADED = {
    no_database: 'No database is set: history is off and today\'s spend is lost on restart.',
    database_down: 'The database is not answering: history may be out of date and incidents are not being saved.',
    spend_not_restored: 'Today\'s spend has not been loaded yet, so budgets may be under-counted.'
  };
  function renderNotices(data) {
    var box = $('notices'); clear(box);
    function add(text) { box.appendChild(el('p', 'banner', text)); }
    if (data.mode === 'observe') add('Observe mode: Bellwether alerts but does not block any call.');
    (data.degraded_reasons || []).forEach(function (r) { add('Degraded: ' + (DEGRADED[r] || r)); });
    var um = data.unpriced_models || [];
    if (um.length) add('No price for: ' + um.join(', ') + '. Their cost is estimated high, so budgets may trip early. Set BELLWETHER_PRICES_FILE.');
  }

  function renderNow(data) {
    renderNotices(data);
    var box = $('now');
    clear(box);
    var list = data.projects || [];
    if (!list.length) {
      box.appendChild(el('p', 'empty', 'No traffic yet. Point an agent at the gateway and its project appears here.'));
      return;
    }
    list.forEach(function (p) {
      var card = el('div', 'proj');
      var top = el('div', 'proj-top');
      top.appendChild(el('span', 'proj-name', p.project));

      var state, cls;
      if (p.budget_exhausted) { state = 'Budget reached. Calls are refused until 00:00 UTC.'; cls = 'bad'; }
      else if (p.blocked_runs > 0) { state = p.blocked_runs + (p.blocked_runs === 1 ? ' run paused for repeating the same call' : ' runs paused for repeating the same call'); cls = 'warn'; }
      else { state = 'Running normally'; cls = 'ok'; }
      top.appendChild(el('span', 'state ' + cls, state));
      card.appendChild(top);

      if (p.budget_micros > 0) {
        var meter = el('div', 'meter' + (p.budget_exhausted ? ' full' : ''));
        meter.setAttribute('role', 'progressbar');
        meter.setAttribute('aria-label', 'Spent today against the daily budget');
        meter.setAttribute('aria-valuemin', '0');
        meter.setAttribute('aria-valuemax', '100');
        var pct = Math.min(100, (p.spent_micros / p.budget_micros) * 100);
        meter.setAttribute('aria-valuenow', String(Math.round(pct)));
        var fill = el('i');
        fill.style.width = pct.toFixed(1) + '%'; // style set through the CSS object model, allowed by the CSP
        meter.appendChild(fill);
        card.appendChild(meter);
      }

      var nums = el('div', 'proj-nums');
      var spent = el('span'); spent.appendChild(document.createTextNode('Spent today ')); spent.appendChild(el('b', '', usd(p.spent_usd)));
      nums.appendChild(spent);
      var budget = el('span');
      if (p.budget_micros > 0) { budget.appendChild(document.createTextNode('Daily budget ')); budget.appendChild(el('b', '', usd(p.budget_usd))); }
      else { budget.textContent = 'No daily budget set'; }
      nums.appendChild(budget);
      var fl = el('span'); fl.appendChild(document.createTextNode('Calls running ')); fl.appendChild(el('b', '', String(p.in_flight)));
      nums.appendChild(fl);
      card.appendChild(nums);
      box.appendChild(card);
    });
  }

  // ---------- spend chart ----------
  var SVGNS = 'http://www.w3.org/2000/svg';
  function svg(tag, attrs) {
    var n = document.createElementNS(SVGNS, tag);
    for (var k in attrs) n.setAttribute(k, attrs[k]);
    return n;
  }
  function niceMax(v) {
    if (v <= 0) return 1;
    var p = Math.pow(10, Math.floor(Math.log10(v)));
    var f = v / p;
    return (f <= 1 ? 1 : f <= 2 ? 2 : f <= 5 ? 5 : 10) * p;
  }
  function ymd(d) { return d.toISOString().slice(0, 10); }

  // Turns the API rows (one per project per day, only days with data) into one
  // entry per calendar day in the range, summing across projects.
  function bucketDays(since, rows, count) {
    var map = {};
    rows.forEach(function (r) {
      var b = map[r.date] || (map[r.date] = { cost: 0, calls: 0, blocked: 0, errors: 0, input: 0, output: 0 });
      b.cost += r.cost_usd; b.calls += r.calls; b.blocked += r.blocked_calls;
      b.errors += r.error_calls; b.input += r.input_tokens; b.output += r.output_tokens;
    });
    var out = [];
    var start = new Date(since + 'T00:00:00Z');
    for (var i = 0; i < count; i++) {
      var d = new Date(start.getTime() + i * 86400000);
      var k = ymd(d);
      var b = map[k] || { cost: 0, calls: 0, blocked: 0, errors: 0, input: 0, output: 0 };
      b.date = k;
      out.push(b);
    }
    return out;
  }

  function renderSpend(data) {
    var list = bucketDays(data.since, data.days || [], days);
    var total = 0; list.forEach(function (d) { total += d.cost; });
    var W = 720, H = 220, L = 52, R = 8, T = 10, B = 26;
    var iw = W - L - R, ih = H - T - B;
    var max = niceMax(Math.max.apply(null, list.map(function (d) { return d.cost; })));
    var band = iw / list.length;
    var bw = Math.min(40, band * 0.62);

    var root = svg('svg', { viewBox: '0 0 ' + W + ' ' + H, role: 'group', 'aria-label': 'Daily spend, last ' + days + ' days, in US dollars' });
    [0, 0.5, 1].forEach(function (t) {
      var y = T + ih - t * ih;
      root.appendChild(svg('line', { x1: L, x2: W - R, y1: y, y2: y, 'class': 'grid' }));
      var lab = svg('text', { x: L - 8, y: y + 4, 'text-anchor': 'end', 'class': 'axis-label' });
      lab.textContent = usd(max * t);
      root.appendChild(lab);
    });

    var tip = $('tip');
    function showTip(d, cx) {
      clear(tip);
      tip.appendChild(el('b', '', d.date + ' (UTC)'));
      tip.appendChild(document.createElement('br'));
      tip.appendChild(document.createTextNode(usd(d.cost) + ' spent'));
      tip.appendChild(document.createElement('br'));
      tip.appendChild(document.createTextNode(num(d.calls) + ' calls, ' + num(d.blocked) + ' blocked, ' + num(d.errors) + ' errors'));
      tip.appendChild(document.createElement('br'));
      tip.appendChild(document.createTextNode(num(d.input) + ' tokens in, ' + num(d.output) + ' out'));
      tip.style.left = Math.min(Math.max((cx / W) * 100, 14), 86) + '%';
      tip.hidden = false;
    }
    function hideTip() { tip.hidden = true; }

    var every = list.length > 14 ? 5 : list.length > 7 ? 2 : 1;
    list.forEach(function (d, i) {
      var x = L + i * band;
      var cx = x + band / 2;
      var h = (d.cost / max) * ih;
      var g = svg('g', {
        'class': 'day', tabindex: '0', role: 'img',
        'aria-label': d.date + ': ' + usd(d.cost) + ' spent, ' + num(d.calls) + ' calls'
      });
      g.appendChild(svg('rect', { 'class': 'hit', x: x, y: T, width: band, height: ih }));
      if (h > 0) g.appendChild(svg('rect', { 'class': 'bar-rect', x: cx - bw / 2, y: T + ih - Math.max(h, 2), width: bw, height: Math.max(h, 2), rx: 3 }));
      g.addEventListener('mouseenter', function () { showTip(d, cx); });
      g.addEventListener('focus', function () { showTip(d, cx); });
      g.addEventListener('mouseleave', hideTip);
      g.addEventListener('blur', hideTip);
      root.appendChild(g);
      if ((list.length - 1 - i) % every === 0) {
        var xl = svg('text', { x: cx, y: H - 8, 'text-anchor': 'middle', 'class': 'axis-label' });
        xl.textContent = d.date.slice(5);
        root.appendChild(xl);
      }
    });

    var chart = $('chart');
    clear(chart);
    chart.appendChild(root);
    var old = $('chart-wrap').querySelector('.chart-empty');
    if (old) old.parentNode.removeChild(old);
    if (total === 0) $('chart-wrap').appendChild(el('div', 'chart-empty', 'No spend recorded in this period.'));

    // The same numbers as a table, for screen readers and for copying.
    var t = $('usage-table');
    clear(t);
    var head = el('tr');
    ['Day (UTC)', 'Spend', 'Calls', 'Blocked', 'Errors', 'Tokens in', 'Tokens out'].forEach(function (h) { head.appendChild(el('th', '', h)); });
    t.appendChild(head);
    list.slice().reverse().forEach(function (d) {
      var tr = el('tr');
      [d.date, usd(d.cost), num(d.calls), num(d.blocked), num(d.errors), num(d.input), num(d.output)].forEach(function (v) { tr.appendChild(el('td', '', v)); });
      t.appendChild(tr);
    });
  }

  // ---------- incidents ----------
  function renderIncidents(data) {
    var box = $('incidents');
    clear(box);
    var list = data.incidents || [];
    if (!list.length) {
      box.appendChild(el('p', 'empty', 'No incidents yet. When a run loops or a project hits its budget, it appears here with a postmortem.'));
      return;
    }
    list.forEach(function (inc) {
      var info = REASONS[inc.reason] || { label: inc.reason, cls: '' };
      var d = el('details', 'inc');
      if (openIncidents[inc.id]) d.open = true;
      d.addEventListener('toggle', function () { if (d.open) openIncidents[inc.id] = true; else delete openIncidents[inc.id]; });

      var s = el('summary');
      var top = el('div', 'inc-top');
      top.appendChild(el('span', 'tag ' + info.cls, info.label));
      top.appendChild(el('strong', '', inc.project));
      var when = el('span', 'inc-meta', ago(inc.time) + ' (' + whenText(inc.time) + ')');
      top.appendChild(when);
      s.appendChild(top);
      s.appendChild(el('p', 'inc-detail', inc.detail));
      d.appendChild(s);

      var body = el('div', 'inc-body');
      body.appendChild(el('h3', '', 'Postmortem'));
      if (inc.postmortem) body.appendChild(el('p', 'postmortem', inc.postmortem));
      else body.appendChild(el('p', 'muted', 'Postmortem pending. It appears here a few seconds after the incident once an Anthropic key is configured.'));
      body.appendChild(el('h3', '', 'Run'));
      body.appendChild(el('p', 'inc-run', inc.run_key));
      d.appendChild(body);
      box.appendChild(d);
    });
  }

  // ---------- loading ----------
  function stamp() { $('updated').textContent = 'Updated ' + new Date().toLocaleTimeString(); }

  function handle(err, what) {
    if (err && err.status === 401) { saveKey(''); key = ''; showLogin('That key was not accepted. Check that it is a read-only key (bw_read_).'); return; }
    if (err && err.status === 503) { banner('Spend history and incidents need a database. Start Bellwether with BELLWETHER_DATABASE_URL set (try: make db, then make demo). Live status above works without one.'); return; }
    banner('Cannot reach Bellwether. Retrying.');
  }

  function loadStatus() {
    return api('/v1/status').then(function (d) { renderNow(d); stamp(); }, function (e) { handle(e, 'status'); });
  }
  function loadHistory() {
    return Promise.all([
      api('/v1/usage?days=' + days).then(renderSpend),
      api('/v1/incidents?limit=50').then(renderIncidents)
    ]).then(function () { banner(''); }, function (e) { handle(e, 'history'); });
  }

  function tick(name, fn, every) {
    timers[name] = setTimeout(function () {
      if (document.hidden) { tick(name, fn, every); return; }
      fn().then(function () { tick(name, fn, every); });
    }, every);
  }
  function startPolling() { stopPolling(); tick('status', loadStatus, STATUS_EVERY); tick('history', loadHistory, HISTORY_EVERY); }
  function stopPolling() { clearTimeout(timers.status); clearTimeout(timers.history); }

  // ---------- demo buttons (only exist when running `bellwether demo`) ----------
  function demoCall(path, method) {
    var headers = {};
    if (key) headers[KEY_HEADER] = key;
    return fetch(path, { method: method, headers: headers, cache: 'no-store' }).then(function (r) {
      return r.json().then(function (j) { if (!r.ok) throw new Error(j.error || ('http ' + r.status)); return j; });
    });
  }
  function setupDemo() {
    demoCall('/demo/actions', 'GET').then(function (d) {
      var box = $('try-buttons'); clear(box);
      (d.actions || []).forEach(function (a) {
        var wrap = el('div', 'try-item');
        var b = el('button', 'try-btn', a.label);
        b.type = 'button';
        b.addEventListener('click', function () {
          b.disabled = true; $('try-result').textContent = 'Working…';
          demoCall('/demo/action/' + encodeURIComponent(a.name), 'POST').then(function (r) {
            $('try-result').textContent = r.message;
          }, function (e) {
            $('try-result').textContent = 'Problem: ' + e.message;
          }).then(function () {
            b.disabled = false;
            loadStatus(); setTimeout(loadStatus, 1500); setTimeout(loadHistory, 2500);
          });
        });
        wrap.appendChild(b); wrap.appendChild(el('p', 'muted small', a.help));
        box.appendChild(wrap);
      });
      $('try').hidden = false;
    }, function () { $('try').hidden = true; });
  }

  function boot() {
    api('/v1/status').then(function (d) {
      showApp();
      renderNow(d); stamp();
      setupDemo();
      loadHistory();
      startPolling();
    }, function (e) {
      if (e && e.status === 401) showLogin(key ? 'That key was not accepted. Check that it is a read-only key (bw_read_).' : '');
      else { showApp(); banner('Cannot reach Bellwether. Retrying.'); startPolling(); }
    });
  }

  // ---------- wiring ----------
  $('login-form').addEventListener('submit', function (ev) {
    ev.preventDefault();
    key = $('key').value.trim();
    $('key').value = '';
    if (!key) return;
    saveKey(key);
    boot();
  });
  $('signout').addEventListener('click', function () { saveKey(''); key = ''; showLogin(''); });
  Array.prototype.forEach.call(document.querySelectorAll('.range button'), function (b) {
    b.addEventListener('click', function () {
      days = parseInt(b.getAttribute('data-days'), 10);
      Array.prototype.forEach.call(document.querySelectorAll('.range button'), function (x) {
        x.setAttribute('aria-pressed', x === b ? 'true' : 'false');
      });
      loadHistory();
    });
  });
  document.addEventListener('visibilitychange', function () {
    if (!document.hidden && !$('app').hidden) { loadStatus(); loadHistory(); }
  });

  key = loadKey();
  boot();
})();
