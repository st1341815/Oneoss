# CHANGELOG

本项目的版本号与提交信息严格对应：每个改动都带版本号，不产生无版本的中间产物。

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
