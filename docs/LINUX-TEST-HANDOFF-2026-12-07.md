# Linux 测试交接文档（2026-12-07）

## 0. TL;DR

- 代码整改已完成并提交到 `master`，当前 9 个修复提交 + 审计/任务文档。
- 本机（macOS 26.7.3 / M4）已完成单元测试、`-race`、构建、脚本语法验证。
- macOS 实机 FUSE 卡在 **macFUSE kext 未加载 / 无 GUI 用户审批**；已决定切换到 Linux 继续功能验证。
- 接手后优先完成：**Linux FUSE 只读冒烟 → 写入冒烟 → SIGTERM/卸载 → 子目录 `df` → e2e**。
- V-06（macOS 安装/launchd）在 Linux 上无法验证，继续保持 `BLOCKED`，需后续用 macOS 实机/self-hosted runner。

---

## 1. 仓库状态

- 仓库：`baidupcs-fuse`
- 分支：`master`
- 最近提交：

```text
474a836 chore(license): 恢复 Apache-2.0 原文并新增 NOTICE
2026e63 fix(ops): 安装/systemd/e2e/CI 与 parallelprobe 加固
f91b3d4 fix(cli): Core 写门禁、SIGTERM 卸载、recover 与默认配置
cb4e0b5 fix(fuse): 只读门禁、Getattr、rename/commit、POSIX 与缓存一致性
adec702 fix(adapter): 截断零填充、rename 路径锁、恢复记录与统计
e0b7844 fix(core-pcs): 秒传未命中、multipart 上传、签名与 Cookie
8812e23 fix(download): 凭据移出 argv、信号量公平性与 200/206 校验
b3ee898 fix(cache): 块大小键、加载淘汰、根前缀失效与顺序读判定
247192f docs: 增加 2026-12 全量审计报告与修复任务清单
```

- 审计报告：[`AUDIT-2026-12-06.md`](../AUDIT-2026-12-06.md)
- 修复任务：[`docs/FIX-TASKS-2026-12.md`](FIX-TASKS-2026-12.md)
- 当前任务状态：44 个 `DONE`，9 个 `DONE*`，0 个 `TODO`；V-01~V-08 环境验证仍为 `BLOCKED`。

---

## 2. 已在 macOS 完成的验证

| 检查 | 结果 |
|---|---|
| `go build ./...` | 通过 |
| `go test ./... -race -count=1` | 9 个包全部通过 |
| `go vet ./...` | 无输出 |
| `gofmt -l .` | 无输出 |
| `bash -n scripts/*.sh` | 通过 |
| `plutil -lint launchd/*.plist` | 通过 |
| CI YAML 解析 | 通过 |
| 每个提交单独 `go test ./...` | 9 个提交全部通过（临时 clone 验证） |

> 单元/回归测试不能替代真实挂载；Linux 接手后的重点是 FUSE 集成验证。

---

## 3. 为什么切换到 Linux

当前 Mac mini 状态：

- macOS 26.7.3 / Apple M4 / SIP enabled
- macFUSE 5.5.0 已安装，但：
  - `macfuse kernel-extension check` → `Kernel extension not loaded`
  - `kextstat | grep macfuse` → 无
  - `/dev/fuse` → 不存在
  - `bdfs mount` 测试 → 未挂载，进程挂起（已清理）
- FSKit 扩展已注册（`io.macfuse.app.fsmodule.macfuse`），但 go-fuse 走 `mount_macfuse`/FUSE 设备路径，当前仍不可用。
- 当前没有 GUI 用户登录：
  - `console user: root`
  - `loginwindow` 运行中
  - Screen Sharing 报 `serverUnableToReadScreen`（无法读取登录窗口/无桌面会话）
- 因此无法通过 SSH 完成 kext 的用户审批，也无法稳定使用 VNC 进行 GUI 审批。

Linux 的 FUSE 是内核内置能力，不需要 Apple 的 kext/系统扩展审批，适合继续做集成测试。

---

## 4. Linux 环境要求

推荐：

- Ubuntu 22.04 / 24.04（物理机、VM 或支持 `/dev/fuse` 的容器）
- Go 1.23+
- `fuse3`（提供 `fusermount3`）
- `curl`
- `git`
- 可选：`jq`、`fio`、`strace`、`nginx`、`mitmproxy`

