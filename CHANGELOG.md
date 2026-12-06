# CHANGELOG

本项目的版本号与提交信息严格对应：每个改动都带版本号，不产生无版本的中间产物。

## v1.2.4 · 管理端会话与登录安全加固

针对「登录一次、几天不用再输密码」的默认行为做收敛：**默认不再发 7 天持久
Cookie**，改成 12 小时绝对过期 + 30 分钟空闲超时；只有登录页显式勾选「记住我」
才发 7 天 Cookie。

### 安全修复

- **会话策略**：新增 `OSS_SESSION_TTL_HOURS`（默认 12）、
  `OSS_SESSION_IDLE_MINUTES`（默认 30，0 关闭）、`OSS_REMEMBER_ME_DAYS`
  （默认 7）。空闲超时按最后一次请求滑动，绝对过期不续期；
  勾选「记住我」的会话不套用空闲超时，否则「7 天内免登录」名不副实。
- **敏感操作二次确认**：创建/修改/删除访问密钥、创建/改绑/删除存储桶、
  修改设置，要求登录时间在 `OSS_REAUTH_MINUTES`（默认 15）分钟内；
  超时返回 `403 {"code":"reauth"}`，前端回到登录页。
- **防爆破修复**：失败计数不再无条件相信客户端可写的
  `X-Forwarded-For` 第一跳。只有来源命中 `OSS_TRUSTED_PROXIES`（loopback
  默认受信）时才读取 XFF，并取代理追加的最后一跳；未配置代理时按
  `RemoteAddr` 计数。此前每次换一个 XFF 就能绕过 5 次锁定。
- **失败计数表加上限**（4096 条）并定期清理，防止伪造随机 XFF 撑爆内存。
- **初次密码校验**：form 模式 `InitPassword` 也执行 8 位下限，不再允许
  `OSS_ADMIN_PASSWORD=123` 静默上线（basic 模式行为不变）。
- **gateway + TCP 禁配**：`OSS_ADMIN_AUTH=gateway` 同时设置
  `OSS_ADMIN_ADDR` 时直接拒绝启动，避免伪造 `X-Trim-Isadmin` 头绕过认证。
- **CSRF 纵深**：状态变更接口校验 `Origin` 与 `Host` 一致；带 body 的
  写接口要求 `application/json`（multipart 上传除外）。
- **安全响应头**：`Content-Security-Policy`（`script-src 'self'`、
  `frame-ancestors 'self'`，可用 `OSS_CSP_FRAME_ANCESTORS` 覆盖）、
  `Referrer-Policy: no-referrer`、`X-Content-Type-Options: nosniff`。
  主题初始化脚本从 `index.html` 内联移到 `assets/theme.js`，以保持 CSP 严格。
- **Secure Cookie**：只在直连 TLS 或受信代理声明 `X-Forwarded-Proto: https`
  时加 `Secure`；反代终结 TLS 可用 `OSS_ADMIN_FORCE_SECURE=1` 强制。

### 行为变化

- 不勾选「记住我」时下发会话 Cookie，关浏览器即失效（服务端仍受 12 小时约束）。
- 登录页新增「记住我（7 天内免登录，仅限私人设备）」复选框，默认不勾选。
- 空闲超过 30 分钟需要重新登录；管理端长时间挂着不动会看到登录页。
- 密码长度下限统一为 8 位（form 初始密码 / 改密码 / basic 模式一致）。

### 验证

- `go test ./...` 全绿；新增会话空闲/绝对过期、记住我 Cookie、XFF 伪造与
  受信代理最后一跳、Origin 拒绝、安全头、reauth、非 JSON 写请求、
  gateway+TCP 拒绝启动等回归用例。
- 本地起 1.2.4 二进制实测：不勾选记住我时 `Set-Cookie` 无 `Expires`；
  勾选后为 7 天；伪造 XFF 第 6 次仍 429。

## v1.2.3 · 修复流式分块签名，mc / Java SDK 可上传

用 `mc` 或任何走 SigV4 分块签名的客户端连 HTTP endpoint 上传，一律报
`chunk signature mismatch`。

**根因**：`internal/s3/chunked.go` 的 `prevSig` 从空串起手，而 AWS 规范要求
第一个 chunk 的 previous-signature 等于 seed signature（Authorization 头里的
`Signature`）；`authInfo` 当时根本没保存它。签名链从起点就断，后面每个 chunk
连锁不匹配。

这条路径平时被掩盖着：boto3 / AWS SDK for Go 默认用 `UNSIGNED-PAYLOAD`，
不经过验签；而 minio-go 在非 TLS endpoint 上默认启用 streaming signature，
Java SDK 的 S3 客户端也默认开 chunked encoding——所以 `mc` 连
`http://192.168.1.10:9100` 必然失败。

### 变化

- **首块 previous-signature** 改为 seed signature（`authInfo.SeedSignature`）
- **终止块**（`0;chunk-signature=`）补上验签，尾部截断不再可行
- **trailer checksum**：按 `x-amz-trailer` 声明的算法（CRC32 / CRC32C /
  SHA1 / SHA256）边解码边累计，与 trailer 值比对，不符返回 `BadDigest`
  （此前错误 checksum 也放行）
- **`Content-Encoding: aws-chunked` 但 payload 未签**时也解码，chunk 元数据
  不再被原样写进对象
- **`UploadPart`** 补上 decoded-length 与 payload hash 校验，与 `PutObject` 对齐
- **大小限制**改用 `x-amz-decoded-content-length`，避免 aws-chunked 编码后
  长度误触 `MaxUploadSize`

