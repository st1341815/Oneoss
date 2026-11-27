// 渲染验证：mock 后端接口，执行真实 app.js，检查 DOM 文本。
// 用途：确认 Docker 形态下界面不再出现"飞牛/网关/Unix Socket"等语境。
const fs = require("fs");
const { JSDOM } = require("jsdom");

const repo = process.argv[2];
const deployment = process.argv[3] || "docker";
const html = fs.readFileSync(repo + "/internal/webui/assets/index.html", "utf8");
const appjs = fs.readFileSync(repo + "/internal/webui/assets/app.js", "utf8");

const session = {
  authed: true, isAdmin: true, via: "basic", version: "1.0.2", deployment,
  user: { name: "admin", uid: "0" },
};
const overview = {
  version: "1.0.2", uptimeSeconds: 60, region: "us-east-1", port: 9100,
  dataDir: "/data", gatewayPrefix: "/", endpoint: "http://192.168.1.10:9100",
  publicEndpoint: "", lanAddresses: ["192.168.1.10"],
  stats: { buckets: 1, objects: 2, size: 1024, uploads: 0, storageFree: 1e12, storageTotal: 2e12 },
  keys: { total: 1, enabled: 1 },
  bucketsPreview: [{ name: "photos", policy: "private", objects: 2, size: 1024 }],
  requestsLastHour: 3,
  user: { name: "admin", uid: "0" },
  deployment,
};

const routes = {
  "/api/session": session,
  "/api/overview": overview,
  "/api/buckets": { items: [{ name: "photos", policy: "private", objects: 2, size: 1024, rootPath: "/buckets/photos" }] },
  "/api/keys": { items: [{ accessKey: "AKIAEXAMPLE1234567", secretKey: "secret", label: "default", enabled: true }] },
  "/api/activity": { items: [] },
  "/api/settings": { settings: { corsOrigins: ["*"], maxUploadSize: 0, publicEndpoint: "" } },
  "/api/roots": { available: true, base: "/buckets", paths: [{ name: "photos", path: "/buckets/photos", boundTo: "photos" }] },
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:9101/",
  runScripts: "outside-only",
  pretendToBeVisual: true,
});
const { window } = dom;

window.fetch = async (url) => {
  const path = String(url).replace(/^https?:\/\/[^/]+/, "").split("?")[0];
  const body = routes[path];
  if (body === undefined) {
    return { ok: false, status: 404, text: async () => "", json: async () => ({}) };
  }
  return {
    ok: true, status: 200,
    text: async () => JSON.stringify(body),
    json: async () => body,
  };
};
window.matchMedia = window.matchMedia || (() => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
window.requestAnimationFrame = (fn) => setTimeout(fn, 0);

try {
  window.eval(appjs);
} catch (e) {
  console.error("执行 app.js 失败:", e.message);
  process.exit(1);
}

const targetHash = process.argv[4] || "";
setTimeout(() => {
  if (targetHash) window.location.hash = targetHash;
  setTimeout(check, 700);
}, 700);

function check() {
  const text = window.document.body.textContent || "";
  const bad = ["飞牛", "fnOS", "统一网关", "Unix Socket", "app.sock", "@appdata"];
  console.log(`\n=== deployment=${deployment} ===`);
  console.log("页面文本长度:", text.length);
  console.log("body 前 300 字符:", text.slice(0, 300).replace(/\s+/g, " "));
  let hits = 0;
  for (const kw of bad) {
    const n = (text.match(new RegExp(kw, "g")) || []).length;
    if (n) {
      hits += n;
      console.log(`  [!] "${kw}" 出现 ${n} 次`);
      // 打印上下文
      let i = -1;
      while ((i = text.indexOf(kw, i + 1)) >= 0) {
        console.log("      …" + text.slice(Math.max(0, i - 25), i + 25).replace(/\s+/g, " ") + "…");
        break;
      }
    }
  }
  if (hits === 0) console.log("  OK：未出现飞牛相关语境");
  // 正例检查：确认渲染确实走到了概览页
  for (const kw of ["HTTP Basic", "飞牛统一网关", "挂载目录", "飞牛文件夹", "概览"]) {
    const n = (text.match(new RegExp(kw, "g")) || []).length;
    if (n) console.log(`  正向命中 "${kw}" x${n}`);
  }
  process.exit(hits === 0 ? 0 : 1);
}
