# oneoss · 单人对象存储

> 一个给个人 NAS 用的轻量 S3 兼容对象存储。**对象就是真实文件**——SMB 能看、文件管理器能翻、备份脚本能直接读。
>
> Fork 自 [Contribuv/fnos-oss](https://github.com/Contribuv/fnos-oss) v1.0.20，改造成 Docker 优先的独立项目。

[![Platform](https://img.shields.io/badge/platform-amd64%20%7C%20arm64-4d8dff)](#安装)
[![Go](https://img.shields.io/badge/go-1.25%2B-00add8?logo=go&logoColor=white)](#从源码构建)
[![Docker](https://img.shields.io/badge/docker-compose-2496ed?logo=docker&logoColor=white)](#快速开始docker-compose)
[![Image](https://img.shields.io/badge/image-16%20MB-2496ed)](#快速开始docker-compose)

---

## 为什么还要一个 S3

MinIO 这类方案把对象切成纠删码分片，落在磁盘上是一堆看不懂的目录。对个人 NAS 来说，这恰恰丢掉了最重要的东西：**你能不能用文件管理器找到自己的照片**。

oneoss 的做法是把存储桶直接绑到目录上：

```
S3 的 photos/2024/IMG_0001.jpg
  ⇅
磁盘上的 /buckets/photos/2024/IMG_0001.jpg
```

双向生效——S3 写入的文件在宿主机立刻可见，往目录里扔的文件 S3 立刻能列出来。没有同步、没有索引重建。

代价是没有副本、没有纠删码、没有多租户。这是刻意的取舍：**单人自用，一台机器，一个进程**。

---

## 快速开始（Docker Compose）

### 前置要求

```bash
docker --version          # 20.10+
docker compose version    # v2（不是老的 docker-compose）
```

### 1. 获取代码

```bash
git clone https://github.com/st1341815/oneoss.git
cd oneoss
```

不想用 git 也行——下载 `docker-compose.yml` 和 `.env.example` 两个文件即可，镜像从 GHCR 拉。

### 2. 配置 .env

```bash
cp .env.example .env
vi .env
```

最少改这三项：

```dotenv
# 管理端登录密码，至少 8 位。为空时容器拒绝启动。
OSS_ADMIN_PASSWORD=你的密码

# 对外地址：Endpoint 展示和分享链接都用它。
# 不填的话容器只会报自己的 172.x 内网地址，局域网其他设备打不开。
OSS_PUBLIC_ENDPOINT=http://192.168.1.10:9100

# 数据目录的属主。飞牛/群晖通常是 1000，群晖也可能是 1026。
# 用 `id 你的用户名` 查，或者先启动看报错再改。
PUID=1000
PGID=1000
```

可选：

```dotenv
# 预置 S3 密钥，省去首次启动后去文件里翻
OSS_AK=AKIAIOSFODNN7EXAMPLE
OSS_SK=wJalrXUtnFEMI/K7MDENG
```

### 3. 准备目录并启动

```bash
mkdir -p data buckets/photos buckets/backups
docker compose up -d
```

### 4. 验证

```bash
docker compose ps
# 期望：Up (healthy)，健康检查有 20 秒启动宽限期

curl -s http://127.0.0.1:9101/healthz    # ok
curl -s http://127.0.0.1:9100/__health   # {"ok":true}
```

容器起不来先看日志：

```bash
docker compose logs --tail 30
```

常见原因：`/data` 属主不对（改 PUID/PGID 或 `sudo chown -R 1000:1000 ./data`）、端口被占。

### 5. 登录管理端

管理端默认只绑 `127.0.0.1:9101`，从别的机器访问需要 SSH 隧道：

```bash
ssh -L 9101:127.0.0.1:9101 你的NAS
```

然后浏览器打开 `http://127.0.0.1:9101/`，用 `.env` 里的账号密码登录。

> 想内网直接访问，把 compose 里的 `"127.0.0.1:9101:9101"` 改成 `"9101:9101"`，再 `docker compose up -d`。
> **不要映射到公网**——表单登录是明文传输，公网必须走 HTTPS 反代。

### 6. 初始化

登录后按顺序做四件事：

1. **改密码**：「设置 → 管理端密码」。改完需重新登录，`.env` 里的 `OSS_ADMIN_PASSWORD` 从此不再生效。
2. **建存储桶**：「存储桶 → 新建」，存储位置选「挂载目录」，从 `/buckets` 下的子目录里挑。
3. **建访问密钥**：「访问密钥 → 新建」，客户端用这个连 S3。
4. **取连接参数**：「连接配置」顶部选中刚建好的密钥标签，Endpoint / Bucket / Access Key / Secret Access Key 都能单独复制，「复制全部参数」一次拿全；下方示例代码会按所选密钥和桶自动生成。

### 7. 常用运维命令

```bash
docker compose logs -f --tail 50      # 看日志
docker compose restart                # 重启
docker compose down                   # 停止并删除容器（数据保留）
docker compose down -v                # ⚠️ 连数据卷一起删，慎用

# 升级
docker compose pull && docker compose up -d

# 清理历史镜像（保留当前版本，先 --dry-run 看计划）
./scripts/prune-images.sh --dry-run
./scripts/prune-images.sh
```

### 8. compose 里改了什么

```yaml
ports:
  - "9100:9100"              # S3 API，给 rclone/boto3 用
  - "127.0.0.1:9101:9101"    # 管理端，只绑本机
volumes:
  - ./data:/data             # 元数据 + 内部存储，必须是本地盘
  - ./buckets:/buckets       # 目录桶，对象在这里就是普通文件
```

`/data` 不能放 NFS/SMB——bbolt 的 `flock` 在网络文件系统上不可靠，会静默损坏数据库。启动时会检测并拒绝。

完整运维说明（备份恢复、排错、迁移）见 [docs/docker.md](docs/docker.md)。

---

## 核心特性

| 能力 | 说明 |
|---|---|
| **目录即存储桶** | 绑定的目录里，对象键就是文件路径；外部改动 S3 立即可见 |
| **S3 协议兼容** | SigV4（Header + 预签名）、`aws-chunked` 流式上传、分块上传、Range、CopyObject、DeleteObjects、CORS |
| **表单登录** | 独立登录页 + HttpOnly Cookie 会话，不再是浏览器原生弹窗 |
| **密码管理** | bcrypt 哈希存库，界面可改；连续 5 次失败锁定 15 分钟 |
| **密钥作用域** | 访问密钥可限定到单个桶，可设只读 |
| **连接即取即用** | 连接配置页与密钥标签组同源：切换密钥即同步 Access Key / Secret / 示例；Endpoint、Bucket、Secret 一键复制，示例里的桶名随所选桶生成 |
| **流式打包** | 管理端一键把整个桶（或当前目录）打成 zip 下载，不占额外磁盘 |
| **单二进制** | 约 8 MB 静态编译，前端 embed 在二进制里，无 CDN、无构建链 |

镜像约 **16 MB**（alpine + 静态二进制），空载内存 **3 MB** 左右。

---

## 安装

### Docker（推荐）

见上面的[快速开始](#快速开始docker-compose)。完整运维说明（目录结构、备份恢复、排错）在 [docs/docker.md](docs/docker.md)。

### 飞牛 fnOS 应用包（可选）

项目仍保留 fpk 打包能力，可在飞牛 NAS 上作为原生应用安装：

```bash
# 需要 Go 1.25+ 与 fnpack 1.2.x
FNPACK=/usr/local/bin/fnpack ./build.sh
# 产物在 dist/：oneoss_<版本>_x86.fpk / oneoss_<版本>_arm.fpk
```

fpk 版的管理端由飞牛统一网关鉴权，不需要登录页；Docker 版走表单登录。一份代码两个发行，靠 `deployment` 字段自动切换文案与行为。

---

## 客户端接入

通用参数：

```
Endpoint        http://<NAS-IP>:9100
Access Key      <管理端创建>
Secret Key      <管理端创建>
Region          us-east-1
Signature       AWS Signature V4
Addressing      Path style（必须）
```

**rclone**

```ini
[oneoss]
type = s3
provider = Other
access_key_id = AKIA...
secret_access_key = ...
endpoint = http://192.168.1.10:9100
region = us-east-1
force_path_style = true
```

```bash
rclone lsd oneoss:
rclone copy ./photos oneoss:photos/2024
```

**AWS CLI**

```bash
export AWS_ACCESS_KEY_ID='AKIA...'
export AWS_SECRET_ACCESS_KEY='...'
export AWS_DEFAULT_REGION='us-east-1'
aws --endpoint-url http://192.168.1.10:9100 s3 ls
```

**boto3**

```python
import boto3
from botocore.client import Config

s3 = boto3.client(
    "s3",
    endpoint_url="http://192.168.1.10:9100",
    aws_access_key_id="AKIA...",
    aws_secret_access_key="...",
    region_name="us-east-1",
    config=Config(s3={"addressing_style": "path"}),
)
s3.put_object(Bucket="photos", Key="2024/IMG_0001.jpg", Body=open("IMG_0001.jpg", "rb"))
```

---

## 配置

全部通过环境变量，改完 `docker compose up -d` 生效。

| 变量 | 默认 | 说明 |
|---|---|---|
| `OSS_PORT` | `9100` | S3 API 端口 |
| `OSS_ADMIN_ADDR` | `0.0.0.0:9101` | 管理端监听；留空则只走 Unix Socket（fpk 版） |
| `OSS_ADMIN_AUTH` | `form` | `form` / `basic` / `token` / `gateway` |
| `OSS_ADMIN_USER` | `admin` | 登录用户名 |
| `OSS_ADMIN_PASSWORD` | — | **仅首次启动用于初始化**，之后改密码走界面 |
| `OSS_ADMIN_TOKEN` | — | `token` 模式用，≥32 位 |
| `OSS_SESSION_TTL_HOURS` | `12` | 表单会话绝对过期小时数 |
| `OSS_SESSION_IDLE_MINUTES` | `30` | 无操作多久后失效；`0` 关闭 |
| `OSS_REMEMBER_ME_DAYS` | `7` | 登录页「记住我」的持久天数 |
| `OSS_REAUTH_MINUTES` | `15` | 敏感操作要求重新登录的窗口；`0` 关闭 |
| `OSS_TRUSTED_PROXIES` | — | 允许提供 `X-Forwarded-*` 的代理 IP/CIDR，逗号分隔；loopback 默认受信 |
| `OSS_ADMIN_FORCE_SECURE` | `0` | 反代已终结 TLS 时强制给 Cookie 加 `Secure` |
| `OSS_CSP_FRAME_ANCESTORS` | `'self'` | CSP `frame-ancestors`，跨源 iframe 嵌入时显式放开 |
| `OSS_DATA_DIR` | `/data` | 元数据 + 内部存储 |
| `OSS_ROOTS` | `/buckets` | 可绑定目录的根，也是白名单 |
| `OSS_BOOTSTRAP_ACCESS_KEY` | — | 首次预置 AK（16–32 位大写字母/数字） |
| `OSS_BOOTSTRAP_SECRET_KEY` | — | 首次预置 SK |
| `OSS_PUBLIC_ENDPOINT` | — | 对外地址，Endpoint 展示与分享链接都用它 |
| `OSS_MAX_UPLOAD_SIZE` | `0` | 单对象上限，0 = 不限 |
| `OSS_ALLOW_NETWORK_FS` | `0` | 允许 `/data` 在网络文件系统上（危险） |
| `OSS_DELETE_MODE` | `delete` | `delete` / `trash`（移入 `.trash/<日期>/`） |
| `PUID` / `PGID` | `1000` | 容器运行身份，要对齐宿主目录属主 |

> **`OSS_PUBLIC_ENDPOINT` 建议必填**。容器探测到的永远是自己的 `172.x` 内网地址，局域网其他设备访问不了。详见 [docs/docker.md](docs/docker.md#为什么-endpoint-显示-172xxx)。

---

## 三条硬约束

1. **`/data` 必须是本地磁盘。** bbolt 依赖 `flock`，NFS/SMB 上语义不可靠，并发写会**静默损坏** `meta.db`。启动时会检测并拒绝。
2. **单实例。** bbolt 是单写者，同一数据卷不能起两个容器，第二个会在 10 秒后超时退出。
3. **删除对象 = 删除真实文件。** 没有回收站。需要可恢复就设 `OSS_DELETE_MODE=trash`，或在备份侧用 `rclone sync --backup-dir`。

---

## 数据与备份

```
./data/                  ← 必须本地盘
├── meta.db              bbolt：桶、对象索引、密钥、密码哈希、设置
├── objects/<bucket>/    内部存储（内容寻址）
├── uploads/             分块上传中间态
└── .bootstrap_secret    首次密钥（0600，读后删除）

./buckets/               ← 可任意挂载
└── photos/              一个目录 = 一个桶
```

备份方式：

```bash
# 元数据一致性快照（几百 KB，够恢复桶/密钥/索引）
curl -u admin:密码 'http://127.0.0.1:9101/api/backup?scope=meta' -o meta.db

# 全量（含内部存储的对象）
curl -u admin:密码 'http://127.0.0.1:9101/api/backup?scope=full' -o backup.tar.gz
```

目录桶里的文件不在备份包里——它们本来就是普通文件，用你自己的备份方案。

---

## 与上游的差异

完整变更见 [CHANGELOG.md](CHANGELOG.md)。主要改动：

**新增**
- Docker 支持（多阶段构建、compose、PUID/PGID、健康检查）
- 表单登录 + 修改密码 + 退出登录（替代浏览器 Basic 弹窗）
- 目录白名单、`/api/roots` 挂载点选择器
- 网络文件系统检测、`trash` 删除模式
- 界面显示版本号、按部署形态切换文案

**修复**
- CopyObject 源桶越权（限定桶的密钥可跨桶读取）
- CopyObject 键解码（`+` 被解成空格导致 `NoSuchKey`）
- `bytesTrimBOM` 的 BOM 判断恒为 false（BOM 从未被剥离）
- `OSS_PUBLIC_ENDPOINT` 从未生效（读了但没接线）
- 静态资源缓存版本号靠手改，发版后浏览器仍用旧 JS

---

## 已知限制

- 单节点，无副本、无纠删码
- 无对象版本控制、生命周期、对象锁、静态网站托管
- 桶策略只有 `private` / `public-read`
- 不内置 TLS
- 会话存内存，重启容器需重新登录
- 无多用户、无 IAM

---

## 从源码构建

```bash
# 需要 Go 1.25+
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X oneoss/internal/version.Version=1.2.4" \
  -o oneoss ./cmd/ossd

./oneoss --version
```

本地开发：

```bash
OSS_DEV=1 go run ./cmd/ossd --config ./oss.json
# 访问 http://127.0.0.1:9101/
```

测试：

```bash
go test ./...
# 前端（可选，需要 npm i jsdom）
node scripts/webui/test-mount-picker.js internal/webui/assets/app.js
```

---

## 许可证

上游 [Contribuv/fnos-oss](https://github.com/Contribuv/fnos-oss) **未附带 LICENSE 文件**。按默认规则，无许可证意味着保留所有权利。

本项目目前仅供个人自用。**在获得上游作者明确授权前，不应发布到公共镜像仓库或应用商店。**

如果你要基于本项目二次开发并分发，请先联系上游作者确认授权方式。
