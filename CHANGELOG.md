# CHANGELOG

本项目的版本号与提交信息严格对应：每个改动都带版本号，不产生无版本的中间产物。

## v1.1.2 · 修复已登录却显示"未认证"

v1.1.0 把认证模式默认值改成 `form`，后端 `Identity.Via` 因此多了 `session`
取值（`session.go:190`），但前端顶栏的身份文案只映射了
`basic` / `bearer` / `gateway`，表单登录成功后落入三元链兜底分支，
用户名显示 `admin`、副标题却显示"未认证"。

- 顶栏身份文案提成具名 `viaLabel`，`session` 归入「管理员」
- 兜底分支仍保留"未认证"：出现未知取值时宁可显错，也不假装正常

属于**契约新增枚举值、调用方映射表未同步**：`/api/session` 的 `authed`
是对的，界面能用，只有文案错——所以接口测试全绿也发现不了。

## v1.1.1 · 修复登录框贴左

`#app` 是 `display: flex` 容器，`.gate` 作为 flex item 默认只占内容宽度，
不会撑满，导致登录卡片贴在页面左侧（实测偏移 -426px）。

- `.gate` 增加 `flex: 1`
- 用 chromium headless 截图 + 像素分析验证：修复前中心偏移 -426px，
  修复后 0px

## v1.1.0 · 表单登录、修改密码

Basic Auth 的浏览器原生弹窗没法显示错误、没法改密码、也没法登出。

### 新增

- **表单登录**（`OSS_ADMIN_AUTH=form`，新的默认值）
  - 独立登录页，替代浏览器弹窗；能显示"密码错误""已锁定"等具体原因
  - 32 字节随机 token，`HttpOnly` + `SameSite=Lax` Cookie，7 天有效
  - 反向代理下自动加 `Secure`
- **修改密码**（设置页）
  - 校验旧密码，bcrypt 写入数据库；改完所有会话立即失效
  - 密码不再存在 env 里，`OSS_ADMIN_PASSWORD` 只用于首次初始化
- **退出登录**
- **防爆破**：同一来源连续 5 次失败锁定 15 分钟（用户名错误也计数，避免枚举）

### 变更

- 密码改为 bcrypt 哈希存 `meta.db`，不再明文；`OSS_ADMIN_PASSWORD` 仅首次启动生效
- `basic` / `token` / `gateway` 三种模式保留，脚本与 fpk 版不受影响

### 修复

- 防爆破计数器每次登录前被误清空（`until` 零值被当成"锁定期已过"）
- `/api/password` 未注册路由，返回 404

## v1.0.5 · 界面显示版本号

调试时最常问的一句是"这台机器跑的是哪个版本"。

- 侧栏底部状态卡新增「版本」一行（`v1.0.5`）
- 门禁页底部显示 `oneoss v1.0.5`——打不开管理端时也能确认版本

## v1.0.4 · 修复 OSS_PUBLIC_ENDPOINT 从未生效

`config.PublicEndpoint` 从环境变量读到了，但 `endpoint()` 只查
数据库里的 `settings.PublicEndpoint`，两者从未接通——这个环境变量
实际上完全无效。

- `endpoint()` / `publicEndpoint()`：环境变量优先于运行时设置
- 分享链接、概览页字段统一走 `publicEndpoint()`

## v1.0.3 · 修复 Docker 版 Endpoint 显示容器内网地址

容器里 `lanIPv4()` 探测到的是自己的 veth 地址（如 `172.25.0.2`），
局域网其他设备访问不了，管理端展示的 Endpoint 和生成的分享链接
都指向这个无效地址。

- `endpoint()`：Docker 版优先采用浏览器请求的 Host（端口换成 S3 端口），
  回环地址（SSH 隧道场景）仍然回落到网卡探测
- `lanAddresses`：Docker 版返回空，不再展示容器内网卡
- 显式配置的 `OSS_PUBLIC_ENDPOINT` 依旧最高优先级

## v1.0.1 · 安全修复与打磨

### 安全

- **CopyObject 源桶越权**：`authorize()` 只校验 URL 路径里的桶，
  而 `x-amz-copy-source` 的源桶藏在 header 里。限定桶的密钥可以
  `COPY 别的桶/对象 → 自己的桶`，然后正常下载——跨桶读取。
  现在源桶同样要过 `allowsBucket()` 校验。
