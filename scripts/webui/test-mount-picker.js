// 用 jsdom 验证 showMountPicker 的真实行为：
// 1) 生成正确的目录列表
// 2) 对恶意目录名做 HTML 转义（防 XSS）
// 3) 点击未绑定的目录会写入 input
// 4) 已绑定的目录是 disabled
const fs = require("fs");
const { JSDOM } = require("jsdom");

const appjs = fs.readFileSync(process.argv[2], "utf8");

// 按花括号配平提取 showMountPicker 的源码
function extract(src, header) {
  const start = src.indexOf(header);
  if (start < 0) throw new Error("未找到 " + header);
  let i = src.indexOf("{", start);
  let depth = 0;
  for (; i < src.length; i++) {
    if (src[i] === "{") depth++;
    else if (src[i] === "}") {
      depth--;
      if (depth === 0) return src.slice(start, i + 1);
    }
  }
  throw new Error("括号未配平");
}

const fnSrc = extract(appjs, "function showMountPicker(input, data)");
console.log("提取到 showMountPicker，长度", fnSrc.length);

const dom = new JSDOM(`<!doctype html><body><input id="bucket-root" readonly></body>`);
const { document } = dom.window;

// 与 app.js 中同名实现保持一致的转义函数
const esc = (v) =>
  String(v == null ? "" : v)
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");

const modalRoot = document.createElement("div");
document.body.appendChild(modalRoot);

function modal(html) {
  const mask = document.createElement("div");
  mask.className = "modal-mask";
  mask.innerHTML = `<div class="modal">${html}</div>`;
  modalRoot.appendChild(mask);
  return mask;
}
function closeModal() {
  modalRoot.querySelectorAll(".modal-mask").forEach((el) => el.remove());
}
const toasts = [];
function toast(msg, type) {
  toasts.push({ msg, type });
}
function icon() {
  return "";
}

const showMountPicker = new Function(
  "esc",
  "modal",
  "closeModal",
  "toast",
  "icon",
  `${fnSrc}; return showMountPicker;`,
)(esc, modal, closeModal, toast, icon);

const input = document.getElementById("bucket-root");

// 含 HTML 注入与 & 的目录名，验证转义
const data = {
  base: "/buckets",
  paths: [
    { name: "photos", path: "/buckets/photos", boundTo: "" },
    { name: "backups", path: "/buckets/backups", boundTo: "backups" },
    { name: '<img src=x onerror=alert(1)>', path: '/buckets/a&b"c', boundTo: "" },
  ],
};

showMountPicker(input, data);

const mask = modalRoot.querySelector(".modal-mask");
if (!mask) throw new Error("没有渲染出弹窗");

const items = mask.querySelectorAll(".root-item");
console.log("渲染条目数:", items.length);
if (items.length !== 3) throw new Error("条目数应为 3");

// 1) 恶意名字必须被转义成文本，不能产生真实 img 元素
if (mask.querySelector("img")) throw new Error("XSS 转义失败：出现了 img 元素");
console.log("XSS 转义: OK（没有生成 img 元素）");

// 2) 已绑定的条目 disabled
if (!items[1].disabled) throw new Error("已绑定目录应为 disabled");
if (items[1].textContent.indexOf("已绑定 backups") < 0) throw new Error("缺少已绑定徽标");
console.log("已绑定目录 disabled + 徽标: OK");

// 3) 点击未绑定的目录 → 写入 input 并关闭弹窗
items[0].dispatchEvent(new dom.window.MouseEvent("click", { bubbles: true }));
if (input.value !== "/buckets/photos") throw new Error("input 未被填充，实际: " + input.value);
if (modalRoot.querySelector(".modal-mask")) throw new Error("点击后弹窗未关闭");
console.log("点击选中: OK ->", input.value);

// 4) 再打开一次，点“手动输入路径” → input 解锁
showMountPicker(input, data);
const mask2 = modalRoot.querySelector(".modal-mask");
mask2.querySelector("[data-manual]").dispatchEvent(new dom.window.MouseEvent("click", { bubbles: true }));
if (input.readOnly !== false) throw new Error("手动输入未解锁 input");
console.log("手动输入兜底: OK（input.readOnly = false）");

// 5) 点击已绑定条目不应改变 input
input.value = "";
showMountPicker(input, data);
const mask3 = modalRoot.querySelector(".modal-mask");
mask3.querySelectorAll(".root-item")[1].dispatchEvent(new dom.window.MouseEvent("click", { bubbles: true }));
if (input.value !== "") throw new Error("已绑定条目不应可选中，实际: " + input.value);
console.log("已绑定条目不可选: OK");

console.log("\n全部通过");
