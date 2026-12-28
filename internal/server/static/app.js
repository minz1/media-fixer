(function () {
  "use strict";

  var restartingText = function () {
    return (document.body && document.body.dataset.restartingText) || "";
  };

  var noticeEl = function () { return document.getElementById("notice"); };
  var keyOf = function (ctx) { return ctx && ctx.request ? ctx.request.method + " " + ctx.request.action : ""; };

  var showNotice = function (text, ctx, tone) {
    var n = noticeEl();
    if (!n) return;
    var p = document.createElement("p");
    p.className = "notice " + (tone || "notice-err");
    p.textContent = text;
    p.dataset.src = keyOf(ctx);
    n.replaceChildren(p);
  };

  var isEditable = function (el) {
    if (!el) return false;
    var tag = el.tagName;
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || el.isContentEditable;
  };

  var isOperatorBusy = function () {
    if (document.querySelector('[data-armed="1"]')) return true;
    if (document.querySelector("dialog[open]")) return true;
    if (isEditable(document.activeElement)) return true;
    return false;
  };

  var deferredSwaps = new Map();
  var deferredIndicator = function (count) {
    var el = document.getElementById("deferred-status");
    if (!el) return;
    if (count > 0) {
      el.hidden = false;
      el.textContent = "updates deferred";
    } else {
      el.hidden = true;
      el.textContent = "";
    }
  };

  var snapshotUIState = function () {
    var openDetails = [];
    document.querySelectorAll("details[data-details-key][open]").forEach(function (d) {
      openDetails.push(d.dataset.detailsKey);
    });
    var closedDetails = [];
    document.querySelectorAll("details[data-default-open]:not([open])").forEach(function (d) {
      closedDetails.push(d.dataset.detailsKey);
    });
    var checks = {};
    document.querySelectorAll("[data-preserve-check]").forEach(function (c) {
      checks[c.dataset.preserveCheck] = !!c.checked;
    });
    var selected = document.querySelector("[data-row-id].is-selected");
    return {
      scrollX: window.scrollX,
      scrollY: window.scrollY,
      openDetails: openDetails,
      closedDetails: closedDetails,
      checks: checks,
      selectedRowId: selected ? selected.dataset.rowId : ""
    };
  };

  var restoreUIState = function (snap, skipScroll) {
    if (!snap) return;
    snap.openDetails.forEach(function (k) {
      var d = document.querySelector('details[data-details-key="' + CSS.escape(k) + '"]');
      if (d) d.open = true;
    });
    snap.closedDetails.forEach(function (k) {
      var d = document.querySelector('details[data-details-key="' + CSS.escape(k) + '"]');
      if (d) d.open = false;
    });
    Object.keys(snap.checks).forEach(function (k) {
      var c = document.querySelector('[data-preserve-check="' + CSS.escape(k) + '"]');
      if (c) c.checked = snap.checks[k];
    });
    arrangeIncidents();
    if (snap.selectedRowId) {
      var row = document.querySelector('[data-row-id="' + CSS.escape(snap.selectedRowId) + '"]');
      if (row && !row.hidden) row.classList.add("is-selected");
    }
    if (!skipScroll) {
      window.scrollTo(snap.scrollX, snap.scrollY);
    }
  };

  var flushDeferredSwaps = function () {
    if (deferredSwaps.size === 0 || isOperatorBusy()) return;
    var snap = snapshotUIState();
    var parser = new DOMParser();
    deferredSwaps.forEach(function (html, targetId) {
      var current = document.getElementById(targetId);
      if (!current) return;
      var doc = parser.parseFromString(html, "text/html");
      var next = doc.getElementById(targetId) || doc.body.firstElementChild;
      if (next) {
        current.replaceWith(next);
        if (window.htmx && typeof window.htmx.process === "function") {
          window.htmx.process(next);
        }
      }
    });
    deferredSwaps.clear();
    deferredIndicator(0);
    restoreUIState(snap, false);
  };

  var clearArmed = function (form) {
    delete form.dataset.armed;
    var btn = form.querySelector('button[type="submit"], button:not([type])');
    if (btn) {
      btn.classList.remove("is-armed");
      btn.removeAttribute("aria-pressed");
      if (btn.dataset.origLabel) {
        btn.textContent = btn.dataset.origLabel;
        delete btn.dataset.origLabel;
      }
    }
    var note = form.querySelector(".arm-note");
    if (note) note.remove();
    var cancel = form.querySelector("[data-arm-cancel]");
    if (cancel) cancel.remove();
  };

  var disarmForm = function (form) {
    if (!form || form.dataset.armed !== "1") return;
    clearArmed(form);
    flushDeferredSwaps();
  };

  var disarmAll = function () {
    document.querySelectorAll('form[data-armed="1"]').forEach(disarmForm);
  };

  var armForm = function (form) {
    disarmAll();
    var btn = form.querySelector('button[type="submit"], button:not([type])');
    if (!btn) return;
    form.dataset.armed = "1";
    btn.dataset.origLabel = btn.textContent.trim();
    btn.textContent = btn.dataset.armLabel || ("Confirm " + btn.dataset.origLabel);
    btn.classList.add("is-armed");
    btn.setAttribute("aria-pressed", "true");

    var cancel = document.createElement("button");
    cancel.type = "button";
    cancel.className = "btn btn-secondary btn-xs";
    cancel.dataset.armCancel = "1";
    cancel.textContent = "Cancel";
    btn.insertAdjacentElement("afterend", cancel);

    var prompt = form.dataset.confirm;
    if (prompt) {
      var note = document.createElement("span");
      note.className = "arm-note";
      note.textContent = prompt;
      cancel.insertAdjacentElement("afterend", note);
    }
  };

  document.addEventListener("submit", function (e) {
    var form = e.target;
    if (!form || !form.matches || !form.matches("form[data-confirm]")) return;
    if (form.dataset.armed === "1") {
      clearArmed(form);
      return;
    }
    e.preventDefault();
    e.stopImmediatePropagation();
    armForm(form);
  }, true);

  document.addEventListener("click", function (e) {
    var cancelBtn = e.target.closest && e.target.closest("[data-arm-cancel]");
    if (cancelBtn) {
      e.preventDefault();
      disarmForm(cancelBtn.closest("form"));
      return;
    }
    var armed = document.querySelector('form[data-armed="1"]');
    if (armed && !armed.contains(e.target)) {
      disarmForm(armed);
    }

    var resetBtn = e.target.closest && e.target.closest("[data-reset]");
    if (resetBtn) {
      var input = resetBtn.form && resetBtn.form.elements.namedItem(resetBtn.dataset.reset);
      if (input) {
        input.value = resetBtn.dataset.default;
        recordPendingEdit(input);
        syncReset(input);
        syncDirty(input.form);
        input.focus();
      }
      return;
    }

    if (onMaintenanceClick(e)) return;

    var groupBtn = e.target.closest && e.target.closest("[data-group]");
    if (groupBtn) {
      setArrangement("group", groupBtn.dataset.group);
      return;
    }

    var whatChip = e.target.closest && e.target.closest("[data-filter-what]");
    if (whatChip) {
      var pressed = whatChip.classList.toggle("is-active");
      whatChip.setAttribute("aria-pressed", pressed ? "true" : "false");
      arrangeIncidents();
      return;
    }

    var filterChip = e.target.closest && e.target.closest("[data-filter-bucket]");
    if (filterChip) {
      var bar = filterChip.closest(".filter-chips");
      if (bar) {
        bar.querySelectorAll("[data-filter-bucket]").forEach(function (c) {
          c.classList.toggle("is-active", c === filterChip);
          c.setAttribute("aria-pressed", c === filterChip ? "true" : "false");
        });
      }
      arrangeIncidents();
      return;
    }

    var scOpen = e.target.closest && e.target.closest("[data-shortcuts-open]");
    if (scOpen) {
      toggleShortcuts(true);
      return;
    }

    var scClose = e.target.closest && e.target.closest("[data-shortcuts-close]");
    if (scClose) {
      toggleShortcuts(false);
    }
  });

  var pendingEdits = new Map();

  var recordPendingEdit = function (el) {
    var form = el && el.form;
    if (!form || form.dataset.saving !== "1" || !el.name) return;
    var card = form.closest("[data-maint-card]");
    if (!card || !card.id) return;
    var edits = pendingEdits.get(card.id) || {};
    edits[el.name] = el.type === "checkbox" ? !!el.checked : el.value;
    pendingEdits.set(card.id, edits);
  };

  var applyPendingEdits = function () {
    if (pendingEdits.size === 0) return;
    pendingEdits.forEach(function (edits, cardId) {
      var card = document.getElementById(cardId);
      var form = card && card.querySelector("form[data-dirty-form]");
      if (!form || form.dataset.saving === "1") return;
      Object.keys(edits).forEach(function (name) {
        var el = form.elements.namedItem(name);
        if (!el) return;
        if (el.type === "checkbox") el.checked = !!edits[name];
        else el.value = edits[name];
      });
      pendingEdits.delete(cardId);
      syncForm(form);
    });
  };

  var clearSavingForm = function (form) {
    if (!form || !form.dataset) return;
    delete form.dataset.saving;
    var card = form.closest && form.closest("[data-maint-card]");
    if (card && card.id) pendingEdits.delete(card.id);
  };

  var syncReset = function (input) {
    var b = input.form && input.form.querySelector('[data-reset="' + input.name + '"]');
    if (b) b.hidden = input.value === b.dataset.default;
  };

  var isDirty = function (form) {
    if (!form) return false;
    if (form.dataset.unsaved) return true;
    return Array.prototype.some.call(form.elements, function (el) {
      if (!el.name || el.type === "hidden") return false;
      if (el.type === "checkbox") return el.checked !== el.defaultChecked;
      return el.value !== el.defaultValue;
    });
  };

  var syncDirty = function (form) {
    var bar = form && form.querySelector("[data-save-bar]");
    if (bar) bar.hidden = !isDirty(form) && !form.dataset.needsSave;
    if (!isDirty(activeSettingsForm())) hideGuard();
  };

  var syncForm = function (form) {
    form.querySelectorAll("input[type=number]").forEach(syncReset);
    syncDirty(form);
  };

  var maintRoot = function () { return document.getElementById("maint"); };

  var activeSettingsForm = function () {
    var root = maintRoot();
    if (!root || root.dataset.view !== "settings") return null;
    return root.querySelector('[data-maint-card="' + root.dataset.section + '"] form[data-dirty-form]');
  };

  var guardTarget = null;
  var bypassUnloadGuard = false;

  var hideGuard = function () {
    var guard = document.getElementById("maint-guard");
    if (guard) guard.hidden = true;
    guardTarget = null;
  };

  var showGuard = function (form, target) {
    var guard = document.getElementById("maint-guard");
    if (!guard) return;
    guard.querySelector("[data-guard-name]").textContent = form.dataset.dirtyForm;
    guard.hidden = false;
    guard.scrollIntoView({ block: "nearest" });
    guardTarget = target;
  };

  var parseMaintHash = function (hash) {
    var m = /^#settings(?:-(sweep|stuck|timers))?$/.exec(hash || "");
    if (!m) return { view: "overview", section: maintRoot().dataset.section };
    return { view: "settings", section: m[1] || maintRoot().dataset.section };
  };

  var maintHash = function (to) {
    return to.view === "settings" ? "#settings-" + to.section : "#overview";
  };

  var showMaintenance = function (to) {
    var root = maintRoot();
    root.dataset.view = to.view;
    root.dataset.section = to.section;
    root.querySelectorAll("[data-maint-view], [data-maint-section]").forEach(function (a) {
      var on = a.dataset.maintView ? a.dataset.maintView === to.view : a.dataset.maintSection === to.section;
      if (on) a.setAttribute("aria-current", "true");
      else a.removeAttribute("aria-current");
    });
    hideGuard();
  };

  var goMaintenance = function (to) {
    var root = maintRoot();
    if (to.view === root.dataset.view && (to.view === "overview" || to.section === root.dataset.section)) {
      hideGuard();
      return true;
    }
    var form = activeSettingsForm();
    if (isDirty(form)) {
      showGuard(form, to);
      return false;
    }
    showMaintenance(to);
    return true;
  };

  var discardForm = function (form) {
    if (form.dataset.unsaved) {
      bypassUnloadGuard = true;
      window.location.reload();
      return;
    }
    form.reset();
    syncForm(form);
  };

  var onMaintenanceClick = function (e) {
    if (!maintRoot() || !e.target.closest) return false;
    var link = e.target.closest("[data-maint-view], [data-maint-section]");
    if (link) {
      if (e.metaKey || e.ctrlKey || e.shiftKey) return true;
      e.preventDefault();
      var to = parseMaintHash(link.getAttribute("href"));
      if (goMaintenance(to) && maintHash(to) !== window.location.hash) {
        window.history.pushState(null, "", maintHash(to));
      }
      return true;
    }
    var guardBtn = e.target.closest("[data-guard]");
    if (guardBtn) {
      var next = guardTarget;
      var form = activeSettingsForm();
      if (guardBtn.dataset.guard === "discard" && next) {
        if (next.href) {
          bypassUnloadGuard = true;
          hideGuard();
          window.location.assign(next.href);
          return true;
        }
        window.history.pushState(null, "", maintHash(next));
        discardForm(form);
        showMaintenance(next);
      }
      hideGuard();
      return true;
    }
    var discard = e.target.closest("[data-discard]");
    if (discard) {
      discardForm(discard.form);
      return true;
    }
    var anchor = e.target.closest("a[href]");
    if (
      anchor &&
      !anchor.hasAttribute("download") &&
      (!anchor.target || anchor.target === "_self") &&
      !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey && e.button === 0
    ) {
      var dirty = activeSettingsForm();
      if (isDirty(dirty)) {
        e.preventDefault();
        showGuard(dirty, { href: anchor.href });
        return true;
      }
    }
    return false;
  };

  var submitProxy = function (toggle) {
    var card = toggle.closest("[data-maint-card]");
    var form = toggle.form;
    if (!card || !form) return;
    var hidden = form.elements.namedItem("toggle_value");
    if (hidden) hidden.value = toggle.checked ? "1" : "0";
    card.querySelectorAll("[data-proxy]").forEach(function (p) { p.disabled = true; });
    form.requestSubmit();
  };

  var revertProxies = function (ctx) {
    var form = ctx && ctx.sourceElement;
    if (!form || !form.matches) return;
    if (form.matches("form.proxy-form")) {
      var card = form.closest("[data-maint-card]");
      if (!card) return;
      card.querySelectorAll("[data-proxy]").forEach(function (p) {
        p.checked = p.defaultChecked;
        p.disabled = false;
        var hidden = p.form && p.form.elements.namedItem("toggle_value");
        if (hidden) hidden.value = p.defaultChecked ? "1" : "0";
      });
      return;
    }
    if (form.matches("form[data-dirty-form]")) {
      clearSavingForm(form);
    }
  };

  var arrangement = { group: "flat", sort: "newest" };
  var arrangementKey = "mendarr.incidents";

  var loadArrangement = function () {
    try {
      var saved = JSON.parse(window.localStorage.getItem(arrangementKey) || "{}");
      if (saved.group === "show") arrangement.group = "show";
      if (saved.sort === "action" || saved.sort === "title") arrangement.sort = saved.sort;
    } catch (_) {}
  };

  var setArrangement = function (key, value) {
    arrangement[key] = value;
    try {
      window.localStorage.setItem(arrangementKey, JSON.stringify(arrangement));
    } catch (_) {}
    arrangeIncidents();
  };

  var bucketRank = { needs_action: 0, active: 1, settled: 2 };

  var compareRows = function (a, b) {
    var newest = Number(b.dataset.created) - Number(a.dataset.created);
    if (arrangement.sort === "title") {
      return a.dataset.title.localeCompare(b.dataset.title, undefined, { numeric: true, sensitivity: "base" }) || newest;
    }
    if (arrangement.sort === "action") {
      return bucketRank[a.dataset.bucket] - bucketRank[b.dataset.bucket] || newest;
    }
    return newest;
  };

  var groupHeader = function (name) {
    var tr = document.createElement("tr");
    tr.className = "group-row";
    var td = document.createElement("td");
    td.colSpan = 5;
    td.textContent = name;
    var count = document.createElement("span");
    count.className = "tab-count";
    td.append(count);
    tr.append(td);
    return tr;
  };

  var rowMatchesFilter = function (tr, query, bucket, what) {
    var matchBucket = bucket === "all" || tr.dataset.bucket === bucket;
    var hay = (tr.dataset.search || tr.textContent || "").toLowerCase();
    var matchQuery = !query || hay.indexOf(query) >= 0;
    var matchWhat = !what || tr.dataset.what === what;
    return matchBucket && matchQuery && matchWhat;
  };

  var arrangeIncidents = function () {
    var list = document.getElementById("incidents-list");
    var body = list && list.querySelector("tbody");
    document.querySelectorAll("[data-group]").forEach(function (b) {
      b.setAttribute("aria-pressed", b.dataset.group === arrangement.group ? "true" : "false");
    });
    var sort = document.getElementById("incident-sort");
    if (sort) sort.value = arrangement.sort;
    if (!list) return;

    var input = document.getElementById("incident-filter");
    var query = input ? input.value.trim().toLowerCase() : "";
    var activeChip = document.querySelector("[data-filter-bucket].is-active");
    var whatChip = document.querySelector("[data-filter-what].is-active");
    var bucket = activeChip ? activeChip.dataset.filterBucket : "all";
    var what = whatChip ? whatChip.dataset.filterWhat : "";

    var totalRows = 0;
    var visible = 0;
    if (body) {
      var rows = Array.prototype.slice.call(body.querySelectorAll("tr[data-row-id]")).sort(compareRows);
      totalRows = rows.length;
      rows.forEach(function (tr) {
        var show = rowMatchesFilter(tr, query, bucket, what);
        tr.hidden = !show;
        if (show) visible++;
      });
      if (arrangement.group === "show") {
        var groups = new Map();
        var addRow = function (tr) {
          var key = tr.dataset.showKey || (tr.dataset.show || "").toLowerCase();
          if (!groups.has(key)) groups.set(key, [groupHeader(tr.dataset.show || "")]);
          groups.get(key).push(tr);
        };
        rows.forEach(function (tr) { if (!tr.hidden) addRow(tr); });
        rows.forEach(function (tr) { if (tr.hidden) addRow(tr); });
        rows = Array.from(groups.values()).flat();
      }
      var current = body.children;
      var moved = rows.length !== current.length || rows.some(function (tr, i) { return tr !== current[i]; });
      if (moved) body.replaceChildren.apply(body, rows);
      list.querySelectorAll(".group-row").forEach(function (head) {
        var shown = 0;
        for (var tr = head.nextElementSibling; tr && tr.dataset.rowId; tr = tr.nextElementSibling) {
          if (!tr.hidden) shown++;
        }
        head.hidden = shown === 0;
        head.querySelector(".tab-count").textContent = String(shown);
      });
    }
    var empty = list.querySelector("[data-filter-empty]");
    if (empty) empty.hidden = !(totalRows > 0 && visible === 0);
    var counter = document.getElementById("incidents-visible-count");
    if (counter) counter.textContent = String(visible);
  };

  document.addEventListener("input", function (e) {
    if (!e.target || !e.target.matches) return;
    if (e.target.matches("input[type=number]")) syncReset(e.target);
    if (e.target.form && e.target.form.dataset.dirtyForm) {
      recordPendingEdit(e.target);
      syncDirty(e.target.form);
    }
    if (e.target.id === "incident-filter") arrangeIncidents();
  });

  document.addEventListener("change", function (e) {
    if (!e.target || !e.target.matches) return;
    if (e.target.matches("[data-proxy]")) submitProxy(e.target);
    if (e.target.form && e.target.form.dataset.dirtyForm) {
      recordPendingEdit(e.target);
      syncDirty(e.target.form);
    }
    if (e.target.id === "incident-sort") {
      setArrangement("sort", e.target.value);
      e.target.blur();
    }
  });

  var positionTip = function (info) {
    var at = info.getBoundingClientRect();
    var vw = document.documentElement.clientWidth;
    info.classList.toggle("tip-below", at.top < 110);
    var nearLeft = at.left < 140;
    var nearRight = vw - at.right < 140;
    info.classList.toggle("tip-left", nearLeft && !nearRight);
    info.classList.toggle("tip-right", nearRight);
  };

  ["mouseover", "focusin"].forEach(function (ev) {
    document.addEventListener(ev, function (e) {
      var info = e.target.closest && e.target.closest(".info[data-tip]");
      if (info) positionTip(info);
    });
  });

  document.addEventListener("focusout", function () {
    setTimeout(flushDeferredSwaps, 0);
  });

  var toggleShortcuts = function (force) {
    var dlg = document.getElementById("shortcuts-dialog");
    if (!dlg) return;
    var shouldOpen = typeof force === "boolean" ? force : !dlg.open;
    if (shouldOpen && !dlg.open) {
      dlg.showModal();
    } else if (!shouldOpen && dlg.open) {
      dlg.close();
      flushDeferredSwaps();
    }
  };

  var selectableRows = function () {
    return Array.prototype.slice.call(document.querySelectorAll("tr[data-row-id]")).filter(function (tr) {
      return !tr.hidden;
    });
  };

  var moveSelection = function (delta) {
    var rows = selectableRows();
    if (!rows.length) return;
    var idx = rows.findIndex(function (r) { return r.classList.contains("is-selected"); });
    if (idx >= 0) rows[idx].classList.remove("is-selected");
    var next = idx < 0 ? (delta > 0 ? 0 : rows.length - 1) : Math.max(0, Math.min(rows.length - 1, idx + delta));
    rows[next].classList.add("is-selected");
    rows[next].scrollIntoView({ block: "nearest" });
  };

  document.addEventListener("keydown", function (e) {
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (e.key === "Escape") {
      if (document.querySelector('form[data-armed="1"]')) {
        disarmAll();
        return;
      }
      var dlg = document.getElementById("shortcuts-dialog");
      if (dlg && dlg.open) {
        toggleShortcuts(false);
        return;
      }
      if (isEditable(document.activeElement)) {
        document.activeElement.blur();
      }
      return;
    }
    if (isEditable(document.activeElement)) return;
    if (e.key === "?") {
      e.preventDefault();
      toggleShortcuts();
    } else if (e.key === "/") {
      var f = document.getElementById("incident-filter");
      if (f) {
        e.preventDefault();
        f.focus();
      }
    } else if (e.key === "j") {
      moveSelection(1);
    } else if (e.key === "k") {
      moveSelection(-1);
    } else if (e.key === "Enter") {
      var sel = document.querySelector("tr[data-row-id].is-selected a[href]");
      if (sel) {
        e.preventDefault();
        window.location.assign(sel.href);
      }
    } else if (e.key >= "1" && e.key <= "4") {
      var tabs = document.querySelectorAll(".tabs .tab");
      var target = tabs[Number(e.key) - 1];
      if (target && target.href) {
        var dirtyForm = activeSettingsForm();
        if (isDirty(dirtyForm)) {
          e.preventDefault();
          showGuard(dirtyForm, { href: target.href });
        } else {
          window.location.assign(target.href);
        }
      }
    }
  });

  var isBackgroundSwap = function (e) {
    var ctx = e.detail && e.detail.ctx;
    var src = (ctx && ctx.sourceElement) || e.target;
    if (ctx && ctx.request) {
      var method = (ctx.request.method || "GET").toUpperCase();
      if (method !== "GET") return false;
    }
    if (src && src.hasAttribute) {
      if (src.hasAttribute("hx-sse:connect")) return true;
      var trig = src.getAttribute("hx-trigger") || "";
      if (trig.indexOf("every") >= 0) return true;
    }
    return !ctx || !ctx.request || !ctx.response;
  };

  var deferPayload = function (target, html) {
    if (!html) return false;
    if (html.indexOf("<hx-partial") >= 0) {
      var doc = new DOMParser().parseFromString(html, "text/html");
      var partials = doc.querySelectorAll("hx-partial[hx-target]");
      if (partials.length > 0) {
        partials.forEach(function (part) {
          var sel = part.getAttribute("hx-target") || "";
          if (sel.charAt(0) === "#") {
            deferredSwaps.set(sel.slice(1), part.innerHTML);
          }
        });
        return deferredSwaps.size > 0;
      }
    }
    var targetId = target && target.id;
    if (targetId) {
      deferredSwaps.set(targetId, html);
      return true;
    }
    return false;
  };

  var pendingSnap = null;
  var skipNextScrollRestore = false;

  document.addEventListener("htmx:config:request", function (e) {
    var ctx = e.detail && e.detail.ctx;
    var src = (ctx && ctx.sourceElement) || e.target;
    if (ctx && ctx.request && src && src.dataset && src.dataset.timeout) {
      ctx.request.timeout = src.dataset.timeout;
    }
  });

  document.addEventListener("htmx:before:request", function (e) {
    var src = (e.detail && e.detail.ctx && e.detail.ctx.sourceElement) || e.target;
    var n = noticeEl();
    if (n && src && src.matches && src.matches("form, button")) {
      n.replaceChildren();
    }
    if (src && src.matches && src.matches("form[data-dirty-form]")) {
      src.dataset.saving = "1";
      var card = src.closest("[data-maint-card]");
      if (card && card.id) pendingEdits.set(card.id, {});
    }
  });

  document.addEventListener("htmx:before:swap", function (e) {
    var ctx = e.detail && e.detail.ctx;
    if (ctx && ctx.response) {
      if (ctx.response.status < 400) {
        var n = noticeEl();
        var p = n && n.querySelector("p[data-src]");
        if (p && p.dataset.src === keyOf(ctx)) n.replaceChildren();
      } else {
        e.preventDefault();
        var text = new DOMParser().parseFromString(ctx.text || "", "text/html").body.textContent.trim();
        var rt = restartingText();
        revertProxies(ctx);
        showNotice(text || "Request failed (" + ctx.response.status + ")", ctx, text === rt ? "tone-yellow" : "");
        return;
      }
    }

    if (isBackgroundSwap(e) && isOperatorBusy()) {
      var target = (ctx && ctx.target) || e.target;
      var html = (ctx && ctx.text) || "";
      if (deferPayload(target, html)) {
        e.preventDefault();
        deferredIndicator(deferredSwaps.size);
        return;
      }
    }

    pendingSnap = snapshotUIState();
  });

  document.addEventListener("htmx:after:swap", function () {
    var snap = pendingSnap;
    pendingSnap = null;
    var skip = skipNextScrollRestore;
    skipNextScrollRestore = false;
    restoreUIState(snap, skip);
    if (maintRoot()) {
      applyPendingEdits();
      syncDirty(activeSettingsForm());
    }
  });

  document.addEventListener("htmx:error", function (e) {
    var ctx = e.detail && e.detail.ctx;
    var err = e.detail && e.detail.error;
    revertProxies(ctx);
    var msg = err && err.name === "AbortError"
      ? "Request timed out — the operation may still be running; reload to check."
      : "Request failed: could not reach Mendarr.";
    showNotice(msg, ctx);
  });

  var setStreamState = function (connected, message) {
    var banner = document.getElementById("stream-banner");
    var dot = document.getElementById("stream-status");
    if (banner) {
      banner.hidden = connected;
      if (!connected && message) banner.textContent = message;
    }
    if (dot) {
      dot.className = "status " + (connected ? "status-green" : "status-yellow");
      var circle = document.createElement("span");
      circle.className = "status-dot";
      circle.setAttribute("aria-hidden", "true");
      dot.replaceChildren(circle, document.createTextNode(connected ? "live" : "reconnecting"));
    }
  };

  ["htmx:sse:open", "htmx:sseOpen"].forEach(function (ev) {
    document.addEventListener(ev, function () { setStreamState(true); });
  });
  ["htmx:sse:error", "htmx:sseError", "htmx:sse:close", "htmx:sseClose"].forEach(function (ev) {
    document.addEventListener(ev, function () {
      setStreamState(false, "Live stream disconnected. Retrying in the background.");
    });
  });

  document.addEventListener("DOMContentLoaded", function () {
    var dlg = document.getElementById("shortcuts-dialog");
    if (dlg) {
      dlg.addEventListener("close", flushDeferredSwaps);
      dlg.addEventListener("click", function (e) {
        if (e.target === dlg) toggleShortcuts(false);
      });
    }

    loadArrangement();
    arrangeIncidents();

    if (maintRoot()) {
      showMaintenance(parseMaintHash(window.location.hash));
      document.querySelectorAll("form[data-dirty-form]").forEach(syncForm);
      window.addEventListener("popstate", function () {
        var root = maintRoot();
        var from = { view: root.dataset.view, section: root.dataset.section };
        if (!goMaintenance(parseMaintHash(window.location.hash))) {
          window.history.pushState(null, "", maintHash(from));
        }
      });
      window.addEventListener("beforeunload", function (e) {
        if (!bypassUnloadGuard && isDirty(activeSettingsForm())) {
          e.preventDefault();
          e.returnValue = "";
        }
      });
    }

    var steps = function () { return document.querySelectorAll("#incident-transcript [data-step]"); };
    var ids = function () { return [].map.call(steps(), function (e) { return e.dataset.step; }); };
    var runOf = function () { var t = document.getElementById("incident-transcript"); return t ? t.dataset.run : ""; };
    var seen = ids();
    var run = runOf();
    var nearBottom = true;
    var calm = window.matchMedia("(prefers-reduced-motion: reduce)");
    var track = function () {
      nearBottom = window.innerHeight + window.scrollY >= document.documentElement.scrollHeight - 160;
    };
    window.addEventListener("scroll", track, { passive: true });
    track();

    new MutationObserver(function (muts) {
      var transcriptReplaced = muts.some(function (m) {
        return [].some.call(m.addedNodes, function (n) { return n.id === "incident-transcript"; });
      });
      var listReplaced = muts.some(function (m) {
        return [].some.call(m.addedNodes, function (n) { return n.id === "incidents-list"; });
      });
      if (listReplaced) arrangeIncidents();
      if (!transcriptReplaced) return;
      if (runOf() !== run) seen = [];
      run = runOf();
      var fresh = [].filter.call(steps(), function (e) { return seen.indexOf(e.dataset.step) < 0; });
      if (fresh.length && !calm.matches) {
        fresh.forEach(function (e) { e.classList.add("tl-new"); });
        if (nearBottom) {
          skipNextScrollRestore = true;
          fresh[fresh.length - 1].scrollIntoView({ block: "nearest", behavior: "smooth" });
        }
      }
      seen = ids();
    }).observe(document.body, { childList: true, subtree: true });
  });
})();
