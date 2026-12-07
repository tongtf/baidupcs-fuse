# 场景与参数配置指南

本文回答两个问题：**不同场景该怎样配置**、**每个参数为什么这样配**。
完整命令清单见 [`USAGE.md`](../USAGE.md)，开发/构建/实现约定见 [`DEVELOPMENT.md`](DEVELOPMENT.md)。

> Go flag 同时接受 `-flag` 与 `--flag`，本文统一写 `-flag`。
> 所有默认值以当前构建为准，可用 `bdfs mount --help` 查看。

---

## 1. 先确定三件事

| 问题 | 影响 |
|---|---|
| **只读还是读写？** | 默认只读、内核挂载 `ro`；`-enable-write` 才启用上传 |
| **账号类型与限速情况？** | 非 VIP 建议全局并发 1；VIP 可 4–10 |
| **机器资源（内存/磁盘/网络）？** | 决定块大小、内存缓存、磁盘缓存与超时 |

配置没有“一套最优值”：**先保守、再按观测值逐项放大**，比一次性给高并发更稳。

---

## 2. 配置来源与优先级

### 2.1 凭据优先级（高 → 低）

1. 命令行 `-bduss` / `-stoken`
2. `-env-file <文件>`（`KEY=VALUE`，不要加引号，支持注释/首尾空格）
3. `-bduss-file <文件>`（仅 BDUSS，单行）
4. 环境变量 `$BDFS_BDUSS` / `$BDFS_STOKEN`

> 自启/长期运行一律使用 `-env-file` 或 `-bduss-file`，不要把 BDUSS 写进命令行或服务模板。

### 2.2 缓存与账户

- `-cache-dir` 是**根目录**，实际数据在 `<cache-dir>/<account-key>/`。
- `-account-key` 默认由 BDUSS 派生；**不要随意改**，否则缓存、上传进度和 `recover` 清单会对不上。
- 同一 `<cache-dir>/<account-key>` 只允许一个挂载实例（flock）。需要多挂载点/多账号时，给每个实例独立的 `-cache-dir` 或 `-account-key`。

### 2.3 没有配置文件

`bdfs` 不读取 YAML/TOML 配置文件；配置就是 flags + env 文件。开机自启时把 flags 写进 service/plist，凭据放 env 文件。

---

## 3. 场景配方

每个配方给出：推荐命令、关键参数理由、验证方式、不要做什么。

### 3.1 只读日常浏览（非 VIP，推荐起点）

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -max-parallel 1 -per-file-sem 1 \
  -read-block-size 16777216 \
  -block-cache-size 268435456 \
  -disk-cache-size 10737418240
```

- 并发 1：避免触发限速；单文件默认串行。
- 16MB 块：小内存/普通带宽下减少单次等待。
- 256MB 内存缓存 + 10GB 磁盘缓存：足够浏览文档/照片。

验证：`ls`、`cat` 小文件、`df -h /mnt/bdpan`。

### 3.2 只读大文件 / 视频播放（VIP）

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -max-parallel 8 -per-file-sem 2 \
  -read-block-size 33554432 \
  -block-cache-size 1073741824 \
  -disk-cache-size 107374182400
```

- 32MB 块 + 单文件 2 并发：顺序读/拖拽播放更平滑。
- 1GB 内存缓存 + 100GB 磁盘缓存：减少重复回源。
- `per-file-sem > 1` 仅在该文件顺序读明显时启用；随机小读不要开。

验证：播放/拖动进度条，`bdfs status` 观察活跃 Range 与吞吐。

### 3.3 小文件读写 / 笔记 / 代码

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -enable-write \
  -max-parallel 2 -per-file-sem 1 \
  -max-upload-parallel 2 \
  -commit-timeout 30m
```

- `-enable-write` 必开；默认 `close` 同步等待上传。
- 保持 `-async-close=false`（默认）：close 返回前完成提交，失败返回 EIO。
- 小文件上传分片用默认 8MB 即可。

验证：`echo test > f && cat f && rm f`，再 `bdfs status` 确认无失败上传。

### 3.4 批量上传 / 备份

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -enable-write \
  -max-parallel 2 -per-file-sem 1 \
  -max-upload-parallel 4 \
  -upload-slice-size 8388608 \
  -commit-timeout 2h
```

- `max-upload-parallel` 是**单文件分片并发**；多个文件同时上传会叠加。
- 大文件（>4GB）分片会自动放大到分片数 ≤1024，通常不用手改 `-upload-slice-size`。
- `commit-timeout` 覆盖慢上行；超时后 staging 保留，可用 `bdfs recover` 重传。
- `-async-close=true` 只适合“可接受进程崩溃丢最后写入”的批量场景；关键数据保持默认 false。

验证：上传后重启挂载再 `cat` 核对；`bdfs status` 查看失败清单。