### 4.1 安装

```bash
sudo apt update
sudo apt install -y fuse3 curl git build-essential jq
```

检查：

```bash
go version
test -e /dev/fuse && echo "/dev/fuse ok" || echo "/dev/fuse missing"
command -v fusermount3
ls -l "$(command -v fusermount3)"
```

`fusermount3` 应为 setuid root：

```text
-rwsr-xr-x 1 root root ... /usr/bin/fusermount3
```

如果 `/dev/fuse` 不存在：

```bash
sudo modprobe fuse
ls -l /dev/fuse
```

容器/CI 中如果仍没有 `/dev/fuse`，需要：

- 使用 VM 而不是普通容器；或
- `docker run --privileged --device /dev/fuse ...`；或
- 使用 self-hosted Linux runner。

### 4.2 构建

```bash
git clone <repo> baidupcs-fuse
cd baidupcs-fuse
go build -o bdfs ./cmd/bdfs/
```

交叉构建检查：

```bash
GOOS=linux GOARCH=amd64 go build -o /dev/null ./cmd/bdfs/
GOOS=linux GOARCH=arm64 go build -o /dev/null ./cmd/bdfs/
```

---

## 5. 凭据准备

使用**专用测试账号**，不要用主账号。

```bash
umask 077
cat > ~/.bdfs.env <<'EOF'
BDUSS=<TEST_ACCOUNT_BDUSS>
STOKEN=<TEST_ACCOUNT_STOKEN>
EOF
chmod 600 ~/.bdfs.env
```

检查：

```bash
stat -c '%a %n' ~/.bdfs.env   # 应为 600
```

约定：

- 一律使用 `-env-file ~/.bdfs.env`，不要把 BDUSS/STOKEN 放到命令行；
- 不要把凭据写入仓库、日志、CI 输出；
- 测试账号只保留一个测试目录，便于清理。

---

## 6. 只读冒烟

```bash
mkdir -p /mnt/bdpan ~/.cache/bdfs
./bdfs mount -mount /mnt/bdpan -env-file ~/.bdfs.env -cache-dir ~/.cache/bdfs &
PID=$!

for i in $(seq 1 30); do
  mountpoint -q /mnt/bdpan && break
  sleep 1
done

mountpoint -q /mnt/bdpan || { echo "mount failed"; tail -50 /var/log/syslog 2>/dev/null; exit 1; }

ls -la /mnt/bdpan
df -h /mnt/bdpan
find /mnt/bdpan -maxdepth 1 -type f | head -5
```

读文件：

```bash
FILE=$(find /mnt/bdpan -maxdepth 1 -type f | head -1)
[ -n "$FILE" ] && cat "$FILE" | head -20
```

卸载：

```bash
kill -TERM "$PID"
wait "$PID" || true
mountpoint -q /mnt/bdpan && { echo "still mounted"; fusermount3 -u /mnt/bdpan; } || echo "unmounted"
```

### 验收

- 能列出目录；
- 能读取文件；
- `df` 有非零容量；
- `kill -TERM` 后挂载点消失；
- 无 `Transport endpoint is not connected` 残留。

---

## 7. 写入冒烟

```bash
mkdir -p /mnt/bdpan-rw ~/.cache/bdfs-rw
./bdfs mount -mount /mnt/bdpan-rw -env-file ~/.bdfs.env -cache-dir ~/.cache/bdfs-rw -enable-write &
PID=$!
for i in $(seq 1 30); do mountpoint -q /mnt/bdpan-rw && break; sleep 1; done

NAME="linux-test-$(date +%s).txt"
printf 'hello from linux\n' > "/mnt/bdpan-rw/$NAME"
cat "/mnt/bdpan-rw/$NAME"

# 覆盖写
printf 'overwrite\n' > "/mnt/bdpan-rw/$NAME"
cat "/mnt/bdpan-rw/$NAME"

# 空文件
: > "/mnt/bdpan-rw/empty-$NAME"

# truncate
truncate -s 0 "/mnt/bdpan-rw/$NAME"
truncate -s 8 "/mnt/bdpan-rw/$NAME"

rm -f "/mnt/bdpan-rw/$NAME" "/mnt/bdpan-rw/empty-$NAME"

kill -TERM "$PID"
wait "$PID" || true
```

