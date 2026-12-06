# oneoss Docker 部署与运维

面向单人自用：一台 NAS、一个容器、两个端口。

---

## 1. 快速开始

```bash
# 1. 准备
git clone <repo> oneoss && cd oneoss
cp .env.example .env
vi .env                      # 至少改 OSS_ADMIN_PASSWORD（≥8 位）

# 2. 起服务
docker compose up -d

# 3. 取 S3 密钥（首次启动生成）
docker compose exec oneoss cat /data/.bootstrap_secret

# 4. 打开管理端
#    默认只绑 127.0.0.1:9101，用 SSH 隧道：
ssh -L 9101:127.0.0.1:9101 nas
#    然后浏览器访问 http://127.0.0.1:9101/
```

想内网直接访问管理端，把 compose 里的端口改成 `"9101:9101"`。**不要映射到公网。**

---

## 2. 目录结构

```
./data/                     ← 卷 1：必须本地磁盘
├── meta.db                 bbolt：桶、对象索引、密钥、设置
├── objects/<bucket>/…      内部桶的内容寻址 blob
├── uploads/                分段上传中间态
├── tmp/                    上传临时文件
└── .bootstrap_secret       首次密钥（0600，读后删除）

./buckets/                  ← 卷 2：可任意挂载
├── photos/                 一个目录 = 一个桶的 rootPath
└── backups/
```

`/buckets` 下的对象**就是普通文件**——SMB、文件管理器、`rsync` 都能直接读写，不需要任何客户端。这是 oneoss 相对 MinIO 的核心差异。

---

## 3. 三条硬约束

### ① `/data` 必须是本地磁盘

bbolt 依赖 `flock`，NFS/SMB 上的 flock 语义不可靠，**并发写会静默损坏 `meta.db`**。这类损坏不会当场报错，等发现时数据已经读不出来了。

启动时会检测，遇到网络文件系统直接拒绝：

```
ERROR 数据目录不可用：数据目录 /data 位于 NFS 上：bbolt 的 flock 在此类文件系统上不可靠…
```

确实要用（不推荐），设 `OSS_ALLOW_NETWORK_FS=1`。

`/buckets` 挂网络盘是**允许**的（只警告），因为"在 SMB 里能看见文件"本来就是它的用法。

### ② 单实例

bbolt 是单写者，同一个数据卷不能起两个容器。第二个实例会在 10 秒后退出：

```
ERROR open data store error=timeout
```

要做只读副本，用 `rclone sync` 到另一台机器。

### ③ 目录桶删除 = 真删文件

没有回收站。`DELETE` 对象就是 `os.Remove` 宿主上的文件。

- 备份侧用 `rclone sync --backup-dir` 保留历史
- 或者把桶策略设成 `private` 并只给只读密钥

---

## 4. 配置项

全部通过环境变量配置，改完 `docker compose up -d` 生效。

