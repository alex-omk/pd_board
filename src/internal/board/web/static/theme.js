// Auto | Light | Dark switch: applies the theme right away and remembers it
// in a cookie, which the server reads to render the next page in it.
// Also tells the server the browser's time zone (used while the user's time
// zone is Auto). Loads before app.js and shares its helpers with it.
(() => {
  // Old IANA names some browsers still report (same list as the server's).
  const aliases = { "Europe/Kiev": "Europe/Kyiv", "Europe/Uzhgorod": "Europe/Kyiv", "Europe/Zaporozhye": "Europe/Kyiv",
    "Asia/Calcutta": "Asia/Kolkata", "Asia/Saigon": "Asia/Ho_Chi_Minh", "Asia/Katmandu": "Asia/Kathmandu", "Asia/Rangoon": "Asia/Yangon" };
  const canonTZ = (z) => aliases[z] || z;
  const getCookie = (name) => document.cookie.match(new RegExp("(?:^|; )" + name + "=([^;]*)"))?.[1] ?? "";
  // The board's own settings cookies, kept for a year.
  const setCookie = (name, value) => (document.cookie = name + "=" + value + "; Path=/; Max-Age=31536000; SameSite=Lax");
  window.pdboard = { canonTZ, getCookie, setCookie };

  try {
    const tz = canonTZ(Intl.DateTimeFormat().resolvedOptions().timeZone);
    if (tz && getCookie("pdboard_tz") !== tz) {
      setCookie("pdboard_tz", tz);
      const b = document.body;
      // This page was rendered in another zone (first visit, or travelling).
      if (b && b.dataset.tzAuto === "true" && b.dataset.tz !== tz) location.reload();
    }
  } catch {
    // no Intl time zone support: the server falls back to UTC
  }

  const root = document.documentElement;
  document.addEventListener("click", (e) => {
    const btn = e.target.closest("[data-theme-set]");
    if (!btn) return;
    const t = btn.dataset.themeSet;
    if (t === "light" || t === "dark") root.dataset.theme = t;
    else delete root.dataset.theme;
    setCookie("pdboard_theme", t);
    for (const b of document.querySelectorAll("[data-theme-set]")) {
      const on = b.dataset.themeSet === t;
      b.classList.toggle("on", on);
      b.setAttribute("aria-pressed", String(on));
    }
  });
})();
