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

  function bumpCount(tab, delta) {
    const el = document.querySelector(".tab-" + tab + " .count");
    if (el) el.textContent = Math.max(0, (parseInt(el.textContent, 10) || 0) + delta);
  }

  // Tabs that list this row (same rules as the server): High and Low only
  // hold incidents nobody has acknowledged yet.
  function rowTabs(tr) {
    if (tr.dataset.group) return [tr.dataset.group];
    const keys = ["all"];
    if (tr.dataset.status === "acknowledged") keys.push("acknowledged");
    else if (tr.dataset.urgency === "high" || tr.dataset.urgency === "low") keys.push(tr.dataset.urgency);
    return keys;
  }

  // The row's Acknowledge button becomes "Acked" (no page reload). The
  // incident moves from High/Low to Acknowledged: counters follow, and if
  // the open tab no longer lists it, the row fades out.
  function markAcked(tr) {
    if (!tr || tr.dataset.status === "acknowledged") return;
    const before = rowTabs(tr);
    const form = tr.querySelector("form.ack-form");
    if (form) {
      const acked = document.createElement("span");
      acked.className = "acked";
      acked.innerHTML = form.querySelector("svg").outerHTML + "Acked";
      form.replaceWith(acked);
    }
    tr.dataset.status = "acknowledged";
    const after = rowTabs(tr);
    before.filter((k) => !after.includes(k)).forEach((k) => bumpCount(k, -1));
    after.filter((k) => !before.includes(k)).forEach((k) => bumpCount(k, 1));
    if (!after.includes(document.body.dataset.tab)) leaveView(tr);
    else refreshGroupRow(tr.dataset.parent);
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
    gr.querySelector(".group-count").textContent = kids.length + (kids.length === 1 ? " incident" : " incidents");
    const [ackBtn, resolveBtn] = gr.querySelectorAll(".group-act");
    if (ackBtn && !ackBtn.classList.contains("busy")) {
      ackBtn.querySelector(".bulk-n").textContent = ackN;
      ackBtn.disabled = ackN === 0;
    }
    if (resolveBtn && !resolveBtn.classList.contains("busy")) resolveBtn.querySelector(".bulk-n").textContent = kids.length;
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
    if (rows.length === 0 && refreshDue && !dialog.open && !groupPop) location.reload();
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
    if (refreshDue && !dialog.open && !selectedRows().length) location.reload();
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

  // Click on the backdrop closes the modal.
  dialog.addEventListener("click", (e) => {
    if (e.target === dialog && (!pressTarget || pressTarget === dialog)) dialog.close();
  });

  dialog.addEventListener("close", () => {
    requestSeq++;
    history.replaceState(null, "", location.pathname + location.search);
    if (refreshDue && !groupPop && !selectedRows().length) location.reload();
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
    if (refreshDue && !dialog.open && !groupPop && !selectedRows().length) location.reload();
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
    if (refreshDue && !dialog.open && !groupPop && !selectedRows().length) location.reload();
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
    if (refreshDue && !dialog.open && !groupPop && !selectedRows().length) location.reload();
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

  // Auto-refresh waits while the modal or a popup is open or incidents are
  // selected.
  setTimeout(() => {
    if (dialog.open || groupPop || tzPop || teamPop || afPop || selectedRows().length) refreshDue = true;
    else location.reload();
  }, refreshMs);

  const m = location.hash.match(/^#incident=([A-Za-z0-9]+)$/);
  if (m) openIncident(m[1]);
})();