### 验收

- close 后远端可见文件；
- 覆盖写、空文件、truncate 后内容/大小正确；
- 删除后远端消失；
- 无 EIO/EBUSY。

---

## 8. Core PCS 写入（可选，消耗测试账号）

> 当前 `-use-core-pcs` 写路径默认被门禁拦截；需要显式设置 `BDFS_ALLOW_CORE_WRITE=1`。

```bash
BDFS_ALLOW_CORE_WRITE=1 ./bdfs mount \
  -mount /mnt/bdpan-core \
  -env-file ~/.bdfs.env \
  -cache-dir ~/.cache/bdfs-core \
  -use-core-pcs \
  -enable-write &
```

测试：

```bash
printf 'core small\n' > /mnt/bdpan-core/core-small.txt
dd if=/dev/urandom of=/mnt/bdpan-core/core-20m.bin bs=1M count=20
cat /mnt/bdpan-core/core-small.txt
rm -f /mnt/bdpan-core/core-small.txt /mnt/bdpan-core/core-20m.bin
```

### 验收

- 小文件、覆盖、空文件成功落远端；
- 20MB 分片上传成功；
- 不再出现“close 成功但远端没有文件”；
- 失败时 `bdfs recover` 可恢复。

---

## 9. 必做环境验证（Linux 可覆盖项）

### V-01 SIGTERM/服务重启不残留

```bash
# 挂载后执行一次读/写
kill -TERM "$(pgrep -f 'bdfs mount')"
sleep 2
mountpoint -q /mnt/bdpan && echo FAIL || echo PASS
mount | grep bdpan || true
```

系统服务方式（如使用 systemd）：

```bash
sudo systemctl start bdfs
sudo systemctl stop bdfs
sudo systemctl restart bdfs
mountpoint -q /mnt/bdpan
```

验收：停止/重启后挂载点消失，无残留 `/mnt/bdpan` FUSE 连接；在途上传完成或进入 failed 清单。

### V-02 Core PCS 真实写入

见第 8 节。验收：远端 stat 与本地内容/大小一致。

### V-03 子目录 `df`

```bash
df -h /mnt/bdpan /mnt/bdpan/<子目录>
stat -f -c '%b %f %a %S' /mnt/bdpan /mnt/bdpan/<子目录>
```

验收：子目录与根 Blocks/Bfree 一致且非 0。

### V-04 64/128GB 分片边界

```bash
truncate -s 64G /tmp/64g.img
time cp /tmp/64g.img /mnt/bdpan-rw/64g.img
rm -f /mnt/bdpan-rw/64g.img
```

> 需要测试账号配额和足够带宽；如果成本太高，改为记录“未执行”并保留风险。

验收：分片数 ≤1024，precreate/merge 成功；或代码明确拒绝并给出可操作错误。

### V-05 CDN 200/206

优先跑单测：

```bash
go test ./download -run 'TestFetchRange_' -v
```

人工 mock：

- 正常 206 + 正确 `Content-Range`；
- 强制 200 整包；
- 200 超过 64MiB；
- 206 缺失/错误 `Content-Range`；
- 403/416。

验收：错误响应不被缓存，200 超限失败，错误区间返回 `ErrContentRangeMismatch`。

### V-06 macOS 安装/launchd

**Linux 无法验证**。继续保持 `BLOCKED`，后续用 macOS 实机或 self-hosted macOS runner。

### V-07 CI 门禁

- 推送分支/PR；
- 检查 workflow：Action SHA、timeout、单次 `-race -cover`、全包覆盖率、macOS cache path；
- 临时降低某包覆盖率，确认门禁失败。

### V-08 e2e 大目录

```bash
BDFS_ENV_FILE=~/.bdfs.env ./scripts/e2e-test.sh
```

验收：正常 exit 0；模拟挂载失败 exit 1；大目录（>5 条，最好 1 万+）下不因 `ls | head`/pipefail 中断。

---

## 10. 额外必测项