- **CopyObject 键解码**：上游用 `QueryUnescape`，会把对象键里的 `+`
  解成空格，`IMG+001.jpg` 被判成 `NoSuchKey`。改用 `PathUnescape`。

### 修复

- `.bootstrap_secret` 在 ZFS/NFSv4 ACL 的 NAS 上会继承父目录 ACL，
  权限变成 0705。改为写后显式 `chmod 0600` 并校验，异常时告警。
- SPA fallback 把资源 404 伪装成 200 + HTML，排错时极具误导性。
  带扩展名的资源缺失现在返回真 404。
- bbolt 锁超时只报 `error=timeout`，改为明确提示
  "数据目录已被另一个实例占用，bbolt 是单写者"。

### 新增

- `OSS_DELETE_MODE=trash`：目录桶删除改为 rename 到
  `<root>/.trash/<日期>/`，同一文件系统零拷贝。列表遍历跳过
  隐藏项，`.trash` 不会出现在 S3 里。
- GitHub Actions：tag 触发 buildx 多架构（amd64 + arm64）推 ghcr.io。

## v1.0.0 · 首个 oneoss 版本

Fork 自 [Contribuv/fnos-oss](https://github.com/Contribuv/fnos-oss) v1.0.20（2026-11-17）。

### 相对上游的变化

**改名与构建**
- 项目更名 `oneoss`（单人对象存储），Go module 同步改名
- 版本号基线 `1.0.0`，与 `pack/manifest` 强制一致（构建脚本会校验）
- fpk 打包标识全部同步：`appname`、桌面入口 `oneoss.main`、网关前缀 `/app/oneoss`

**Docker 支持（新增）**
- 多阶段 Dockerfile，alpine 运行时，镜像约 16 MB
- `docker compose` 一键部署，双端口（S3 9100 / 管理端 9101）
- `entrypoint.sh` 支持 `PUID`/`PGID` 对齐宿主目录属主
- 健康检查走 `/healthz`，该路径在认证白名单内

**管理端认证（替换）**
- 上游依赖飞牛网关注入的 `X-Trim-*` 头，容器内不可用
- 改为可插拔认证：`basic`（默认）/ `token` / `gateway`（fpk 版保留）
- 密码为空或短于 12 位时**拒绝启动**，避免以无认证方式暴露管理端
- 认证失败不再 `sleep`，避免同步阻塞导致的自我 DoS

**目录桶（增强）**
- 新增 `OSS_ROOTS` 白名单，拒绝白名单外的路径（如 `/etc`）
- 新增 `GET /api/roots`，前端可列出挂载点直接选择
- 目录选择器在非飞牛环境自动降级为手输路径

**密钥引导（改进）**
- 支持 `OSS_BOOTSTRAP_ACCESS_KEY` / `OSS_BOOTSTRAP_SECRET_KEY` 预置
- 未预置时首次启动写入 `/data/.bootstrap_secret`（0600），**不再进日志**
  （日志驱动会把 stdout 落盘到容器日志文件，轮转不等于擦除）

**稳定性**
- 启动时检测数据目录是否位于 NFS/SMB，bbolt 在此类文件系统上会损坏数据库
- 目录桶根位于网络文件系统时仅警告（用户本就要 SMB 可见）
- `bbolt` 锁超时给出可操作提示（"数据目录已被另一个实例占用"）
- SPA fallback 不再把资源 404 伪装成 200 HTML

**修复**
- `CopyObject` 改用 `PathUnescape`：上游用 `QueryUnescape` 会把对象键里的 `+` 解成空格，导致 `NoSuchKey`
- `CopyObject` 补源桶授权校验：上游未校验 `x-amz-copy-source` 的桶是否在密钥作用域内，限定桶的密钥可越权读取其他桶

### 已知限制（继承自上游）

- 单节点，无副本、无纠删码
- 无对象版本控制、生命周期、对象锁、静态网站托管
- 桶策略仅 `private` / `public-read`
- 不内置 TLS
- bbolt 单写者：同一数据卷不能起两个实例

### 许可证

上游仓库未附带 LICENSE 文件。本项目仅用于个人自用；在获得上游作者明确授权前，不发布到公共镜像仓库或应用商店。
