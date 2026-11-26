// Incident modal + auto-refresh that pauses while the modal is open.
(() => {
  // An expired session answers background requests with 401: go to the login
  // page and come back here afterwards.
  const nativeFetch = window.fetch.bind(window);
  window.fetch = async (...args) => {
    const res = await nativeFetch(...args);
    if (res.status === 401) {
      location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
      return new Promise(() => {}); // the page is going away; don't show an error
    }
    return res;
  };

  const dialog = document.getElementById("incident-dialog");
  const body = dialog.querySelector(".dialog-body");
  const refreshMs = Number(document.body.dataset.refresh || 30) * 1000;
  let refreshDue = false;
  let requestSeq = 0;
  // Auto-refresh waits while the user is in the middle of something: the
  // modal or a popup is open, incidents are selected or a tab is dragged.
  const busy = () =>
    dialog.open || groupPop || tzPop || teamPop || afPop || rePop || szPop || tabDrag || selectedRows().length > 0;
  const reloadIfDue = () => refreshDue && !busy() && location.reload();

  const escapeHTML = (s) =>
    s.replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);

  async function openIncident(id) {
    const seq = ++requestSeq;
    body.innerHTML = '<p class="dialog-loading">Loading incident…</p>';
    if (!dialog.open) dialog.showModal();
    history.replaceState(null, "", "#incident=" + id);
    try {
      const res = await fetch("/incidents/" + encodeURIComponent(id), { headers: { Accept: "text/html" } });
      const html = await res.text();
      if (seq === requestSeq) body.innerHTML = html;
    } catch (err) {
      if (seq === requestSeq) {
        body.innerHTML =
          '<div class="dialog-error"><h2>Could not load incident</h2><p>' + escapeHTML(String(err)) + "</p></div>";
      }
    }
  }

  // Where the current mouse press began. Selecting text in a field and
  // letting go outside it makes the browser send the click to an element
  // outside: such a click must not close a popup or open an incident.
  let pressTarget = null;
  document.addEventListener("pointerdown", (e) => (pressTarget = e.target), true);
  document.addEventListener("keydown", () => (pressTarget = null), true);
  // The click both began and ended outside el.
  const outside = (e, el) => !el.contains(e.target) && !(pressTarget && el.contains(pressTarget));

  // The whole table row opens the incident modal. Links, buttons and forms
  // inside the row keep their own behaviour; selecting text doesn't open it.
  const controls = "a, button, form, input, select, textarea, label";
  const rowFrom = (e) => {
    const tr = e.target.closest("tr[data-incident]");
    if (!tr || e.target.closest(controls)) return null;
    if (pressTarget && (!tr.contains(pressTarget) || pressTarget.closest(controls))) return null;
    return tr;
  };
  const openInPagerDuty = (tr) => {
    if (tr.dataset.url) window.open(tr.dataset.url, "_blank", "noopener");
  };

  document.addEventListener("click", (e) => {
    const tr = rowFrom(e);
    if (!tr || e.button !== 0) return;
    if (window.getSelection && String(window.getSelection()).trim() !== "") return;
    if (e.metaKey || e.ctrlKey) return openInPagerDuty(tr);
    openIncident(tr.dataset.incident);
  });

  // Middle click opens the incident in PagerDuty in a new tab.
  document.addEventListener("auxclick", (e) => {
    const tr = rowFrom(e);
    if (tr && e.button === 1) openInPagerDuty(tr);
  });

  document.addEventListener("keydown", (e) => {
    const tr = e.target.closest && e.target.closest("tr[data-incident]");
    if (!tr || e.target !== tr || (e.key !== "Enter" && e.key !== " ")) return;
    e.preventDefault();
    openIncident(tr.dataset.incident);
  });

  // Acknowledge without reloading the page: the button turns into "Acked".
  const toast = document.getElementById("toast");
  let toastTimer;
  function showToast(text, isError) {
    toast.textContent = text;
    toast.classList.toggle("error", !!isError);
    toast.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => (toast.hidden = true), isError ? 8000 : 3000);
  }

  // "g-…!high" counts a group tab's high incidents (acknowledged or not): its
  // counter is red while there are any.
  function bumpCount(key, delta) {
    const [tab, high] = key.split("!");
    const el = document.querySelector(".tab-" + tab + " .count");
    if (!el) return;
    if (high) {
      const n = Math.max(0, (parseInt(el.dataset.high, 10) || 0) + delta);
      el.dataset.high = n;
      el.classList.toggle("has-high", n > 0);
    } else {
      const n = Math.max(0, (parseInt(el.textContent, 10) || 0) + delta);
      el.textContent = n;
      // An empty group tab leaves the bar, the open one stays (as on the server).
      const tg = el.closest(".tab-group");
      if (tg && !tg.classList.contains("active")) tg.hidden = n === 0;
    }
  }

  const openHigh = (tr) => tr.dataset.urgency === "high" && tr.dataset.status !== "acknowledged";

  // Tabs that count this row (same rules as the server): High and Low only
  // hold incidents nobody has acknowledged yet; High also lists grouped ones,
  // Low counts them (but lists them only in their group's tab).
  function rowTabs(tr) {
    const g = tr.dataset.group;
    if (g) {
      const keys = [g];
      if (tr.dataset.urgency === "high") keys.push(g + "!high");
      if (openHigh(tr)) keys.push("high");
      if (tr.dataset.urgency === "low" && tr.dataset.status !== "acknowledged") keys.push("low");
      return keys;
    }
    const keys = ["all"];
    if (tr.dataset.status === "acknowledged") keys.push("acknowledged");
    else if (tr.dataset.urgency === "high" || tr.dataset.urgency === "low") keys.push(tr.dataset.urgency);
    return keys;
  }

  // The row shows the incident's new status without a page reload: the
  // Acknowledge button becomes "Acked", or back (PagerDuty triggers a
  // reassigned incident again). The incident moves between High/Low and
  // Acknowledged: counters follow, and if the open tab no longer lists it,
  // the row fades out.
  function setRowStatus(tr, status) {
    if (!tr || !status || tr.dataset.status === status) return;
    const before = rowTabs(tr);
    const form = tr.querySelector("form.ack-form");
    const acked = tr.querySelector(".row-actions .acked");
    if (status === "acknowledged" && form) {
      const span = document.createElement("span");
      span.className = "acked";
      span.innerHTML = form.querySelector("svg").outerHTML + "Acked";
      form.replaceWith(span);
    } else if (status !== "acknowledged" && acked) {
      const f = document.createElement("form");
      f.method = "post";
      f.action = "/incidents/" + encodeURIComponent(tr.dataset.incident) + "/acknowledge";
      f.className = "ack-form";
      f.innerHTML = '<input type="hidden" name="back"><button type="submit" class="act act-ack">' +
        acked.querySelector("svg").outerHTML + '<span class="act-label">Acknowledge</span></button>';
      f.elements.back.value = location.pathname + location.search;
      acked.replaceWith(f);
    }
    const snooze = tr.querySelector(".snooze-btn");
    if (snooze) snooze.hidden = status !== "acknowledged"; // PagerDuty snoozes acknowledged only
    tr.dataset.status = status;
    const after = rowTabs(tr);
    before.filter((k) => !after.includes(k)).forEach((k) => bumpCount(k, -1));
    after.filter((k) => !before.includes(k)).forEach((k) => bumpCount(k, 1));
    if (!after.includes(document.body.dataset.tab)) leaveView(tr);
    else refreshGroupRow(tr.dataset.parent);
  }
  const markAcked = (tr) => setRowStatus(tr, "acknowledged");

  // The "Assigned to" cell shows new assignees.
  function setAssignees(tr, people) {
    tr.dataset.assignees = people.map((p) => p.id).join(" ");
    const td = tr.querySelector("td.assignees");
    td.textContent = "";
    for (const p of people) {
      const s = document.createElement("span");
      s.textContent = p.name;
      td.append(s);
    }
    if (!people.length) {
      const s = document.createElement("span");
      s.className = "muted";
      s.textContent = "Unassigned";
      td.append(s);
    }
  }

  // Rows mode: a group row's count and button numbers follow its members; it
  // disappears with its last member.
  function refreshGroupRow(id) {
    if (!id) return;
    const gr = document.querySelector('tr.group-row[data-group-row="' + id + '"]');
    if (!gr) return;
    const kids = [...document.querySelectorAll('tr.row[data-parent="' + id + '"]:not(.leaving)')];
    if (!kids.length) {
      gr.remove();
      return;
    }
    const ackN = kids.filter((k) => k.dataset.status !== "acknowledged").length;
    const count = gr.querySelector(".group-count");
    count.textContent = kids.length + (kids.length === 1 ? " incident" : " incidents");
    count.classList.toggle("has-high", kids.some((k) => k.dataset.urgency === "high"));
    const [ackBtn, resolveBtn] = gr.querySelectorAll(".group-act");
    if (ackBtn && !ackBtn.classList.contains("busy")) {
      ackBtn.querySelector(".bulk-n").textContent = ackN;
      ackBtn.disabled = ackN === 0;
    }
    if (resolveBtn && !resolveBtn.classList.contains("busy")) resolveBtn.querySelector(".bulk-n").textContent = kids.length;
    const szBtn = gr.querySelector(".group-snooze");
    if (szBtn) {
      szBtn.querySelector(".bulk-n").textContent = kids.length - ackN;
      szBtn.hidden = kids.length === ackN; // nothing acknowledged: no Snooze, as on a row
    }
    const reBtn = gr.querySelector(".group-reassign .bulk-n");
    if (reBtn) reBtn.textContent = kids.length;
    // The single assignee or "N people", as the server writes it.
    const names = new Set(kids.flatMap((k) => [...k.querySelectorAll("td.assignees span:not(.muted)")].map((s) => s.textContent)));
    const cell = gr.querySelector("td.assignees");
    const s = document.createElement("span");
    if (!names.size) s.className = "muted";
    s.textContent = !names.size ? "Unassigned" : names.size === 1 ? [...names][0] : names.size + " people";
    cell.replaceChildren(s);
  }

  // A resolved incident leaves the board (it shows open incidents only): the
  // row fades out in place and the tab counters go down.
  function removeResolved(tr) {
    if (!tr || tr.classList.contains("leaving")) return;
    rowTabs(tr).forEach((k) => bumpCount(k, -1));
    leaveView(tr);
  }

  // The row fades out of the current tab (counters are the caller's job).
  function leaveView(tr) {
    if (!tr || tr.classList.contains("leaving")) return;
    const tbody = tr.parentElement;
    tr.classList.add("leaving");
    setTimeout(() => {
      tr.remove();
      refreshGroupRow(tr.dataset.parent);
      updateSelection();
      if (!tbody.querySelector("tr.row")) {
        const empty = document.createElement("p");
        empty.className = "empty";
        empty.textContent = "No open incidents here.";
        document.querySelector(".bulk-bar")?.remove();
        document.body.classList.remove("has-selection");
        tbody.closest("table").replaceWith(empty);
      }
    }, 200);
  }

  async function postJSON(url, body) {
    const res = await fetch(url, { method: "POST", headers: { Accept: "application/json" }, body });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || "HTTP " + res.status);
    return data;
  }

  // Row buttons: Acknowledge and Resolve one incident.
  document.addEventListener("submit", async (e) => {
    const form = e.target.closest("form.ack-form, form.resolve-form");
    if (!form) return;
    e.preventDefault();
    const resolving = form.classList.contains("resolve-form");
    const btn = form.querySelector("button");
    const label = btn.querySelector(".act-label");
    if (btn.disabled) return;
    btn.disabled = true;
    label.textContent = resolving ? "Resolving…" : "Acknowledging…";
    try {
      await postJSON(form.action, new URLSearchParams(new FormData(form)));
      const tr = form.closest("tr.row");
      if (resolving) removeResolved(tr);
      else markAcked(tr);
      updateSelection();
    } catch (err) {
      btn.disabled = false;
      label.textContent = resolving ? "Resolve" : "Acknowledge";
      showToast(err.message || String(err), true);
    }
  });

  // Acknowledge / Resolve from the incident modal. Errors are shown inside the
  // modal (the toast would be hidden behind it).
  body.addEventListener("click", async (e) => {
    const btn = e.target.closest("button.modal-act");
    if (!btn || btn.disabled) return;
    const resolving = btn.dataset.action === "resolve";
    const id = btn.dataset.id;
    const label = btn.querySelector(".act-label");
    const errBox = body.querySelector(".inc-act-error");
    const tr = document.querySelector('tr.row[data-incident="' + CSS.escape(id) + '"]');
    btn.disabled = true;
    label.textContent = resolving ? "Resolving…" : "Acknowledging…";
    if (errBox) errBox.hidden = true;
    try {
      await postJSON("/incidents/" + encodeURIComponent(id) + "/" + btn.dataset.action, new URLSearchParams());
      if (resolving) {
        const num = body.querySelector(".inc-head .num")?.textContent || "Incident";
        dialog.close();
        removeResolved(tr);
        showToast(num + " resolved");
      } else {
        markAcked(tr);
        const status = body.querySelector(".inc-head .status");
        if (status) {
          status.className = "status status-acknowledged";
          status.textContent = "acknowledged";
        }
        const acked = document.createElement("span");
        acked.className = "acked";
        acked.innerHTML = btn.querySelector("svg").outerHTML + "Acked";
        btn.replaceWith(acked);
        const snooze = body.querySelector(".modal-snooze");
        if (snooze) snooze.hidden = false;
      }
      updateSelection();
    } catch (err) {
      btn.disabled = false;
      label.textContent = resolving ? "Resolve" : "Acknowledge";
      if (errBox) {
        errBox.textContent = err.message || String(err);
        errBox.hidden = false;
      } else {
        showToast(err.message || String(err), true);
      }
    }
  });

  // Multi-select: checkboxes in the first column and a bar floating at the
  // bottom of the screen that acknowledges or resolves all selected incidents.
  const bulkBar = document.querySelector(".bulk-bar");
  const selectAll = document.querySelector("input.select-all");
  const rowBoxes = () => [...document.querySelectorAll("tr.row:not(.leaving) input.row-select")];
  const selectedRows = () => rowBoxes().filter((cb) => cb.checked).map((cb) => cb.closest("tr.row"));

  function updateSelection() {
    if (!bulkBar) return;
    const boxes = rowBoxes();
    const rows = selectedRows();
    boxes.forEach((cb) => cb.closest("tr.row").classList.toggle("selected", cb.checked));
    document.querySelectorAll("tr.group-row").forEach((gr) => {
      const kids = [...document.querySelectorAll('tr.row[data-parent="' + gr.dataset.groupRow + '"]:not(.leaving) input.row-select')];
      const on = kids.filter((cb) => cb.checked).length;
      const box = gr.querySelector("input.group-select");
      if (box) {
        box.checked = on > 0 && on === kids.length;
        box.indeterminate = on > 0 && on < kids.length;
      }
      gr.classList.toggle("selected", on > 0 && on === kids.length);
    });
    if (selectAll) {
      selectAll.checked = rows.length > 0 && rows.length === boxes.length;
      selectAll.indeterminate = rows.length > 0 && rows.length < boxes.length;
    }
    bulkBar.hidden = rows.length === 0;
    document.body.classList.toggle("has-selection", rows.length > 0);
    bulkBar.querySelector(".bulk-count").textContent = rows.length + " selected";
    const ackable = rows.filter((tr) => tr.dataset.status !== "acknowledged").length;
    const [ackBtn, resolveBtn] = bulkBar.querySelectorAll(".bulk-act");
    if (!ackBtn.classList.contains("busy")) {
      ackBtn.querySelector(".bulk-n").textContent = ackable;
      ackBtn.disabled = ackable === 0;
      resolveBtn.querySelector(".bulk-n").textContent = rows.length;
    }
    const snoozable = rows.length - ackable;
    const szBtn = bulkBar.querySelector(".bulk-snooze");
    szBtn.querySelector(".bulk-n").textContent = snoozable;
    szBtn.hidden = snoozable === 0; // nothing acknowledged selected: no Snooze, as on a row
    const reN = bulkBar.querySelector(".bulk-reassign .bulk-n");
    if (reN) reN.textContent = rows.length;
    reloadIfDue();
  }

  document.addEventListener("change", (e) => {
    if (e.target.matches("input.select-all")) {
      rowBoxes().forEach((cb) => (cb.checked = e.target.checked));
    }
    if (e.target.matches("input.group-select")) {
      const id = e.target.closest("tr.group-row").dataset.groupRow;
      document.querySelectorAll('tr.row[data-parent="' + id + '"] input.row-select').forEach((cb) => (cb.checked = e.target.checked));
    }
    if (e.target.matches("input.select-all, input.row-select, input.group-select")) updateSelection();
  });

  bulkBar?.querySelector(".bulk-clear").addEventListener("click", () => {
    rowBoxes().forEach((cb) => (cb.checked = false));
    updateSelection();
  });

  // runBulk acknowledges or resolves rows through /incidents/bulk; buttons are
  // disabled while it runs and btn shows the progress.
  async function runBulk(action, rows, btn, buttons) {
    if (action === "acknowledge") rows = rows.filter((tr) => tr.dataset.status !== "acknowledged");
    if (rows.length === 0) return;
    const label = btn.querySelector(".act-label");
    const idle = label.textContent;
    buttons.forEach((b) => {
      b.disabled = true;
      b.classList.add("busy");
    });
    label.textContent = action === "resolve" ? "Resolving…" : "Acknowledging…";
    const parents = new Set(rows.map((tr) => tr.dataset.parent).filter(Boolean));
    try {
      const body = new URLSearchParams({ action });
      rows.forEach((tr) => body.append("id", tr.dataset.incident));
      const data = await postJSON("/incidents/bulk", body);
      const byId = new Map(rows.map((tr) => [tr.dataset.incident, tr]));
      const failed = [];
      let alreadyResolved = 0;
      for (const r of data.results || []) {
        const tr = byId.get(r.id);
        if (r.error) {
          failed.push(r);
          continue;
        }
        const cb = tr.querySelector("input.row-select");
        if (cb) cb.checked = false;
        if (r.status === "resolved") removeResolved(tr);
        else markAcked(tr);
        if (r.note === "already resolved") alreadyResolved++;
      }
      if (failed.length) {
        showToast("Couldn't " + action + " " + failed.length + " of " + rows.length + ": " + failed[0].error, true);
      } else if (alreadyResolved) {
        showToast(alreadyResolved + " already resolved in PagerDuty", false);
      }
    } catch (err) {
      showToast(err.message || String(err), true);
    } finally {
      label.textContent = idle;
      buttons.forEach((b) => {
        b.classList.remove("busy");
        b.disabled = false;
      });
      parents.forEach(refreshGroupRow);
      updateSelection();
    }
  }

  bulkBar?.querySelectorAll(".bulk-act").forEach((btn) =>
    btn.addEventListener("click", () => runBulk(btn.dataset.action, selectedRows(), btn, bulkBar.querySelectorAll(".bulk-act")))
  );

  // Rows mode: a group row expands/collapses its incidents; which groups are
  // open is remembered in this browser so auto-refresh keeps them open.
  const openKey = "pdboard.openGroups";
  const loadOpen = () => {
    try {
      return new Set(JSON.parse(localStorage.getItem(openKey) || "[]"));
    } catch {
      return new Set();
    }
  };
  const openGroups = loadOpen();
  function setGroupOpen(gr, open) {
    gr.classList.toggle("open", open);
    gr.setAttribute("aria-expanded", String(open));
    document.querySelectorAll('tr.row[data-parent="' + gr.dataset.groupRow + '"]').forEach((tr) => (tr.hidden = !open));
  }
  function toggleGroup(gr) {
    const open = !gr.classList.contains("open");
    setGroupOpen(gr, open);
    if (open) openGroups.add(gr.dataset.groupRow);
    else openGroups.delete(gr.dataset.groupRow);
    try {
      localStorage.setItem(openKey, JSON.stringify([...openGroups]));
    } catch {}
  }
  document.querySelectorAll("tr.group-row").forEach((gr) => setGroupOpen(gr, openGroups.has(gr.dataset.groupRow)));

  document.addEventListener("click", (e) => {
    const gr = e.target.closest("tr.group-row");
    if (!gr) return;
    const act = e.target.closest("button.group-act");
    if (act) {
      const kids = [...document.querySelectorAll('tr.row[data-parent="' + gr.dataset.groupRow + '"]:not(.leaving)')];
      runBulk(act.dataset.action, kids, act, gr.querySelectorAll(".group-act"));
      return;
    }
    if (e.target.closest("a, button, form, input, select, textarea, label")) return;
    if (window.getSelection && String(window.getSelection()).trim() !== "") return;
    toggleGroup(gr);
  });

  document.addEventListener("keydown", (e) => {
    const gr = e.target.closest && e.target.closest("tr.group-row");
    if (!gr || e.target !== gr || (e.key !== "Enter" && e.key !== " ")) return;
    e.preventDefault();
    toggleGroup(gr);
  });

  // Manual refresh: ask the server to fetch from PagerDuty now, then reload.
  const refreshForm = document.querySelector("form.refresh-form");
  if (refreshForm) {
    refreshForm.addEventListener("submit", async (e) => {
      e.preventDefault();
      const btn = refreshForm.querySelector("button");
      if (btn.disabled) return;
      btn.disabled = true;
      btn.classList.add("refreshing");
      btn.querySelector(".act-label").textContent = "Refreshing…";
      try {
        await fetch(refreshForm.action, {
          method: "POST",
          headers: { Accept: "application/json" },
          body: new URLSearchParams(new FormData(refreshForm)),
        });
        // A PagerDuty error is shown by the page's own banner after reload.
        location.reload();
      } catch (err) {
        btn.disabled = false;
        btn.classList.remove("refreshing");
        btn.querySelector(".act-label").textContent = "Refresh";
        showToast("Couldn't refresh: " + (err.message || String(err)), true);
      }
    });
  }

  // Group popup: a small form with the title pattern and group name; the count
  // of matching incidents updates as the pattern is edited. The Group button in
  // a row opens it to create a group, the ✎ on a group tab to edit that group.
  const groupTpl = document.getElementById("group-pop-tpl");
  let groupPop = null;
  let groupPopOwner = null; // the button that opened it
  let previewTimer;

  function closeGroupPop() {
    if (!groupPop) return;
    groupPop.remove();
    groupPop = null;
    groupPopOwner = null;
    reloadIfDue();
  }

  async function previewGroup(form) {
    const out = form.querySelector(".pop-count");
    const pattern = form.elements["pattern"].value;
    let url = "/groups/preview?pattern=" + encodeURIComponent(pattern);
    if (form.dataset.group) url += "&group=" + encodeURIComponent(form.dataset.group);
    try {
      const res = await fetch(url, { headers: { Accept: "application/json" } });
      const data = await res.json();
      if (form !== groupPop || form.elements["pattern"].value !== pattern) return; // stale
      out.classList.toggle("error", !!data.error);
      out.textContent = data.error
        ? data.error.charAt(0).toUpperCase() + data.error.slice(1)
        : "Matches " + data.count + " open incident" + (data.count === 1 ? "" : "s");
    } catch {
      out.textContent = "";
    }
  }

  function openGroupPop(owner, place, opts) {
    const again = groupPopOwner === owner;
    closeGroupPop();
    if (again) return; // second click on the same button closes the popup
    groupPop = groupTpl.content.firstElementChild.cloneNode(true);
    groupPopOwner = owner;
    groupPop.elements["pattern"].value = owner.dataset.pattern;
    groupPop.elements["name"].value = owner.dataset.name;
    if (opts.groupID) {
      groupPop.action = "/groups/" + opts.groupID;
      groupPop.dataset.group = opts.groupID;
      groupPop.querySelector("button[type=submit]").textContent = "Save";
    }
    place(groupPop);
    const input = groupPop.elements["pattern"];
    input.focus();
    input.setSelectionRange(input.value.length, input.value.length);
    const form = groupPop;
    input.addEventListener("input", () => {
      clearTimeout(previewTimer);
      previewTimer = setTimeout(() => previewGroup(form), 200);
    });
    previewGroup(form);
  }

  document.addEventListener("click", (e) => {
    const createBtn = e.target.closest("button.group-btn");
    if (createBtn) {
      openGroupPop(createBtn, (pop) => createBtn.closest(".row-actions").after(pop), {});
      return;
    }
    const editBtn = e.target.closest("button.group-edit");
    if (editBtn) {
      const inRow = editBtn.closest("tr.group-row");
      const place = inRow ? (pop) => editBtn.closest(".row-actions").after(pop) : (pop) => document.querySelector(".group-mode").after(pop);
      openGroupPop(editBtn, place, { groupID: editBtn.dataset.id });
      return;
    }
    if (groupPop && outside(e, groupPop)) closeGroupPop();
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && groupPop) closeGroupPop();
  });

  document.addEventListener("submit", async (e) => {
    const form = e.target.closest("form.group-pop");
    if (!form) return;
    e.preventDefault();
    const btn = form.querySelector("button[type=submit]");
    if (btn.disabled) return;
    btn.disabled = true;
    try {
      const res = await fetch(form.action, {
        method: "POST",
        headers: { Accept: "application/json" },
        body: new URLSearchParams(new FormData(form)),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(data.error || "HTTP " + res.status);
      location.href = data.url; // open the (new or edited) group's tab
    } catch (err) {
      btn.disabled = false;
      showToast(err.message || String(err), true);
    }
  });

  // Reassign: a picker next to the Reassign button gives its incidents (one
  // row, the selected rows, a group's rows or the incident in the modal) to
  // the ticked people or to an escalation policy. Who is offered is loaded
  // once per page; the search also asks PagerDuty for people outside the
  // selected teams.
  const reTpl = document.getElementById("reassign-pop-tpl");
  let rePop = null;
  let reOwner = null; // the button that opened it
  let reBelow = null; // opens under the button (else above), chosen on open
  let reOptions = null;
  const rowOf = (id) => document.querySelector('tr.row[data-incident="' + CSS.escape(id) + '"]');
  const assigneesOf = (el) => (el?.dataset.assignees || "").split(" ").filter(Boolean);

  async function getJSON(url) {
    const res = await fetch(url, { headers: { Accept: "application/json" } });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || "HTTP " + res.status);
    return data;
  }

  function loadReassignOptions() {
    if (!reOptions) {
      reOptions = getJSON("/reassign/options");
      reOptions.catch(() => (reOptions = null)); // try again on the next open
    }
    return reOptions;
  }

  // The rows a Reassign or Snooze button acts on (none for the modal's).
  function targetRows(btn, bulkClass) {
    if (btn.classList.contains(bulkClass)) return selectedRows();
    const gr = btn.closest("tr.group-row");
    if (gr) return [...document.querySelectorAll('tr.row[data-parent="' + gr.dataset.groupRow + '"]:not(.leaving)')];
    return btn.dataset.id ? [] : [btn.closest("tr.row")];
  }

  // The incidents a Reassign button acts on.
  function reassignTargets(btn) {
    if (btn.dataset.id) return [btn.dataset.id];
    return targetRows(btn, "bulk-reassign").map((tr) => tr.dataset.incident);
  }

  function closeReassign() {
    if (!rePop) return;
    rePop.remove();
    rePop = null;
    reOwner.classList.remove("open");
    reOwner.setAttribute("aria-expanded", "false");
    reOwner = null;
    reloadIfDue();
  }

  // Under the button, or above it when there's more room there (the bar at
  // the bottom of the screen); the list shrinks to fit the window. Above,
  // it grows upwards, so loading and searching don't move it off the button.
  const reListMax = 320; // .team-list max-height
  const reChrome = 140; // the picker without its list
  function placeReassign() {
    const r = reOwner.getBoundingClientRect();
    const below = innerHeight - r.bottom;
    if (reBelow === null) reBelow = below >= reListMax + reChrome || below >= r.top;
    const room = (reBelow ? below : r.top) - 14;
    rePop.querySelector(".re-list").style.maxHeight = Math.max(120, Math.min(reListMax, room - reChrome)) + "px";
    placePop(rePop, reOwner, reBelow);
  }

  // A fixed popup under its button (below) or above it, growing upwards.
  function placePop(pop, owner, below) {
    const r = owner.getBoundingClientRect();
    pop.style.top = below ? r.bottom + 6 + "px" : "auto";
    pop.style.bottom = below ? "auto" : innerHeight - r.top + 6 + "px";
    pop.style.left = Math.max(8, Math.min(r.left, innerWidth - pop.offsetWidth - 8)) + "px";
  }

  function openReassign(btn) {
    const again = reOwner === btn;
    closeReassign();
    if (again) return; // second click on the same button closes it
    const ids = reassignTargets(btn);
    if (!ids.length) return;
    // People already assigned to every one of the incidents.
    const sets = ids.map((id) => assigneesOf(btn.dataset.id === id ? btn : rowOf(id)));
    const assigned = sets.reduce((a, s) => a.filter((x) => s.includes(x)));
    const pop = reTpl.content.firstElementChild.cloneNode(true);
    rePop = pop;
    reOwner = btn;
    reBelow = null;
    // The modal sits above the page: its picker has to live in it.
    (btn.closest("dialog") || document.body).append(pop);
    btn.classList.add("open");
    btn.setAttribute("aria-expanded", "true");

    const list = pop.querySelector(".re-list");
    const input = pop.querySelector(".re-input");
    const go = pop.querySelector(".re-go");
    const errBox = pop.querySelector(".re-error");
    const st = { mode: "people", people: new Map(), policy: null, data: null, loadErr: "", found: [], searching: false };

    const note = (text) => {
      const p = document.createElement("p");
      p.className = "muted re-note";
      p.textContent = text;
      list.append(p);
    };
    const item = (o, policy) => {
      const l = document.createElement("label");
      l.className = "team-opt team-item";
      const box = document.createElement("input");
      box.type = policy ? "radio" : "checkbox";
      box.name = "re-pick";
      box.value = o.id;
      box.checked = policy ? st.policy?.id === o.id : st.people.has(o.id);
      box.addEventListener("change", () => {
        if (policy) st.policy = o;
        else if (box.checked) st.people.set(o.id, o.name);
        else st.people.delete(o.id);
        updateGo();
      });
      const name = document.createElement("span");
      name.className = "team-name";
      name.textContent = o.name;
      l.append(box, name);
      for (const t of [o.tag, !policy && assigned.includes(o.id) ? "assigned" : ""]) {
        if (!t) continue;
        const tag = document.createElement("span");
        tag.className = "tag";
        tag.textContent = t;
        l.append(tag);
      }
      list.append(l);
    };

    function render() {
      list.textContent = "";
      const q = input.value.trim().toLowerCase();
      const hit = (o) => !q || o.name.toLowerCase().includes(q);
      const d = st.data;
      if (!d) return note(st.loadErr || "Loading…");
      if (st.mode === "policy") {
        if (d.policies_error) note(d.policies_error);
        const ps = d.policies.filter(hit);
        ps.forEach((o) => item(o, true));
        if (!ps.length && !d.policies_error) note(q ? "No matching escalation policy" : "No escalation policies");
        return;
      }
      if (d.people_error) note(d.people_error);
      const listed = new Set();
      const group = (label, items) => {
        items = items.filter((o) => {
          if (listed.has(o.id)) return false; // each person once
          listed.add(o.id);
          return true;
        });
        if (!items.length) return;
        const h = document.createElement("div");
        h.className = "re-lbl";
        h.textContent = label;
        list.append(h);
        items.forEach((o) => item(o, false));
      };
      group("On call now", d.oncall.filter(hit));
      group(d.people_label, d.people.filter(hit));
      // People ticked from an earlier search stay in view, then this search.
      const base = new Set([...d.oncall, ...d.people].map((o) => o.id));
      const extra = [...st.people].filter(([id]) => !base.has(id)).map(([id, name]) => ({ id, name }));
      group("Other people", [...extra, ...st.found.filter(hit)]);
      if (!listed.size) note(st.searching ? "Searching…" : q ? "No matching people" : "No people");
    }

    function updateGo() {
      const n = st.people.size;
      let label = "";
      if (st.mode === "policy") label = st.policy ? st.policy.name : "";
      else label = n === 1 ? [...st.people.values()][0] : n > 1 ? n + " people" : "";
      go.textContent = label ? "Reassign to " + label : "Reassign";
      go.dataset.to = label;
      go.disabled = !label;
    }

    pop.querySelector(".re-mode").addEventListener("click", (e) => {
      const b = e.target.closest("button[data-mode]");
      if (!b || b.dataset.mode === st.mode) return;
      st.mode = b.dataset.mode;
      for (const x of pop.querySelectorAll(".re-mode button")) {
        x.classList.toggle("on", x === b);
        x.setAttribute("aria-pressed", String(x === b));
      }
      input.placeholder = st.mode === "policy" ? "Search policies" : "Search people";
      render();
      updateGo();
      input.focus();
    });

    let searchTimer;
    let searchSeq = 0;
    input.addEventListener("input", () => {
      clearTimeout(searchTimer);
      const q = input.value.trim();
      const seq = ++searchSeq;
      st.searching = st.mode === "people" && q.length >= 2;
      if (q.length < 2) st.found = [];
      render();
      if (!st.searching) return;
      searchTimer = setTimeout(async () => {
        let found = [];
        try {
          found = (await getJSON("/reassign/search?query=" + encodeURIComponent(q))).people || [];
        } catch {}
        if (seq !== searchSeq || pop !== rePop) return; // stale
        st.found = found;
        st.searching = false;
        render();
      }, 250);
    });

    go.addEventListener("click", async () => {
      const body = new URLSearchParams();
      ids.forEach((id) => body.append("id", id));
      if (st.mode === "policy") body.set("policy", st.policy.id);
      else st.people.forEach((_, id) => body.append("user", id));
      const idle = go.textContent;
      const to = go.dataset.to;
      go.disabled = true;
      go.textContent = "Reassigning…";
      errBox.hidden = true;
      let data;
      try {
        data = await postJSON("/incidents/reassign", body);
      } catch (err) {
        if (pop === rePop) {
          go.disabled = false;
          go.textContent = idle;
          errBox.textContent = err.message || String(err);
          errBox.hidden = false;
        } else showToast(err.message || String(err), true);
        return;
      }
      if (pop === rePop) closeReassign();
      // Like the bulk Acknowledge/Resolve, the bar and group rows unselect what they did.
      const unselect = btn.classList.contains("bulk-reassign") || !!btn.closest("tr.group-row");
      applyReassign(data.results || [], to, btn.dataset.id, unselect);
    });

    render();
    updateGo();
    placeReassign();
    input.focus();
    loadReassignOptions().then(
      (data) => {
        st.data = data;
        if (pop === rePop) render();
      },
      (err) => {
        st.loadErr = "Couldn't load people: " + (err.message || String(err));
        if (pop === rePop) render();
      }
    );
  }

  // Rows follow the results without a reload: new assignees and status;
  // rows the "Assigned to" filter no longer shows leave the table. The
  // modal shows the incident again with its new assignment.
  function applyReassign(results, to, modalID, unselect) {
    const failed = [];
    const parents = new Set();
    let done = 0;
    let resolved = 0;
    for (const r of results) {
      if (r.error) {
        failed.push(r);
        continue;
      }
      const tr = rowOf(r.id);
      if (tr) {
        if (tr.dataset.parent) parents.add(tr.dataset.parent);
        const cb = tr.querySelector("input.row-select");
        if (cb && unselect) cb.checked = false;
      }
      if (r.note === "already resolved") {
        resolved++;
        removeResolved(tr);
        continue;
      }
      done++;
      if (!tr) continue;
      if (r.hidden) {
        removeResolved(tr); // same as resolved: it leaves this view
        continue;
      }
      setAssignees(tr, r.assignees || []);
      setRowStatus(tr, r.status);
    }
    parents.forEach(refreshGroupRow);
    updateSelection();
    const msg = failed.length
      ? "Couldn't reassign " + failed.length + " of " + results.length + ": " + failed[0].error
      : done
        ? (done === 1 ? "Reassigned" : "Reassigned " + done + " incidents") + " to " + to + (resolved ? " · " + resolved + " already resolved" : "")
        : resolved + " already resolved in PagerDuty";
    if (modalID && dialog.open) {
      if (failed.length) {
        const errBox = body.querySelector(".inc-act-error");
        if (errBox) {
          errBox.textContent = msg;
          errBox.hidden = false;
        }
        return;
      }
      openIncident(modalID);
    }
    showToast(msg, failed.length > 0);
  }

  document.addEventListener("click", (e) => {
    const btn = e.target.closest("button.reassign-btn");
    if (btn) return openReassign(btn);
    if (rePop && outside(e, rePop)) closeReassign();
  });

  document.addEventListener("keydown", (e) => {
    if (e.key !== "Escape" || !rePop) return;
    const owner = reOwner;
    if (dialog.contains(rePop)) e.preventDefault(); // close the picker, not the modal
    closeReassign();
    owner.focus();
  });

  window.addEventListener("resize", () => rePop && placeReassign());
  document.addEventListener("scroll", () => rePop && placeReassign(), true);

  // Snooze: a menu next to the Snooze button keeps its acknowledged
  // incidents (one row, the selected rows, a group's rows or the incident in
  // the modal) acknowledged for a while; then PagerDuty triggers them again.
  // PagerDuty snoozes acknowledged incidents only.
  const szTpl = document.getElementById("snooze-pop-tpl");
  const maxSnooze = 7 * 86400; // seconds
  let szPop = null;
  let szOwner = null;
  let szBelow = true;

  function closeSnooze() {
    if (!szPop) return;
    szPop.remove();
    szPop = null;
    szOwner.classList.remove("open");
    szOwner.setAttribute("aria-expanded", "false");
    szOwner = null;
    reloadIfDue();
  }

  function openSnooze(btn) {
    const again = szOwner === btn;
    closeSnooze();
    if (again || !szTpl) return; // second click on the same button closes it
    const ids = btn.dataset.id
      ? [btn.dataset.id]
      : targetRows(btn, "bulk-snooze").filter((tr) => tr.dataset.status === "acknowledged").map((tr) => tr.dataset.incident);
    if (!ids.length) return;
    const pop = szTpl.content.firstElementChild.cloneNode(true);
    szPop = pop;
    szOwner = btn;
    (btn.closest("dialog") || document.body).append(pop);
    btn.classList.add("open");
    btn.setAttribute("aria-expanded", "true");
    const r = btn.getBoundingClientRect();
    szBelow = innerHeight - r.bottom >= pop.offsetHeight + 14 || innerHeight - r.bottom >= r.top;
    placePop(pop, btn, szBelow);

    const errBox = pop.querySelector(".sz-error");
    const n = pop.querySelector(".sz-n");
    const unit = pop.querySelector(".sz-unit");
    const controls = pop.querySelectorAll("button, input, select");
    const fail = (msg) => {
      errBox.textContent = msg;
      errBox.hidden = false;
    };
    // Up to 7 days: 168 hours or 7 days.
    const setMax = () => (n.max = maxSnooze / Number(unit.value));
    unit.addEventListener("change", setMax);
    n.addEventListener("input", () => (errBox.hidden = true));

    async function snooze(seconds, item) {
      const label = item.textContent;
      controls.forEach((c) => (c.disabled = true));
      item.textContent = "Snoozing…";
      errBox.hidden = true;
      const req = new URLSearchParams({ duration: seconds });
      ids.forEach((id) => req.append("id", id));
      let data;
      try {
        data = await postJSON("/incidents/snooze", req);
      } catch (err) {
        if (pop !== szPop) return showToast(err.message || String(err), true);
        controls.forEach((c) => (c.disabled = false));
        item.textContent = label;
        return fail(err.message || String(err));
      }
      if (pop === szPop) closeSnooze();
      // Like the bulk Acknowledge/Resolve, the bar and group rows unselect what they did.
      const unselect = btn.classList.contains("bulk-snooze") || !!btn.closest("tr.group-row");
      applySnooze(data.results || [], btn.dataset.id, unselect);
    }

    pop.addEventListener("click", (e) => {
      const opt = e.target.closest("button.sz-opt");
      if (opt) snooze(Number(opt.dataset.seconds), opt);
    });
    pop.querySelector(".sz-custom").addEventListener("submit", (e) => {
      e.preventDefault();
      const seconds = Math.round(Number(n.value) * Number(unit.value));
      if (!(seconds >= 1 && seconds <= maxSnooze)) return fail("Snooze for up to 7 days");
      snooze(seconds, pop.querySelector(".sz-go"));
    });
    pop.querySelector(".sz-opt").focus();
  }

  // The "Acked" label shows until when (or nothing).
  function setUntil(acked, label, iso) {
    if (!acked) return;
    acked.querySelector(".until")?.remove();
    if (!label) return;
    const s = document.createElement("span");
    s.className = "until";
    s.title = "PagerDuty triggers it again at this time";
    const t = document.createElement("time");
    t.dateTime = iso;
    t.textContent = label;
    s.append(" · until ", t);
    acked.append(s);
  }

  // Rows follow the results without a reload. The modal shows the incident
  // again with its new time.
  function applySnooze(results, modalID, unselect) {
    const failed = [];
    const parents = new Set();
    let done = 0;
    let resolved = 0;
    let until = "";
    for (const r of results) {
      const tr = rowOf(r.id);
      if (tr) {
        if (tr.dataset.parent) parents.add(tr.dataset.parent);
        const cb = tr.querySelector("input.row-select");
        if (cb && unselect && !r.error) cb.checked = false;
      }
      if (r.note === "already resolved") {
        resolved++;
        removeResolved(tr);
        continue;
      }
      if (r.error) failed.push(r);
      else done++;
      if (!tr) continue;
      setRowStatus(tr, r.status); // e.g. triggered meanwhile: Acknowledge is back
      if (!r.error) setUntil(tr.querySelector(".acked"), r.until, r.until_iso);
      until = until || r.until;
    }
    parents.forEach(refreshGroupRow);
    updateSelection();
    const when = until ? " until " + until : "";
    const msg = failed.length
      ? "Couldn't snooze " + failed.length + " of " + results.length + ": " + failed[0].error
      : done
        ? (done === 1 ? "Snoozed" : "Snoozed " + done + " incidents") + when + (resolved ? " · " + resolved + " already resolved" : "")
        : resolved + " already resolved in PagerDuty";
    if (modalID && dialog.open) {
      if (failed.length) {
        const errBox = body.querySelector(".inc-act-error");
        if (errBox) {
          errBox.textContent = msg;
          errBox.hidden = false;
        }
        return;
      }
      openIncident(modalID);
    }
    showToast(msg, failed.length > 0);
  }

  document.addEventListener("click", (e) => {
    const btn = e.target.closest("button.snooze-btn");
    if (btn) return openSnooze(btn);
    if (szPop && outside(e, szPop)) closeSnooze();
  });

  document.addEventListener("keydown", (e) => {
    if (e.key !== "Escape" || !szPop) return;
    const owner = szOwner;
    if (dialog.contains(szPop)) e.preventDefault(); // close the menu, not the modal
    closeSnooze();
    owner.focus();
  });

  window.addEventListener("resize", () => szPop && placePop(szPop, szOwner, szBelow));
  document.addEventListener("scroll", () => szPop && placePop(szPop, szOwner, szBelow), true);

  // Click on the backdrop closes the modal.
  dialog.addEventListener("click", (e) => {
    if (e.target === dialog && (!pressTarget || pressTarget === dialog)) dialog.close();
  });

  dialog.addEventListener("close", () => {
    requestSeq++;
    history.replaceState(null, "", location.pathname + location.search);
    if (rePop && dialog.contains(rePop)) closeReassign();
    if (szPop && dialog.contains(szPop)) closeSnooze();
    reloadIfDue();
  });

  // Teams: every click applies at once (the page reloads with the new teams
  // and the list opens again, so several teams can be ticked in a row). The
  // choice is saved in the user's profile.
  const teamBtn = document.querySelector(".team-btn");
  let teamPop = null;
  const reopenKey = "pdboard.teamPop";
  const ticked = () => [...teamPop.querySelectorAll(".team-check:checked")].map((c) => c.value).join(",");

  async function saveTeams(value, reopen) {
    const err = teamPop?.querySelector(".team-error");
    try {
      await postJSON("/settings/teams", new URLSearchParams({ teams: value }));
      if (reopen) {
        try {
          sessionStorage.setItem(reopenKey, teamPop.querySelector(".team-input").value);
        } catch {}
      }
      // Back to page 1: the new teams have other incidents.
      const u = new URL(location.href);
      u.searchParams.delete("page");
      location.href = u.pathname + u.search;
    } catch (ex) {
      if (err) {
        err.textContent = ex.message || String(ex);
        err.hidden = false;
      }
    }
  }

  function closeTeams() {
    if (!teamPop) return;
    teamPop.remove();
    teamPop = null;
    teamBtn.classList.remove("open");
    teamBtn.setAttribute("aria-expanded", "false");
    reloadIfDue();
  }

  function openTeams(search) {
    teamPop = document.getElementById("team-pop-tpl").content.firstElementChild.cloneNode(true);
    teamBtn.after(teamPop);
    teamBtn.classList.add("open");
    teamBtn.setAttribute("aria-expanded", "true");
    const input = teamPop.querySelector(".team-input");
    const filter = () => {
      const q = input.value.trim().toLowerCase();
      for (const item of teamPop.querySelectorAll(".team-item")) item.hidden = q !== "" && !item.dataset.name.toLowerCase().includes(q);
    };
    input.addEventListener("input", filter);
    input.value = search || "";
    filter();
    teamPop.addEventListener("change", (e) => {
      if (e.target.matches(".team-check")) saveTeams(ticked() || "all", true);
    });
    input.focus();
  }

  teamBtn?.addEventListener("click", (e) => {
    e.stopPropagation();
    if (teamPop) closeTeams();
    else openTeams("");
  });

  document.addEventListener("click", (e) => {
    if (!teamPop) return;
    const quick = e.target.closest(".team-quick");
    if (quick) return saveTeams(quick.dataset.value, false);
    if (outside(e, teamPop)) closeTeams();
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && teamPop) {
      closeTeams();
      teamBtn.focus();
    }
  });

  // Reopen the list after a tick reloaded the page.
  try {
    const search = sessionStorage.getItem(reopenKey);
    if (search !== null && teamBtn) {
      sessionStorage.removeItem(reopenKey);
      openTeams(search);
    }
  } catch {}

  // "Assigned to" filter (the funnel in the column header). Like the team
  // list, every tick applies at once: the page reloads and the list opens
  // again. The choice is saved in the user's profile.
  const afBtn = document.querySelector(".af-btn");
  let afPop = null;
  const afReopenKey = "pdboard.assigneePop";

  async function saveAssignees(checks, reopen) {
    const form = new URLSearchParams();
    for (const c of checks) {
      form.append("id", c.value);
      form.append("name", c.dataset.name || "");
    }
    try {
      await postJSON("/settings/assignees", form);
      if (reopen) {
        try {
          sessionStorage.setItem(afReopenKey, afPop.querySelector(".af-input").value);
        } catch {}
      }
      const u = new URL(location.href);
      u.searchParams.delete("page"); // the filtered list starts at page 1
      location.href = u.pathname + u.search;
    } catch (ex) {
      const err = afPop?.querySelector(".af-error");
      if (err) {
        err.textContent = ex.message || String(ex);
        err.hidden = false;
      }
    }
  }

  function closeAssignees() {
    if (!afPop) return;
    afPop.remove();
    afPop = null;
    afBtn.classList.remove("open");
    afBtn.setAttribute("aria-expanded", "false");
    reloadIfDue();
  }

  // The list hangs under the funnel, right-aligned with it. It lives in
  // <body> because the table clips whatever sticks out of it.
  function placeAssignees() {
    const r = afBtn.getBoundingClientRect();
    afPop.style.top = r.bottom + scrollY + 6 + "px";
    afPop.style.left = Math.max(8, r.right + scrollX - afPop.offsetWidth) + "px";
  }

  function openAssignees(search) {
    afPop = document.getElementById("assignee-pop-tpl").content.firstElementChild.cloneNode(true);
    document.body.append(afPop);
    placeAssignees();
    afBtn.classList.add("open");
    afBtn.setAttribute("aria-expanded", "true");
    const input = afPop.querySelector(".af-input");
    const filter = () => {
      const q = input.value.trim().toLowerCase();
      for (const item of afPop.querySelectorAll(".team-item")) item.hidden = q !== "" && !item.dataset.name.toLowerCase().includes(q);
    };
    input.addEventListener("input", filter);
    input.value = search || "";
    filter();
    afPop.addEventListener("change", (e) => {
      if (e.target.matches(".af-check")) saveAssignees(afPop.querySelectorAll(".af-check:checked"), true);
    });
    afPop.querySelector(".af-clear")?.addEventListener("click", () => saveAssignees([], false));
    input.focus();
  }

  afBtn?.addEventListener("click", (e) => {
    e.stopPropagation();
    if (afPop) closeAssignees();
    else openAssignees("");
  });

  document.addEventListener("click", (e) => {
    if (afPop && outside(e, afPop)) closeAssignees();
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && afPop) {
      closeAssignees();
      afBtn.focus();
    }
  });

  window.addEventListener("resize", () => afPop && placeAssignees());

  // Reopen the list after a tick reloaded the page.
  try {
    const search = sessionStorage.getItem(afReopenKey);
    if (search !== null && afBtn) {
      sessionStorage.removeItem(afReopenKey);
      openAssignees(search);
    }
  } catch {}

  // The on-call sidebar loads after the page so it never delays the table.
  const side = document.querySelector("aside[data-side-url]");
  if (side) {
    fetch(side.dataset.sideUrl, { headers: { Accept: "text/html" } })
      .then((res) => (res.ok ? res.text() : Promise.reject(new Error("HTTP " + res.status))))
      .then((html) => {
        const tpl = document.createElement("template");
        tpl.innerHTML = html.trim();
        if (tpl.content.firstElementChild) side.replaceWith(tpl.content.firstElementChild);
      })
      .catch(() => {
        const note = side.querySelector(".side-note");
        if (note) note.textContent = "Couldn't load on-call.";
      });
  }

  // Rows per page and the on-call schedule: each option's value is the URL to open.
  document.addEventListener("change", (e) => {
    if (e.target.matches("select.page-size, select.cal-schedule")) location.href = e.target.value;
  });

  // Time zone: Auto (the browser's) or one the user picked, saved in their
  // profile. The list comes from the browser; the server checks the name.
  const tzBtn = document.querySelector(".tz-btn");
  let tzPop = null;
  // Old IANA names some browsers still report (same list as the server's).
  const tzAliases = { "Europe/Kiev": "Europe/Kyiv", "Europe/Uzhgorod": "Europe/Kyiv", "Europe/Zaporozhye": "Europe/Kyiv",
    "Asia/Calcutta": "Asia/Kolkata", "Asia/Saigon": "Asia/Ho_Chi_Minh", "Asia/Katmandu": "Asia/Kathmandu", "Asia/Rangoon": "Asia/Yangon" };
  const canonTZ = (z) => tzAliases[z] || z;
  const browserTZ = canonTZ(Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC");
  const commonTZ = ["UTC", "Europe/Kyiv", "Europe/Warsaw", "Europe/Berlin", "Europe/London",
    "America/New_York", "America/Chicago", "America/Los_Angeles", "Asia/Tokyo"];
  const allTZ = (() => {
    try {
      const list = [...new Set(Intl.supportedValuesOf("timeZone").map(canonTZ))];
      return list.includes("UTC") ? list : ["UTC", ...list];
    } catch {
      return commonTZ;
    }
  })();

  function tzOffset(zone) {
    try {
      const part = new Intl.DateTimeFormat("en-US", { timeZone: zone, timeZoneName: "shortOffset" })
        .formatToParts(new Date()).find((p) => p.type === "timeZoneName");
      const v = part ? part.value.replace("GMT", "UTC") : "";
      return v === "UTC" ? "UTC+0" : v;
    } catch {
      return "";
    }
  }

  function closeTZ() {
    if (!tzPop) return;
    tzPop.remove();
    tzPop = null;
    tzBtn.classList.remove("open");
    tzBtn.setAttribute("aria-expanded", "false");
    reloadIfDue();
  }

  function renderTZ(filter) {
    const list = tzPop.querySelector(".tz-list");
    list.textContent = "";
    const auto = document.body.dataset.tzAuto === "true";
    const current = document.body.dataset.tz;
    const add = (value, label, note, selected) => {
      const b = document.createElement("button");
      b.type = "button";
      b.className = "tz-opt" + (selected ? " sel" : "");
      b.dataset.value = value;
      b.setAttribute("role", "option");
      b.setAttribute("aria-selected", String(selected));
      b.innerHTML = '<span class="tz-check"></span><span class="tz-name"></span><span class="tz-note muted"></span>';
      b.querySelector(".tz-check").textContent = selected ? "✓" : "";
      b.querySelector(".tz-name").textContent = label;
      b.querySelector(".tz-note").textContent = note;
      list.append(b);
    };
    const note = (text) => {
      const p = document.createElement("p");
      p.className = "tz-more muted";
      p.textContent = text;
      list.append(p);
    };
    const q = filter.trim().toLowerCase().replace(/\s+/g, "_");
    if (!q) {
      add("", "Auto (browser)", browserTZ + " · " + tzOffset(browserTZ), auto);
      const hr = document.createElement("div");
      hr.className = "tz-hr";
      list.append(hr);
      const zones = [...new Set([...(auto ? [] : [current]), ...commonTZ])];
      zones.forEach((z) => add(z, z, tzOffset(z), !auto && z === current));
      note("Type to search all " + allTZ.length + " time zones");
      return;
    }
    const hits = allTZ.filter((z) => z.toLowerCase().includes(q)).slice(0, 50);
    if (!hits.length) return note("No matching time zone");
    hits.forEach((z) => add(z, z, tzOffset(z), !auto && z === current));
  }

  tzBtn?.addEventListener("click", (e) => {
    e.stopPropagation();
    if (tzPop) return closeTZ();
    tzPop = document.getElementById("tz-pop-tpl").content.firstElementChild.cloneNode(true);
    tzBtn.after(tzPop);
    tzBtn.classList.add("open");
    tzBtn.setAttribute("aria-expanded", "true");
    renderTZ("");
    const input = tzPop.querySelector(".tz-input");
    input.addEventListener("input", () => renderTZ(input.value));
    input.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter") {
        ev.preventDefault();
        tzPop.querySelector(".tz-opt")?.click();
      }
    });
    input.focus();
  });

  document.addEventListener("click", async (e) => {
    if (!tzPop) return;
    const opt = e.target.closest(".tz-opt");
    if (!opt) {
      if (outside(e, tzPop)) closeTZ();
      return;
    }
    const err = tzPop.querySelector(".tz-error");
    err.hidden = true;
    try {
      await postJSON("/settings/timezone", new URLSearchParams({ tz: opt.dataset.value }));
      location.reload(); // re-render every time on the page in the new zone
    } catch (ex) {
      err.textContent = ex.message || String(ex);
      err.hidden = false;
    }
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && tzPop) {
      closeTZ();
      tzBtn.focus();
    }
  });

  // Tabs: drag one to another place to build your own order. The tabs move
  // while you drag; dropping saves the order for you (Escape puts it back).
  const tabBar = document.querySelector("nav.tabs");
  let tabDrag = null; // the tab being dragged
  let tabsBefore = [];
  const tabItems = () => [...tabBar.querySelectorAll(":scope > [data-tab-key]")];
  if (tabBar) {
    tabBar.addEventListener("dragstart", (e) => {
      const el = e.target.closest?.("[data-tab-key]");
      if (!el) return;
      tabDrag = el;
      tabsBefore = tabItems();
      e.dataTransfer.effectAllowed = "move";
      e.dataTransfer.setData("application/x-pdboard-tab", el.dataset.tabKey);
      // The tab itself under the pointer, not the browser's link label.
      const r = el.getBoundingClientRect();
      e.dataTransfer.setDragImage(el, e.clientX - r.left, e.clientY - r.top);
      requestAnimationFrame(() => tabDrag === el && el.classList.add("dragging")); // after the image is taken
    });
    tabBar.addEventListener("dragover", (e) => {
      const over = tabDrag && e.target.closest?.("[data-tab-key]");
      if (!over || over === tabDrag) return;
      const r = over.getBoundingClientRect();
      if (e.clientX > r.left + r.width / 2) over.after(tabDrag);
      else over.before(tabDrag);
    });
    tabBar.addEventListener("dragend", async (e) => {
      if (!tabDrag) return;
      tabDrag.classList.remove("dragging");
      tabDrag = null;
      if (e.dataTransfer.dropEffect === "none") tabBar.append(...tabsBefore); // cancelled
      const order = tabItems();
      if (order.every((el, i) => el === tabsBefore[i])) return reloadIfDue();
      try {
        await postJSON("/settings/tabs", new URLSearchParams({ order: order.map((el) => el.dataset.tabKey).join(",") }));
      } catch (err) {
        showToast("Couldn't save the tab order: " + (err.message || String(err)), true);
      }
      reloadIfDue();
    });
  }
  // A dragged tab can be dropped anywhere: the browser must not open its link.
  for (const type of ["dragover", "drop"]) {
    document.addEventListener(type, (e) => {
      if (!tabDrag) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = "move";
    });
  }

  setTimeout(() => {
    refreshDue = true;
    reloadIfDue();
  }, refreshMs);

  const m = location.hash.match(/^#incident=([A-Za-z0-9]+)$/);
  if (m) openIncident(m[1]);
})();
