/* 主题初始化：从 localStorage / 父窗口（fnOS 桌面）推断深浅色。
   独立成文件而不是内联，是为了让 CSP 可以保持 script-src 'self'。 */
(function () {
  try {
    var pref = localStorage.getItem("oneoss-theme");
    var theme = pref === "light" || pref === "dark" ? pref : "";
    if (!theme) {
      try {
        var roots = [parent.document.documentElement, parent.document.body].filter(Boolean);
        for (var i = 0; i < roots.length && !theme; i++) {
          var el = roots[i];
          var attr = el.getAttribute("theme-mode") || el.getAttribute("data-theme") || (el.dataset && el.dataset.theme);
          if (attr === "dark" || attr === "light") theme = attr;
        }
        for (var j = 0; j < roots.length && !theme; j++) {
          var style = getComputedStyle(roots[j]);
          var bg = style.getPropertyValue("--semi-color-bg-0") || style.getPropertyValue("--semi-color-bg-1");
          var m = /rgba?\((\d+)[,\s]+(\d+)[,\s]+(\d+)/.exec(bg || "");
          if (m) theme = (0.2126 * +m[1] + 0.7152 * +m[2] + 0.0722 * +m[3]) < 128 ? "dark" : "light";
        }
        if (!theme) {
          var mode = parent.localStorage.getItem("fnos-theme-mode") ||
            parent.localStorage.getItem("fnos-theme") ||
            parent.localStorage.getItem("theme-mode");
          if (mode === "30" || mode === "dark") theme = "dark";
          else if (mode === "light") theme = "light";
        }
      } catch (e) { /* cross-origin parent */ }
      if (!theme) theme = matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
    }
    document.documentElement.dataset.theme = theme;
    document.documentElement.style.colorScheme = theme;
  } catch (e) { /* keep the stylesheet default */ }
})();