### 3.5 多文件并发 / 素材库

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -max-parallel 8 -per-file-sem 1 \
  -read-block-size 33554432 \
  -block-cache-size 1073741824 \
  -disk-cache-size 53687091200
```

- 全局并发提高，但单文件仍串行：多文件并行、单文件稳定。
- 素材库/图片/视频混合场景优先加磁盘缓存，减少重复下载。

验证：同时 `cp` 多个文件，观察 `bdfs status` 的活跃 fetch 数。

### 3.6 低内存 / NAS / 树莓派 / 小容器

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -max-parallel 1 -per-file-sem 1 \
  -read-block-size 4194304 \
  -block-cache-size 67108864 \
  -disk-cache-size 2147483648
```

- 4–8MB 块、64–128MB 内存缓存；避免大块 × 并发把内存打满。
- 磁盘缓存 2–5GB，并监控剩余空间。
- 不要设置 `-block-cache-size 0`（0=不限）或超大磁盘缓存。

验证：`free -m`、`df -h`，连续读大文件观察 RSS。

### 3.7 大内存 / 高带宽（VIP 桌面/服务器）

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -max-parallel 16 -per-file-sem 2 \
  -read-block-size 67108864 \
  -block-cache-size 2147483648 \
  -disk-cache-size 214748364800
```

- 64MB 块适合大文件顺序读；随机小读多时反而增大单次延迟。
- 磁盘缓存 50–200GB；`0` 表示不限，**不要在小磁盘上使用**。

验证：大文件 `cp` 吞吐、`bdfs status` 的活跃 fetch/速度。

### 3.8 弱网 / 高延迟 / 易限速

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -max-parallel 1 -per-file-sem 1 \
  -curl-timeout 120s -http-timeout 180s \
  -metadata-ttl 60s -dir-ttl 10m
```

- 降低并发，优先保证成功率和稳定性。
- 提高 curl/HTTP 超时，避免慢链路被误杀。
- TTL 适当增大，减少弱网下的元数据请求。

验证：`BDFS_DEBUG=1 bdfs mount ...` 观察重试；稳定后再逐步加并发。

### 3.9 需要快速看到网页端/其它客户端变更

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -metadata-ttl 10s -dir-ttl 30s \
  -dir-refresh-interval 5m
```

- `metadata-ttl` 控制 stat 新鲜度；`dir-ttl` 控制目录列表。
- 需要“立刻”看到时，执行 `bdfs refresh -path /目标目录`（挂载运行中有效）。
- TTL 越小，API 请求越多，越容易触发限速。

### 3.10 只映射子目录

```bash
bdfs mount -mount /mnt/docs -env-file ~/.bdfs.env -remote /我的文档
```

- `-remote` 必须是云端绝对路径；建议不带尾斜杠。
- 子目录挂载同样占用一个挂载实例锁。

### 3.11 多账号 / 多挂载点

```bash
# 账号 A
bdfs mount -mount /mnt/a -env-file ~/.bdfs.env.a -cache-dir ~/.cache/bdfs-a
# 账号 B
bdfs mount -mount /mnt/b -env-file ~/.bdfs.env.b -cache-dir ~/.cache/bdfs-b
```

- 不要两个实例共用同一 `-cache-dir` + `-account-key`（flock 会拒绝）。
- 可用 `-account-key` 显式命名，但一旦用于生产就不要改。

### 3.12 Core PCS 模式（实验性写）

```bash
# 只读：需要 STOKEN
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -use-core-pcs -max-parallel 2

# 实验性写：显式门禁
BDFS_ALLOW_CORE_WRITE=1 bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -use-core-pcs -enable-write -max-parallel 2
```

- 默认 pan-api 更稳；`-use-core-pcs` 需要 `-bduss` + `-stoken`。
- Core 写路径默认被门禁拦截；只有设置 `BDFS_ALLOW_CORE_WRITE=1` 才允许。
- 读写已做真实账号回归，但仍建议关键数据先用小文件验证。

### 3.13 开机自启（systemd / launchd）

Linux（systemd）：

```ini
ExecStart=/usr/local/bin/bdfs mount \
  -mount /mnt/bdpan -env-file /etc/bdfs.env \
  -max-parallel 2 -enable-write -commit-timeout 2h