| 变量 | 默认 | 说明 |
|---|---|---|
| `OSS_PORT` | `9100` | S3 API 端口 |
| `OSS_ADMIN_ADDR` | `0.0.0.0:9101` | 管理端监听；留空则只走 Unix Socket（fpk 版） |
| `OSS_ADMIN_AUTH` | `basic` | `basic` / `token` / `gateway` |
| `OSS_ADMIN_USER` | `admin` | Basic 用户名 |
| `OSS_ADMIN_PASSWORD` | — | **必填，≥8 位**，为空拒绝启动 |
| `OSS_ADMIN_TOKEN` | — | `token` 模式，≥32 位 |
| `OSS_SESSION_TTL_HOURS` | `12` | 表单会话绝对过期小时数 |
| `OSS_SESSION_IDLE_MINUTES` | `30` | 无操作多久后失效；`0` 关闭 |
| `OSS_REMEMBER_ME_DAYS` | `7` | 登录页「记住我」的持久天数 |
| `OSS_REAUTH_MINUTES` | `15` | 敏感操作要求重新登录的窗口；`0` 关闭 |
| `OSS_TRUSTED_PROXIES` | — | 允许提供 `X-Forwarded-*` 的代理 IP/CIDR，逗号分隔；loopback 默认受信 |
| `OSS_ADMIN_FORCE_SECURE` | `0` | 反代已终结 TLS 时强制给 Cookie 加 `Secure` |
| `OSS_CSP_FRAME_ANCESTORS` | `'self'` | CSP `frame-ancestors`，跨源 iframe 嵌入时显式放开 |
| `OSS_DATA_DIR` | `/data` | 元数据 + 内部桶 |
| `OSS_ROOTS` | `/buckets` | 可绑定目录的根，也是白名单 |
| `OSS_ROOT_ALLOW` | — | 白名单，逗号分隔；默认等于 `OSS_ROOTS` |
| `OSS_BOOTSTRAP_ACCESS_KEY` | — | 首次预置 AK（16–32 位大写字母/数字） |
| `OSS_BOOTSTRAP_SECRET_KEY` | — | 首次预置 SK（≥16 位） |
| `OSS_PUBLIC_ENDPOINT` | — | 公网/反代地址，分享链接用它 |
| `OSS_MAX_UPLOAD_SIZE` | `0` | 单对象上限，0 = 不限 |
| `OSS_ALLOW_NETWORK_FS` | `0` | 允许 `/data` 在网络文件系统上（危险） |
| `OSS_DELETE_MODE` | `delete` | `delete` / `trash` |
| `PUID` / `PGID` | `1000` | 容器运行身份，要对齐宿主目录属主 |
| `TZ` | `Asia/Shanghai` | 时区 |

**推荐用 env 预置密钥**，这样不会产生 `.bootstrap_secret`：

```dotenv
OSS_AK=AKIAIOSFODNN7EXAMPLE
OSS_SK=wJalrXUtnFEMI/K7MDENG
```

---

## 5. 客户端接入

```
Endpoint        http://<NAS-IP>:9100
Access Key      <上面读到的 AK>
Secret Key      <上面读到的 SK>
Region          us-east-1
Signature       AWS Signature V4
Addressing      Path style（必须）
```

rclone：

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

---

## 6. 备份与恢复

| 方式 | 命令 | 说明 |
|---|---|---|
| 元数据快照 | `curl -u admin:pw 'http://127.0.0.1:9101/api/backup?scope=meta' -o meta.db` | bbolt 一致性快照，几百 KB |
| 全量（含内部桶） | `curl -u admin:pw '...?scope=full' -o backup.tar.gz` | 目录桶不包含在内（文件本来就在宿主上） |
| 目录桶 | 用你自己的备份方案 | 就是普通目录 |

恢复：

```bash
docker compose down
sudo tar -C ./data -xzf backup.tar.gz
sudo chown -R 1000:1000 ./data
docker compose up -d
```

---

## 7. 从 fpk 版迁移

`meta.db` 里的 `rootPath` 记录的是**旧机器的绝对路径**，换环境后需要重指向（只改指向，不动文件）。

```bash
# 旧机
sudo tar -C /vol1/@appdata/oneoss -czf /tmp/oneoss-data.tgz data

# 新机
docker compose down
sudo tar -C ./data -xzf /tmp/oneoss-data.tgz --strip-components=1
sudo chown -R 1000:1000 ./data
docker compose up -d
```

然后进管理端，把每个目录桶的「存储位置」改成 `/buckets/xxx`。

---

## 8. 排错

