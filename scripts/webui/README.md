# 前端回归测试

管理端 SPA 是手写 JS（无构建链），这两条测试覆盖目录选择器的关键行为。

依赖 jsdom：

```bash
npm i jsdom
node scripts/webui/test-mount-picker.js internal/webui/assets/app.js
node scripts/webui/test-load-roots.js  internal/webui/assets/app.js
```

覆盖点：

- `test-mount-picker.js`：挂载点列表渲染、**XSS 转义**（目录名含 `<img onerror>`）、
  已绑定目录 disabled、点击写入 input、手动输入兜底
- `test-load-roots.js`：`/api/roots` 的四种返回（有目录 / available=false /
  空列表 / 抛异常）都能正确降级

不参与 `go build`，可选执行。