### 验证

- `go test ./...` 全绿。测试向量改为按规范用 seed signature 起手——原来的
  生成器和实现共享同一个错误假设，所以测不出问题；另加"空 seed 必须失败"
  的防回归用例。
- minio-go 上传 100KB（跨 2 chunk）：修复前 `chunk signature mismatch`，
  修复后 200。
- boto3 默认 / CRC32 / SHA1 / SHA256 / 12MB multipart 全部通过。
- 新旧版本对照矩阵：普通 PUT、presigned、正确 trailer 行为不变；错误 trailer
  与空 seed 请求按预期被拒。

## v1.2.2 · 连接配置与密钥标签组同步，参数可复制

「连接配置」页的连接参数原来只认第一个启用密钥，Secret 与 Bucket 也不在
参数区，复制要来回切页面。

### 变化

- **密钥标签组下拉**：参数卡顶部直接列出「访问密钥」页的标签
  （`标签 · AKIA…末四位`，停用项标注）。切换后 Access Key、Secret、
  `s3://` 路径与下方客户端示例一起更新，不需要再去密钥页抄一遍。
- **Bucket 行**：下拉选择要连接的桶，带独立复制按钮；若所选密钥限定了桶范围，
  下拉只列它有权访问的桶，避免生成必然 403 的示例。
- **Secret Access Key 行**：默认打码，眼睛按钮可显示，复制按钮复制明文，
  与密钥页共用 `revealedSecrets` 状态。
- **「复制全部参数」**：一次拿到 Endpoint / Bucket / Region / Access Key /
  Secret Key / 签名版本 / 寻址方式，粘贴即用。
- **示例里的 `mybucket`** 自动替换成当前选中的桶，复制后不用手工改。
- **密钥页 → 连接配置**：每行新增入口按钮，跳转过去自动选中该标签
  （限定范围的密钥还会带上它的第一个桶）。
- 选择结果写入 sessionStorage，刷新后保持；选中的密钥被删除时回落到第一个
  启用项。显式选中已停用密钥时保留选中，并用横幅提示会认证失败。

### 验证

- jsdom 渲染真实 `app.js`：断言下拉项与标签一一对应、切换后 Secret/示例同步、
  范围过滤生效、复制按钮携带明文 Secret、跨页跳转后选中态正确、停用密钥
  警告出现。
- 原 `test-render.js`（docker / fnos 六路由）、`test-mount-picker.js`、
  `test-load-roots.js` 全部通过。

## v1.2.1 · 修复目录选择器把建桶弹窗一起关掉

新建存储桶时选「挂载目录 → 选择目录」，选完只看到一句"已选择目录"，
然后整个弹窗消失，桶名还没填。

**根因**：`modal()` 开头无条件 `closeModal()`（关掉所有弹层）。目录选择器
作为二级弹窗打开时，把底下的建桶弹窗一起关了——`input` 变成脱离 DOM 的
孤儿节点，回填也写到了无效元素上。

- `modal()` 增加 `stack` 选项，二级弹窗不关闭下层
- 目录选择器用 `stack: true` 打开
- 选中 / 手动输入 / 取消都只移除自己的 mask
- 全局 `data-modal-cancel` 处理只移除最近的一层，不再连坐

**验证**：jsdom 断言两层弹窗共存、选中后 input 仍在 DOM 且有值；
CDP 驱动真实 chromium 确认弹窗层级与回填。

## v1.2.0 · 运行参数可在后台修改

以前改 Region、日志级别、删除行为都要 SSH 上去编辑 `.env` 或
`docker-compose.yml` 再重启容器。现在这三项在「设置 → 服务参数」里直接改，
保存即生效。

### 新增

- **Region**（`settings.region`）——影响 S3 签名、`GetBucketLocation`
  与预签名链接。改完已按旧 region 配置的客户端需同步更新。
- **日志级别**（`settings.logLevel`）——`debug / info / warn / error`，
  用 `slog.LevelVar` 热切换，不重启。
- **目录桶删除行为**（`settings.deleteMode`）——`delete` / `trash`，
  直接推给 store 的 `SetDeleteMode`。
- 「设置 → 启动参数」只读区：端口、管理端监听、认证模式、数据目录、桶根目录。

### 设计要点

- **优先级 `DB > env > 默认`**：后台值非空即覆盖；**填空串表示清除覆盖**，
  控制权交回环境变量。两者语义不同，前端只在元素存在时提交字段，
  避免"漏传字段"被当成"清空"。
- **校验在落库之前**：region 只允许小写字母/数字/连字符，日志级别与删除模式
  走白名单。先写后校验会留下半成品配置，下次启动时把服务带进未知状态。
- **端口刻意不做成可编辑**。容器内进程无法修改宿主机的端口映射
  （`ports: "9100:9100"` 是 Docker daemon 的配置），后台改容器内监听端口
  会让管理端直接失联。启动参数一律只读 + 说明改哪里。
- `/api/settings` 拆成 `runtime`（可改，每个键都是 `{value, source}`）
  与 `startup`（只读标量）两个形状统一的对象。第一版把两者混在同一个
  `runtime` 里，Go 测试在反序列化时立刻暴露了形状不一致。

### 测试

`internal/admin/settings_test.go` 覆盖热生效（回调与 LevelVar 真的收到新值）、
非法值拒绝且不落库、空串回落到 env 三条路径。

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
