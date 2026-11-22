// Auto | Light | Dark switch: applies the theme right away and remembers it
// in a cookie, which the server reads to render the next page in it.
(() => {
  const root = document.documentElement;
  document.addEventListener("click", (e) => {
    const btn = e.target.closest("[data-theme-set]");
    if (!btn) return;
    const t = btn.dataset.themeSet;
    if (t === "light" || t === "dark") root.dataset.theme = t;
    else delete root.dataset.theme;
    document.cookie = "pdboard_theme=" + t + "; Path=/; Max-Age=31536000; SameSite=Lax";
    for (const b of document.querySelectorAll("[data-theme-set]")) {
      const on = b.dataset.themeSet === t;
      b.classList.toggle("on", on);
      b.setAttribute("aria-pressed", String(on));
    }
  });
})();