| 现象 | 原因 | 解法 |
|---|---|---|
| 容器 `unhealthy` 但服务正常 | `/healthz` 被认证拦了 | 这是 bug，报 issue（healthz 必须在白名单里） |
| `permission denied` 打不开 `/data` | PUID 与宿主目录属主不一致 | `chown -R $PUID:$PGID ./data` |
| `open data store error=timeout` | 同卷跑了两个实例 | `docker ps` 找重复容器 |
| 页面白屏、控制台一堆 404 | base href 与网关前缀不一致 | `docker compose exec oneoss wget -qO- localhost:9101/ \| grep base` |
| 读不到 `.bootstrap_secret` | 文件是 0600，属主是容器内用户 | `docker compose exec oneoss cat /data/.bootstrap_secret` |
| 目录桶写入后宿主看不到 | 绑的不是 `/buckets` 下的路径 | 管理端看桶的「存储位置」 |
| 浏览器不弹登录框 | 缺少 `WWW-Authenticate` | `curl -sI :9101/api/keys \| grep -i www-auth` |
| Endpoint 显示 `172.x.x.x` | 容器只知道自己 veth 地址，端口映射对它不可见 | 设 `OSS_PUBLIC_ENDPOINT`，见下方 |

### 为什么 Endpoint 显示 `172.x.x.x`

管理端的 Endpoint 和分享链接里出现 `172.25.0.2` 这类地址，是容器网络栈的必然结果——**不是端口映射没做对**。

```
你的电脑 192.168.1.100
   ↓  请求发往 192.168.1.10:9100
宿主内核 iptables DNAT          ← 这一步容器看不见
   ↓  目标改写成 172.25.0.2:9100
容器 eth0 收到包
```

端口映射是宿主机内核做的地址改写，对容器内的进程完全不可见。容器里任何"探测我自己是什么地址"的代码（`net.Dial` 拿出口 IP、遍历网卡）都只能得到自己的 veth 地址。**映射是给别人看的，容器自己看不见。**

所以这是两件独立的事：

| | 解决什么 | 谁负责 |
|---|---|---|
| 端口映射 | 外面的包能不能进来 | 宿主机 iptables |
| 地址探测 | 服务告诉别人自己叫什么 | 应用自己 |

自检三步：

```bash
# 1) 映射存在
docker port oneoss
# 9100/tcp -> 0.0.0.0:9100

# 2) 外部能连（换成你的宿主 IP）
curl -s -o /dev/null -w '%{http_code}\n' http://192.168.1.10:9100/__health
# 200

# 3) 但容器里看到的仍是内网地址
docker exec oneoss sh -c 'ip route get 8.8.8.8 | head -1'
# 8.8.8.8 via 172.25.0.1 dev eth0  src 172.25.0.2
```

**解法**：显式告诉服务它的对外地址。

```dotenv
# .env
OSS_PUBLIC_ENDPOINT=http://192.168.1.10:9100
```

设置后，无论从浏览器、SSH 隧道还是 curl 访问管理端，Endpoint 与分享链接都会使用这个地址；公网反代场景填 `https://s3.example.com`。

不配这一项时，1.0.3+ 会优先用浏览器请求的 Host 推断（内网直连可自动正确），但从 `127.0.0.1` 访问（SSH 隧道）只能回落到容器网卡地址——**用隧道的话务必配**。

看日志：

```bash
docker compose logs -f --tail 50
```

---

## 9. 安全提示

1. **管理端不要映射到公网**。Basic Auth 是明文传输，内网 + SSH 隧道是正解。
2. **S3 端口不经登录校验**，只有 SigV4。公网访问必须经反代 + HTTPS + IP 限制。
3. **`.bootstrap_secret` 读完就删**：`docker compose exec oneoss rm /data/.bootstrap_secret`
4. **不要用 `OSS_DEV=1`**。它在容器内会被直接拒绝启动——这个开关会跳过所有认证。
5. 密码至少 8 位。服务端只做长度校验，强度靠你自己。

---

## 10. 升级

```bash
docker compose pull          # 或重新 build
docker compose up -d
```

升级前建议先做一次 `scope=meta` 备份。`meta.db` 的 schema 在 1.x 内保持兼容。