TimeoutStopSec=1800
```

macOS（launchd）：见 [`INSTALL-macos.md`](../INSTALL-macos.md) 与 `launchd/com.baidupcs-fuse.plist`。

- 凭据只放 env 文件（0600），不要写进 unit/plist。
- 停止服务会先停止新写入、drain 在途提交再退出；`TimeoutStopSec` 要覆盖 `commit-timeout`。
- 关键数据不要用 `-async-close`。

### 3.14 容器 / Docker

- 必须暴露 `/dev/fuse`：`--device /dev/fuse`，通常还需要 `--cap-add SYS_ADMIN` 或 privileged。
- 挂载点与缓存目录放到持久卷；容器重建后 `recover` 才能找到 staging。
- 容器内通常只有一个用户；`-allow-other` 一般不需要。

### 3.15 上传失败恢复

```bash
# 先停止/卸载正在运行的挂载，避免实例锁冲突
bdfs status -cache-dir ~/.cache/baidupcs-fuse
bdfs recover -env-file ~/.bdfs.env -cache-dir ~/.cache/baidupcs-fuse
```

- `status` 不需要凭据，读本地进度/失败清单。
- `recover` 需要凭据，并对失败 staging 重新上传。
- 不要手工删除 `<cache-dir>/<account-key>/uploads/`，否则失败内容无法恢复。

---

## 4. 参数详解

### 4.1 凭据

| 参数 | 默认 | 说明 / 建议 |
|---|---|---|
| `-bduss` | 必填* | BDUSS；会进入 argv/历史，不推荐长期使用 |
| `-stoken` | 空 | STOKEN；Core PCS/部分接口需要。可留空走 pan-api |
| `-bduss-file` | 空 | 单行 BDUSS 文件；0600 |
| `-env-file` | 空 | `KEY=VALUE` 凭据文件；自启首选；刷新 STOKEN 时回写 |
| `-use-core-pcs` | false | 使用 Core PCS；需 BDUSS+STOKEN；写需 `BDFS_ALLOW_CORE_WRITE=1` |
| `-account-key` | BDUSS 派生 | 缓存/进度隔离键；生产环境一旦使用不要改 |

### 4.2 挂载与命名空间

| 参数 | 默认 | 说明 / 建议 |
|---|---|---|
| `-mount` | 必填 | 本地挂载点，必须已存在且当前用户可写 |
| `-remote` | `/` | 云端根路径；子目录用 `/我的文档` 这种绝对路径 |
| `-enable-write` | false | 开启写路径；关闭时内核挂载 `ro` |
| `-allow-other` | false | 允许其他用户访问；需 `/etc/fuse.conf` 的 `user_allow_other`，共享机器慎用 |
| `-cache-dir` | `~/.cache/baidupcs-fuse` | 缓存根；实际在 `<cache-dir>/<account-key>/` |

### 4.3 写入

| 参数 | 默认 | 说明 / 建议 |
|---|---|---|
| `-enable-write` | false | 必开才会挂载为可写 |
| `-async-close` | false | false=close 等待上传；true=后台提交，进程崩溃可能丢最后写入 |
| `-commit-timeout` | 30m | close/fsync 等上传上限；慢上行可调 1–2h；`0`=不限（谨慎） |
| `-upload-slice-size` | 8MB | 分片大小；>4GB 自动放大到 ≤1024 片，通常不用改 |
| `-max-upload-parallel` | 2 | 单文件分片并发；VIP 可 4–8；多文件同时传会叠加 |
| `-stoken-refresh` | 1h | STOKEN 刷新间隔；`0`=禁用 |

### 4.4 并发

| 参数 | 默认 | 说明 / 建议 |
|---|---|---|
| `-max-parallel` | 10 | 全局下载并发上限；非 VIP 建议 1，VIP 4–10 |
| `-per-file-sem` | 1 | 单文件并发块数；`>1` 才启用单文件并行，需配合 `-max-parallel` |
| `-max-upload-parallel` | 2 | 单文件上传并发；见 4.3 |

> 实际同时在跑的 Range 数受 `-max-parallel` 全局限制；`-per-file-sem` 只决定单个文件能占多少。不要把两者都拉满。

### 4.5 缓存

| 参数 | 默认 | 说明 / 建议 |
|---|---|---|
| `-read-block-size` | 32MB | 单次读缓存块；低内存 4–8MB，大文件 32–64MB，随机小读不要过大 |
| `-block-cache-size` | 512MB | 内存块缓存；`0`=不限，负数=禁用；低配 64–256MB |
| `-disk-cache-size` | 10GB | 磁盘缓存；`0`=不限；小磁盘不要用 0；低配 2–5GB |
| `-cache-dir` | 见 4.2 | 缓存根目录；放剩余空间充足的分区 |

### 4.6 TTL / 刷新

| 参数 | 默认 | 说明 / 建议 |
|---|---|---|
| `-metadata-ttl` | 30s | stat 缓存；外部改动频繁可 5–15s，代价是更多 API 请求 |
| `-dir-ttl` | 5m | 目录列表缓存；需要快速看到变更可 30s–1m |
| `-dlink-ttl` | 30m | 下载直链缓存；一般不用改；403/416 会自动刷新 |
| `-dir-refresh-interval` | 24h | 后台目录刷新；`0`=禁用；外部改动多可 5–30m |
| `-stoken-refresh` | 1h | STOKEN 自动刷新；`0`=禁用 |

### 4.7 网络与超时

| 参数 | 默认 | 说明 / 建议 |
|---|---|---|
| `-curl-timeout` | 60s | 单次 Range GET 超时；弱网/大块可 120s |
| `-http-timeout` | 120s | 元数据/普通 API 超时；弱网可 180s |
| `-commit-timeout` | 30m | 上传提交等待；见 4.3 |

### 4.8 子命令参数

| 命令 | 参数 | 说明 |
|---|---|---|
| `status` | `-cache-dir`、`-account-key` | 读缓存目录状态/上传进度；无需凭据 |
| `recover` | `-cache-dir`、`-account-key`、`-bduss`、`-bduss-file`、`-stoken`、`-env-file`、`-use-core-pcs` | 重传失败上传；需凭据；与运行中挂载互斥 |
| `refresh` | `-cache-dir`、`-account-key`、`-path` | 通过运行中挂载的 socket 刷新目录；`-path` 空=全部 |

### 4.9 环境变量

| 变量 | 说明 |
|---|---|
| `BDFS_BDUSS` / `BDFS_STOKEN` | 凭据回退（优先级最低） |
| `BDFS_DEBUG=1` | 输出调试/重试日志；诊断时临时使用 |
| `BDFS_ALLOW_CORE_WRITE=1` | 允许 `-use-core-pcs -enable-write`（实验性） |

---

## 5. 调优经验

1. **先降并发，再查缓存**：限速/超时优先 `-max-parallel 1`、`-per-file-sem 1`，不要先加大超时。
2. **块大小不是越大越好**：32MB 适合大文件；随机小读多时用 4–16MB，避免每次等整块。
3. **内存缓存 ≈ 块大小 × 并发峰值**：低内存设备把块和缓存一起降；`-block-cache-size 0` 是不限，不是禁用。
4. **磁盘缓存看剩余空间**：`-disk-cache-size 0` 也是不限；用 `df` 设一个安全上限。
5. **写关键数据保持同步 close**：`-async-close=false`；慢上行只加 `-commit-timeout`。
6. **TTL 是新鲜度与请求量的权衡**：`metadata-ttl`/`dir-ttl` 越小越新，越费 API；需要即时刷新用 `bdfs refresh`。
7. **自启先手动验证**：先用相同参数手动挂载、读写一次，再写进 systemd/launchd。

---

## 6. 配置校验与观测

```bash
bdfs mount --help                 # 当前构建的默认值
bdfs status -cache-dir <root>     # 活跃 fetch、上传进度、失败清单
df -h <挂载点>                     # 容量/配额
mount | grep <挂载点>              # 确认 ro / rw
journalctl -u bdfs -f             # systemd 日志
dmesg | tail                      # 内核 FUSE 错误
BDFS_DEBUG=1 bdfs mount ...       # 临时调试，不用于长期服务
```

只读/写入冒烟：

```bash
ls <挂载点>
cat <挂载点>/<小文件>
printf 'test\n' > <挂载点>/bdfs-test.txt && cat <挂载点>/bdfs-test.txt && rm <挂载点>/bdfs-test.txt
```

---

## 7. 常见错误配置

| 配置 | 问题 |
|---|---|
| 非 VIP `-max-parallel 10` | 容易触发限速/403/超时 |
| `-per-file-sem 4` + 大块 + 低内存 | 内存峰值高、OOM 风险 |
| `-disk-cache-size 0` 在小分区 | 缓存无限增长占满磁盘 |
| 关键数据 `-async-close=true` | 进程崩溃可能丢最后写入 |
| 自启把 BDUSS 写进 unit/plist | 凭据出现在进程参数/配置中 |
| 两个实例共用同一 `-cache-dir` | flock 拒绝或缓存串数据 |
| `-use-core-pcs` 不带 STOKEN | 多数 PCS 接口失败 |
| 挂载点不存在/当前用户无写权限 | mount 失败或后续写入失败 |

---

## 8. 推荐模板

### 只读（通用）

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -max-parallel 1 -per-file-sem 1 \
  -read-block-size 16777216 -block-cache-size 268435456 -disk-cache-size 10737418240
```

### 读写（关键数据）

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -enable-write -max-parallel 2 -per-file-sem 1 \
  -max-upload-parallel 2 -commit-timeout 2h
```

### 高性能（VIP）

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -max-parallel 8 -per-file-sem 2 \
  -read-block-size 33554432 -block-cache-size 1073741824 -disk-cache-size 107374182400
```

### 低资源（NAS/树莓派）

```bash
bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env \
  -max-parallel 1 -per-file-sem 1 \
  -read-block-size 4194304 -block-cache-size 67108864 -disk-cache-size 2147483648
```