### 10.1 崩溃恢复

```bash
# 挂载并上传大文件，中途 kill -9
kill -9 "$(pgrep -f 'bdfs mount')"

# 重新挂载前/后执行
./bdfs recover -env-file ~/.bdfs.env -cache-dir ~/.cache/bdfs
```

验收：不把半截文件当完整文件上传；manifest/staging 一致；恢复后内容正确。

### 10.2 并发/压力

- 8 个读句柄 + 1 个写句柄；
- rename 与 close/commit 并发 1000 次；
- append/truncate 反复 shrink/grow；
- `go test ./... -race`。

验收：无双文件、无数据回退、无 EBUSY、无死锁。

### 10.3 安全

```bash
ps auxww | grep -i 'BDUSS\|STOKEN' | grep -v grep   # 应为空
stat -c '%a' ~/.bdfs.env                              # 600
find ~/.cache/bdfs -maxdepth 1 -printf '%m %p\n'      # 目录 700，文件 600
```

验收：凭据不出现在进程/日志/plist；缓存权限正确。

### 10.4 覆盖率

```bash
go test ./... -covermode=atomic -coverprofile=coverage.out
go tool cover -func=coverage.out | tail -1
```

目标：每个包 ≥80%。

### 10.5 升级/回滚

- 用旧版本 cache/manifest 启动新版本，确认旧块/旧 manifest 被安全淘汰或重建；
- 回滚到上一版本二进制，确认缓存格式不会被破坏。

---

## 11. Linux FUSE 常见问题

| 现象 | 处理 |
|---|---|
| `/dev/fuse` 不存在 | `sudo modprobe fuse`；容器需 `--device /dev/fuse` / privileged / VM |
| `fusermount3` 权限错误 | 重装 `fuse3`；确认 setuid root |
| `Transport endpoint is not connected` | `fusermount3 -u -z /mnt/bdpan` 或 `umount -l` |
| 挂载后访问 EIO | 查看 `journalctl -f`、`BDFS_DEBUG=1` 日志、`dmesg` |
| `allow_other` 失败 | `/etc/fuse.conf` 加 `user_allow_other`，并确认权限 |
| 容器内权限不足 | 用 VM 或 privileged 容器；不要在生产容器里跑 FUSE |

---

## 12. 已知残余/设计取舍

- FIX-55：`QuotaInfo` 失败仍返回 5TiB 默认值；`classifyErr` 保持透传。
- FIX-56：下载统计按路径聚合，极端并发同名句柄共享计数（已加 refcount）。
- FIX-52：`stoken-refresh` 仍保留独立默认值。
- Core PCS 写默认关闭，需要 `BDFS_ALLOW_CORE_WRITE=1`；真机验证前不要对外宣传可用。
- V-06（macOS 安装/launchd）仍为 `BLOCKED`。

---

## 13. 交接检查清单

- [ ] Linux 环境 `/dev/fuse` + `fusermount3` 可用
- [ ] 测试账号 `~/.bdfs.env` 0600
- [ ] 只读挂载/读文件/df 通过
- [ ] 写入/覆盖/空文件/truncate 通过
- [ ] SIGTERM 卸载无残留
- [ ] V-02 Core PCS（如账号支持）
- [ ] V-03 子目录 df
- [ ] V-08 e2e 正常/失败路径
- [ ] 崩溃恢复 + 并发压力
- [ ] 安全与覆盖率检查
- [ ] 在 `docs/FIX-TASKS-2026-12.md` 回填 V-01/V-02/V-03/V-04/V-05/V-07/V-08 结果
- [ ] V-06 保持 BLOCKED 并写明原因

---

## 14. 记录模板

```text
测试日期：
环境：Linux <distro> / kernel <ver> / fuse3 <ver> / Go <ver>
提交：<git rev-parse HEAD>
账号：<测试账号标识，不记录 BDUSS>
结果：
- 只读：PASS/FAIL
- 写入：PASS/FAIL
- SIGTERM：PASS/FAIL
- Core PCS：PASS/FAIL/SKIP
- 子目录 df：PASS/FAIL
- e2e：PASS/FAIL
- 崩溃恢复：PASS/FAIL
备注/日志路径：
```
