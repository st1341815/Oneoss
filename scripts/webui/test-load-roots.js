const fs = require("fs");
const appjs = fs.readFileSync(process.argv[2], "utf8");
function extract(src, header) {
  const start = src.indexOf(header);
  let i = src.indexOf("{", start), depth = 0;
  for (; i < src.length; i++) {
    if (src[i] === "{") depth++;
    else if (src[i] === "}") { depth--; if (depth === 0) return src.slice(start, i + 1); }
  }
}
const fnSrc = extract(appjs, "async function loadMountRoots()");

function mk(api) {
  return new Function("api", `${fnSrc}; return loadMountRoots;`)(api);
}

(async () => {
  // 1) available=true 且有目录 → 返回数据
  let r = await mk(async () => ({ available: true, base: "/buckets", paths: [{ name: "p", path: "/buckets/p" }] }))();
  if (!r || r.paths.length !== 1) throw new Error("应返回挂载点数据");
  console.log("available=true 有目录: OK");

  // 2) available=false → null（fpk 版回落 SDK）
  r = await mk(async () => ({ available: false, paths: [] }))();
  if (r !== null) throw new Error("available=false 应返回 null");
  console.log("available=false: OK（回落飞牛 SDK）");

  // 3) 目录为空 → null
  r = await mk(async () => ({ available: true, paths: [] }))();
  if (r !== null) throw new Error("空列表应返回 null");
  console.log("空列表: OK");

  // 4) 接口报错 → null（不抛异常，避免选择器卡死）
  r = await mk(async () => { throw new Error("404"); })();
  if (r !== null) throw new Error("异常应吞掉并返回 null");
  console.log("接口异常: OK（吞掉异常，不阻塞表单）");

  console.log("\n全部通过");
})();
