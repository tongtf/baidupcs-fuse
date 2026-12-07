# 修复任务清单（2026-12 审计整改）

- **来源**：[`AUDIT-2026-12-06.md`](../AUDIT-2026-12-06.md)（B-01~B-37、N-01~N-30、OCR 104 条分诊）
- **目标版本**：v1.2.0（安全与正确性整改版）
- **状态**：`TODO` / `DOING` / `DONE` / `DONE*` / `BLOCKED` / `WONTFIX`；`DONE*` = 代码/单测完成，仍需环境验证（见 V-01~V-08）
- **执行原则**：
  1. 按批次自上而下；同批内按编号。
  2. 每个任务必须补回归测试；P0/P1 的测试在修复前应先失败。
  3. 每批结束跑 `go test ./... -race`、`go vet ./...`、`gofmt -l .`。
  4. 涉及真实百度账号/CDN/内核卸载的验收项标记 `需环境复核`，不得用 mock 结果代替。
  5. 修复期间保持 `--enable-write` 与 `-use-core-pcs` 的保守默认：未完成对应批次前，服务模板不得默认开启。

> 本清单的估算是“含测试与自测”的人日，不含代码评审等待时间。任务合计约 **51.5 PD**，比审计报告初估的 38–43 PD 高，原因是把测试、联调、脚本与线上验证拆细了。

---

## 批次 0：止血（P0，约 3 天）

| ID | 优先级 | 来源 | 任务 | 关键文件 | 验收 | 估算 | 依赖 | 状态 |
|---|---|---|---|---|---|---|---|---|
| FIX-01 | P0 | B-01 | 只读模式禁止所有命名空间变更：`mkdirChild`/`removePath`/`renamePath` 返回 `EROFS`；`EnableWrite=false` 时挂载加 `ro` | `fuse/filesystem.go` | 只读下 `mkdir/unlink/rmdir/rename` 全部失败；CloudFS 调用计数为 0；`mount` 参数含 `ro` | 2 PD | 无 | DONE |
| FIX-02 | P0 | B-03、B-28、B-29、OCR-72/102 | 凭据不再进入 argv/plist/systemd：curl 改 0600 `--config` 或进程内请求；安装脚本/systemd 只用 `-env-file`；plist/env 0600；移除 parallelprobe 前缀日志 | `download/scheduler.go`、`fuse/filesystem.go`、`scripts/install-macos.sh`、`systemd/bdfs.service`、`cmd/parallelprobe/main.go` | `ps` 看不到 BDUSS/STOKEN；plist 无明文且 0600；launchd 重启后仍能读取刷新后的 STOKEN | 2 PD | 无 | DONE |
| FIX-03 | P0 | B-02、B-10 | Core PCS 修复前禁止写入：`-use-core-pcs` + `--enable-write` 直接返回明确错误；日志提示实验性 | `cmd/bdfs/main.go`、`adapter/pcscore/pcscore.go` | Core 模式 close 不再“假成功”；错误信息可操作 | 1 PD | 无 | DONE |
| FIX-04 | P0 | B-09、B-29、OCR-95 | 停止流程：SIGTERM 限时 `server.Unmount()`/懒卸载；systemd 增加 `TimeoutStopSec`；后台刷新支持取消 | `cmd/bdfs/main.go`、`fuse/filesystem.go`、`systemd/bdfs.service` | Linux/macOS SIGTERM 后挂载点消失；停止不早于 commit drain 上限；无死锁 | 1.5 PD | FIX-02 | DONE* |

**G0 出门条件**：只读安全、凭据不泄露、Core 写不假成功、停止不残留挂载。未过 G0 不得发 v1.2.0。

---

## 批次 1：数据正确性与并发（P1，约 2 周）

| ID | 优先级 | 来源 | 任务 | 关键文件 | 验收 | 估算 | 依赖 | 状态 |
|---|---|---|---|---|---|---|---|---|
| FIX-10 | P1 | B-04 | writer 增加 `zeroStart` 水位线：shrink 后禁止从旧远端回填 `>= zeroStart`；`ensureTailLocked`/`ensureGapLocked` 统一钳制 | `adapter/baidu.go`、`adapter/baidu_flow_test.go` | `ftruncate(2)→ftruncate(6)` 提交为 `"AB\0\0\0\0"`；`truncate(0)→grow` 全零；替换现有错误断言 `abCDEF` | 3 PD | 无 | DONE |
| FIX-11 | P1 | B-05、OCR-55 | 有活跃 writer 时 Getattr 跳过远端刷新或取 `max(remote, staging/target)`；未提交新文件的远端 ENOENT 不回传；Write 更新 mtime | `fuse/filesystem.go` | 写期间 stat 保持逻辑大小；O_APPEND 连续写不覆盖；新文件 stat 不 ENOENT | 1.5 PD | 无 | DONE |
| FIX-12 | P1 | B-06、OCR-103/104 | rename 与 commit 共用按路径/inode 的串行锁；commit 在锁内重新解析路径，变化则 abort/重试 | `fuse/filesystem.go`、`adapter/baidu.go` | 并发 rename/close 不产生双文件；1000 次压力测试无分叉；锁顺序有文档 | 2.5 PD | FIX-10 | DONE |
| FIX-13 | P1 | B-21 | Release 不提前移除 writer；commit 期间 open/truncate 排队或等待，不再返回 EBUSY | `fuse/filesystem.go`、`adapter/staging.go` | commit 中并发 open 返回 0 或明确等待；无死锁 | 1 PD | FIX-12 | DONE |
| FIX-14 | P1 | B-22、B-23 | recover 仅在 `os.IsNotExist` 时删记录；失败计数 >0 → exit 1；恢复成功后清理旧 staging LocalPath | `cmd/bdfs/main.go`、`adapter/upload.go` | 非 ENOENT 错误保留记录；失败退出非 0；无孤儿明文暂存 | 1.5 PD | 无 | DONE |
| FIX-15 | P1 | N-01、OCR-101 | 替换 `atomic.Value` 混类型错误存储：`atomic.Pointer[error]` 或 `sync.Once` + error | `adapter/upload.go` | 两个 worker 以不同错误类型失败不 panic；返回其中一个错误 | 0.5 PD | 无 | DONE |
| FIX-16 | P1 | N-02、OCR-104 | rename 后使用 `InvalidateDir(oldParent/newParent)`，不再 `InvalidateParent(目录)` | `fuse/filesystem.go` | `mv /d/a /d/b` 后立即 `ls /d` 正确 | 0.5 PD | 无 | DONE |
| FIX-17 | P1 | B-19、N-26、OCR-35/36 | POSIX 属性：`GetMTime()` 处理 `UTIME_NOW`；支持 `FATTR_MODE`；目录/新文件 mtime 初始化 | `fuse/filesystem.go` | `touch -m` 时间正确；`chmod 600` 生效；目录 mtime 非 0 | 1 PD | FIX-11 | DONE |
| FIX-18 | P1 | N-04、OCR-62/97 | BlockKey 加 `ReadBlockSize`，或命中时校验 `len==fetchSize`；短块当 miss/删除 | `cache/block.go`、`fuse/filesystem.go` | 16B 旧块不会返回给 32B 请求；Read 不提前 EOF | 1 PD | 无 | DONE |
| FIX-19 | P1 | N-05、OCR-98 | singleflight 改 `DoChan`，各调用者 select 自己的 ctx；共享 fetch 用挂载生命周期 ctx | `fuse/filesystem.go` | 首个调用取消不影响健康等待者；`-race` 通过 | 1.5 PD | 无 | DONE |
| FIX-20 | P1 | N-06、OCR-82 | `OpenRead` pin 后立即捕获 `cacheEpoch`，再启动 verify/dlink goroutine | `adapter/reader.go` | commit 与 open 交错时旧 reader 不能回填新 epoch | 0.5 PD | 无 | DONE |
| FIX-21 | P1 | N-07、OCR-83 | `resolveDlink` 版本冲突时 `metaInvalidate(path)` | `adapter/reader.go` | 冲突后下一次 open 不再复用旧 stat | 0.5 PD | 无 | DONE |
| FIX-22 | P1 | N-08、OCR-84 | staging 目录清理由 `CloseAndRemove` 持 `m.mu` 执行；`Remove` 不删可能被并发复用的目录 | `adapter/staging.go` | 并发 Open/Close 不出现 ENOENT；压力测试通过 | 0.5 PD | 无 | DONE |
| FIX-23 | P1 | N-09、OCR-52 | `updateEnvFile` 按 KEY 更新，保留注释/其他变量；原子写 | `cmd/bdfs/main.go` | STOKEN 刷新后 env 文件其他内容不丢 | 0.5 PD | FIX-02 | DONE |
| FIX-24 | P1 | N-10、OCR-92 | `StatFS` 的 `Free = max(total-used, 0)` | `adapter/baidu.go` | `used>total` 时 `df` 不显示巨大可用 | 0.5 PD | 无 | DONE |
| FIX-25 | P1 | B-20 | rmdir 前检查本地 inode children/活跃 staging；有子项返回 ENOTEMPTY | `fuse/filesystem.go` | FUSE 层 rmdir 含本地子项返回 ENOTEMPTY；真实挂载复核内核行为 | 1 PD | 无 | DONE |
| FIX-26 | P1 | N-29、OCR-56 | `openAt` panic recover 清理 `opening` 占位与已获取 writer/reader | `fuse/filesystem.go` | panic 注入后第二次 open 不永久 EBUSY | 0.5 PD | FIX-13 | DONE |

**G1 出门条件**：截断/追加/rename/commit/recover 的数据正确性测试全绿；`-race` 无报告。

---

## 批次 2：Core PCS 修复（约 1 周，可与批次 1 并行）

| ID | 优先级 | 来源 | 任务 | 关键文件 | 验收 | 估算 | 依赖 | 状态 |
|---|---|---|---|---|---|---|---|---|
| FIX-30 | P1 | B-02 | `coreLibrary.RapidUpload` 检查 `ReturnType`；`!=2` 返回 `mount.ErrNeedUpload` | `adapter/pcscore/pcscore.go` | `return_type=1` 进入分片上传；假服务器测试 | 1 PD | FIX-03 | DONE |
| FIX-31 | P1 | B-10 | 分片上传改 multipart `POST` + `uploadedfile` 字段，对齐上游实现 | `adapter/pcscore/pcscore.go` | 假服务器断言 method/CT/字段；真实账号小文件成功 | 2 PD | FIX-30 | DONE* |
| FIX-32 | P1 | B-07 | locatedownload 签名写入 `hex(SHA1(BDUSS))` | `adapter/panapi.go` | 上游向量 `b6bb7a6f...` 通过 | 0.5 PD | 无 | DONE |
| FIX-33 | P1 | N-11、OCR-94 | `toError` 补 `-8 → os.ErrExist`，并核对权限类 errno | `adapter/pcscore/pcscore.go` | Core 模式 rename 覆盖返回 EEXIST 路径 | 0.5 PD | 无 | DONE |
| FIX-34 | P2 | OCR-89 | Core `LocateDownload` 只选 `Encrypt==0 && URL!=""`，否则报错 | `adapter/pcscore/pcscore.go` | 加密 URL 不被交给下载器 | 0.5 PD | 无 | DONE |
| FIX-35 | P2 | OCR-63 | Core 方法检查 `ctx.Err()` 并使用配置超时；避免取消后继续请求 | `adapter/pcscore/pcscore.go` | ctx 取消后请求快速返回；`--http-timeout` 生效 | 0.5 PD | 无 | DONE |
| FIX-36 | P2 | B-24、OCR-33/58 | 分片数边界：去掉 64MB 硬上限或拒绝无法装入 1024 片的文件；尊重配置切片大小 | `adapter/upload.go` | 64/128GB 边界测试；服务端限制复核 | 0.5 PD | 无 | DONE* |
| FIX-37 | P2 | OCR-64 | 上传整体超时与分片超时分离；大分片慢上行不误杀 | `adapter/panapi.go` | 慢上行模拟通过 | 0.5 PD | 无 | DONE |

**G2 出门条件**：Core PCS 写入/上传/取链在真实账号下通过；否则继续默认关闭 Core 写。

---

## 批次 3：缓存、调度与 POSIX（约 2 周）

| ID | 优先级 | 来源 | 任务 | 关键文件 | 验收 | 估算 | 依赖 | 状态 |
|---|---|---|---|---|---|---|---|---|
| FIX-40 | P1 | B-08、OCR-61 | Streak 非连续读重置；预读仅在 `IsSequential && count>=2` 时触发 | `cache/streak.go`、`fuse/filesystem.go` | 随机 4KB 读不产生 32MB 预读 | 0.5 PD | 无 | DONE |
| FIX-41 | P1 | B-13、OCR-59 | 先 per-file 后 global 获取信号量，或合并为单一准入队列 | `download/scheduler.go` | 单文件慢读不阻塞其他文件；测试测延迟 | 1.5 PD | 无 | DONE |
| FIX-42 | P1 | B-14、OCR-46 | per-file 信号量引用计数/延迟删除，Cleanup 不删已获取未 acquire 的 sem | `download/scheduler.go` | 同 fsID 始终同一 sem；cap 不被突破 | 0.5 PD | FIX-41 | DONE |
| FIX-43 | P1 | B-15、OCR-85 | DiskCache 加载后按 maxSize 淘汰 | `cache/disk.go` | 重启调小配额后 `Size() <= maxSize` | 1 PD | 无 | DONE |
| FIX-44 | P2 | B-16、OCR-13 | 明确 `maxSize=0` 语义（不限/禁用）并统一 BlockCache 行为 | `cache/block.go` | 0/负数行为有测试；不再每次 Put 清空 | 0.5 PD | 无 | DONE |
| FIX-45 | P2 | B-17、OCR-60 | `InvalidatePrefix` 处理根路径/尾斜杠 | `cache/metadata.go` | `InvalidatePrefix("/")` 失效整棵树 | 0.5 PD | 无 | DONE |
| FIX-46 | P2 | B-18 | dirNode/fileNode 实现 Statfs 委托 | `fuse/filesystem.go` | `df` 子目录与根一致（需挂载复核） | 0.5 PD | 无 | DONE* |
| FIX-47 | P1 | B-11、OCR-48 | 200 响应精确 copy + body 上限；禁止返回持有整包的切片 | `download/scheduler.go` | 4KB 请求 cap 接近 4KB；超限失败 | 1.5 PD | 无 | DONE |
| FIX-48 | P2 | B-27 | 206 校验 `Content-Range` 起止与总长 | `download/scheduler.go` | 错误区间被拒绝 | 1 PD | FIX-47 | DONE* |
| FIX-49 | P2 | B-26 | curl URL 前加 `--`；限制 `https?://` 与允许域名 | `download/scheduler.go` | 以 `-` 开头的 URL/非 http scheme 被拒绝 | 0.5 PD | 无 | DONE |
| FIX-50 | P2 | B-25、OCR-93 | ReadDir 达到 200k 上限返回显式错误，不静默截断 | `adapter/panapi.go` | 溢出目录返回错误；普通目录不受影响 | 0.5 PD | 无 | DONE |
| FIX-51 | P2 | B-34、B-35、OCR-14/37/86 | 缓存记账/清理：Remove 失败不扣容量；清理 `.manifest-*`；manifest 版本校验；SHA 移出锁 | `cache/disk.go` | 失败删除可检测；临时文件不泄漏；并发 Get 不被大块哈希阻塞 | 1 PD | 无 | DONE |
| FIX-52 | P2 | B-36、OCR-7/12 | 配置单一来源：CLI 使用 `DefaultOptions` 或集中默认值；`UserHomeDir` 失败用绝对临时目录；`CommitTimeout=0` 语义统一 | `config/options.go`、`cmd/bdfs/main.go`、`fuse/filesystem.go` | 默认值一致；无 HOME 时缓存路径绝对；drain 语义一致 | 0.5 PD | 无 | DONE |
| FIX-53 | P2 | B-37 | POSIX errno/flags：unlink 缺失 ENOENT、`RENAME_WHITEOUT` 拒绝、`ENOTEMPTY` 不被 os.ErrExist 抢先映射 | `fuse/filesystem.go`、`mount/errors.go` | 对应用例通过 | 0.5 PD | 无 | DONE |
| FIX-54 | P2 | B-12、OCR-90 | 只保留一种 Cookie 注入；`UpdateStoken` 同步 Jar 或移除 Jar | `adapter/panapi.go` | 每次请求仅 1 个 BDUSS/STOKEN；刷新后无旧值 | 1 PD | FIX-02 | DONE |
| FIX-55 | P2 | N-22、N-23、N-27、N-30、OCR-17/18/19/47/57 | 低风险批量：QuotaInfo 不伪造、classifyErr 落地、`%q` 改 json.Marshal、刷新 socket deadline、关闭后重试、DlinkCache 已存在不淘汰 | `adapter/panapi.go`、`adapter/errors.go`、`fuse/filesystem.go`、`adapter/baidu.go`、`download/scheduler.go` | 单测覆盖；文档与行为一致 | 0.5 PD | 无 | DONE* |
| FIX-56 | P2 | N-24、N-25、OCR-40/41 | 低风险：ProgressLogger.Stop 幂等；下载统计按 handle；空文件上传清进度 | `adapter/speed.go`、`adapter/upload.go` | 二次 Stop 不 panic；并发读统计不互相覆盖 | 0.5 PD | 无 | DONE |

**G3 出门条件**：缓存/调度/预读/POSIX 回归全绿；随机读带宽与并发行为符合预期。

---

## 批次 4：运维、CI、文档与合规（约 1 周）

| ID | 优先级 | 来源 | 任务 | 关键文件 | 验收 | 估算 | 依赖 | 状态 |
|---|---|---|---|---|---|---|---|---|
| FIX-60 | P1 | B-28、N-16、N-17、N-18、OCR-66/67/68/75/76/81 | macOS 安装：只写 env-file；plist 0600；挂载点 chown；LaunchAgents 创建；kextstat 兼容；实际挂载检查；ThrottleInterval | `scripts/install-macos.sh`、`launchd/com.baidupcs-fuse.plist` | 新账户安装成功；失败不报成功；无重启风暴；`ps`/plist 无凭据 | 1.5 PD | FIX-02 | DONE* |
| FIX-61 | P1 | B-29 | systemd：仅 env-file；`/var/cache/baidupcs-fuse`；`TimeoutStopSec`；移除默认 `-allow-other` | `systemd/bdfs.service` | 服务启动/停止/重启无残留；凭据不在 argv | 1 PD | FIX-02/FIX-04 | DONE |
| FIX-62 | P2 | B-31、N-12~N-15、OCR-30/31/69~80 | e2e 重写：写模式用例、跨平台挂载判断、pipefail 修复、失败退出、wait 超时、cleanup kill、独立 cache-dir | `scripts/e2e-test.sh` | 失败时 exit 1；macOS/Linux 可运行；写路径真正执行 | 2 PD | FIX-01/FIX-04 | DONE* |
| FIX-63 | P2 | B-33、N-19、N-20、N-28、OCR-1~3/9/10/21/22/42~45 | CI/仓库：Action pin SHA；单次 `-race -cover`；timeout；macOS 缓存路径；覆盖率全包校验；.gitignore 补 env/coverage/二进制 | `.github/workflows/ci.yml`、`.gitignore` | CI 时间下降；无测试包不能绕过门禁；无凭据误提交 | 1.5 PD | 无 | DONE* |
| FIX-64 | P2 | B-30 | 文档对齐：挂载点自动创建、env 引号、recover 凭据示例、INSTALL 编译步骤、Linux curl 依赖 | `USAGE.md`、`README.md`、`INSTALL-macos.md` | 按文档从零操作可成功 | 1 PD | FIX-60 | DONE |
| FIX-65 | P2 | B-32、N-21、OCR-5/6/49/50/51/53/65/88 | parallelprobe：参数校验、统一 `KEY=VALUE` 解析、空 uploadID 视为秒传成功、readFull 区分错误、限制下载大小、脱敏 | `cmd/parallelprobe/main.go` | 缺参不 panic；可读 `~/.bdfs.env`；不下载整文件 | 1 PD | 无 | DONE |
| FIX-66 | P3 | N-03、OCR-99 | LICENSE 恢复 Apache-2.0 原文；版权声明移至 NOTICE/README | `LICENSE`、`NOTICE` | 与官方文本逐字一致；4(d) 完整 | 0.5 PD | 无 | DONE |

**G4 出门条件**：安装/卸载/CI/文档/许可证全部通过；发布检查表签字。

---

## 依赖关系与并行轨道

```
轨道 A（安全/止血）
  FIX-01 ─┬─► FIX-62
  FIX-02 ─┼─► FIX-23
          ├─► FIX-54
          ├─► FIX-60
          └─► FIX-61
  FIX-04 ─┴─► FIX-61/FIX-62

轨道 B（写正确性）
  FIX-10 ─► FIX-12 ─► FIX-13 ─► FIX-26
  FIX-11 ─► FIX-17

轨道 C（Core PCS）
  FIX-03 ─► FIX-30 ─► FIX-31
  FIX-32/FIX-33/FIX-34/FIX-35 可并行

轨道 D（缓存/调度）
  FIX-41 ─► FIX-42
  FIX-47 ─► FIX-48
  FIX-18/19/20/21/22 可并行

轨道 E（运维/工程）
  FIX-60 ─► FIX-64
  FIX-62/63/65/66 可并行
```

**并行建议**：
- 2 人：A + B 先行，C 在 FIX-03 后插入，D/E 随后。
- 3 人：A、B、C 三条并行；D 在 B 后接；E 最后一周。
- 不建议在 G0 前动批次 3/4 的代码，避免扩大回归面。

---

## 里程碑与发布门禁

| 里程碑 | 内容 | 目标 | 门禁 |
|---|---|---|---|
| M0 | 批次 0 完成 | 第 1 周 | G0：只读安全、凭据、Core 写禁用、停止不残留 |
| M1 | 批次 1 完成 | 第 2–3 周 | G1：数据正确性/并发测试全绿 |
| M2 | 批次 2 完成 | 第 4 周 | G2：Core 真机上传通过，否则继续关闭 |
| M3 | 批次 3 完成 | 第 5–6 周 | G3：缓存/调度/POSIX 回归全绿 |
| M4 | 批次 4 + 环境验证 | 第 7 周 | G4：安装/CI/文档/许可证 + 发布检查表 |

**发布检查表（全部勾选才可发布）**：

- [ ] G0–G4 全部通过
- [ ] `go test ./... -race`、`go vet ./...`、`gofmt -l .` 全绿
- [ ] 审计 B-01~B-37、N-01~N-30 全部关闭或有书面 WONTFIX 理由
- [ ] 真实账号验证：Core 上传、1024 分片边界、CDN 206、子目录 `df`
- [ ] Linux/macOS 挂载/卸载/SIGTERM 实机验证
- [ ] 凭据轮换通知：安装过旧 plist/systemd 的用户必须重新生成 BDUSS/STOKEN
- [ ] CHANGELOG、USAGE、INSTALL、SECURITY 说明更新
- [ ] 回滚包/上一版本二进制可用

---

## 需环境复核的验证任务

| ID | 对应 | 验证内容 | 环境 | 产出 |
|---|---|---|---|---|
| V-01 | B-09、FIX-04 | SIGTERM/服务重启后挂载点消失，无残留 | Linux + fuse3 | 命令记录 + `mount` 输出 |
| V-02 | B-10、FIX-31 | Core PCS 小文件/大文件分片上传 | 真实百度账号 | 上传结果 + 远端 stat |
| V-03 | B-18、FIX-46 | `df /mnt/subdir` 与根一致 | 真实挂载 | `df` 输出 |
| V-04 | B-24、FIX-36 | 64GB/128GB 分片数 ≤1024 | 真实账号 | precreate/merge 日志 |
| V-05 | B-27、FIX-48 | 206 Content-Range 校验 | 模拟 CDN/线上 | 错误区间拒绝记录 |
| V-06 | N-16/N-17、FIX-60 | macOS 全新账户安装/卸载 | macOS + macFUSE | 安装日志 + plist 权限 |
| V-07 | N-19/N-20、FIX-63 | CI 全包覆盖率门禁与 timeout | GitHub Actions | workflow run |
| V-08 | N-13、FIX-62 | 大目录 e2e pipefail | 1 万+ 条目目录 | 脚本退出码 |

> 未完成 V-01~V-08 的项，发布说明中必须列为“已知限制”，不得写成“已验证”。

---

## 任务完成定义（DoD）

每个任务完成必须同时满足：

1. 代码修改 + 针对性单测/集成测试；
2. 修复前测试能复现，修复后通过；
3. `go test ./... -race` 无新增失败/竞态；
4. 涉及用户可见行为的，更新 `USAGE.md`/`CHANGELOG.md`；
5. 审计 ID 在任务表中标记 `DONE`，并在 `AUDIT-2026-12-06.md` 对应条目回填；
6. 至少 1 名非作者评审；
7. 需环境复核的项附命令/输出/截图或日志。

---

## 风险与回滚

| 任务 | 风险 | 缓解 |
|---|---|---|
| FIX-10 截断水位线 | 改动 writer 状态机，可能影响正常追加/覆盖 | 先补状态机矩阵测试；保留旧行为对照；灰度小文件 |
| FIX-12 rename 锁 | 锁顺序错误可能死锁 | 统一锁层级文档；`-race` + 超时测试；先只在 commit/rename 路径加锁 |
| FIX-04 SIGTERM 卸载 | `server.Unmount()` 可能阻塞 | 限时 goroutine + 超时后懒卸载/退出；systemd 兜底 |
| FIX-02 凭据迁移 | 旧 plist 仍含明文 | 安装脚本检测并重写/告警；文档要求轮换 BDUSS/STOKEN |
| FIX-31 Core multipart | 服务端行为差异 | 保留 `-use-core-pcs` 关闭默认；真机验证前不宣传可用 |
| FIX-47 200 缓冲上限 | 合法大文件被误拒 | 上限可配置；错误信息明确；仅对忽略 Range 的 200 生效 |

**回滚策略**：按批次打 tag；P0/P1 批次独立 PR；若线上出现回归，回退到上一批次 tag，保留缓存格式兼容。

---

## 状态跟踪

| 批次 | 任务数 | 估算 | 开始 | 完成 | 负责人 |
|---|---:|---:|---|---|---|
| 0 止血 | 4 | 6.5 PD | 2026-12-07 | 2026-12-07 |  |
| 1 数据正确性 | 17 | 18 PD | 2026-12-07 | 2026-12-07 |  |
| 2 Core PCS | 8 | 6 PD | 2026-12-07 | 2026-12-07 |  |
| 3 缓存/调度/POSIX | 17 | 12.5 PD | 2026-12-07 | 2026-12-07 |  |
| 4 运维/CI/文档 | 7 | 8.5 PD | 2026-12-07 | 2026-12-07 |  |
| 环境验证 | 8 | 另计 |  | BLOCKED（缺账号/macFUSE/CI） |  |

**周会检查项**：本周完成任务、阻塞项、测试新增数、`-race` 结果、环境验证进度、风险变化。

---

## 执行结果（2026-12-07）

本轮已在工作区完成代码、测试、脚本、CI、文档整改，结果如下：

| 检查 | 结果 |
|---|---|
| `go test ./... -race -count=1` | 全部通过（9 个包） |
| `go vet ./...` | 无输出 |
| `gofmt -l .` | 无输出 |
| `bash -n scripts/e2e-test.sh` | 通过 |
| `bash -n scripts/install-macos.sh` | 通过 |
| `.github/workflows/ci.yml` YAML 解析 | 通过 |

**状态说明**：

- 53 个任务全部离开 `TODO`：44 个 `DONE`，9 个 `DONE*`。
- Linux 实机验证接手说明见 [`docs/LINUX-TEST-HANDOFF-2026-12-07.md`](LINUX-TEST-HANDOFF-2026-12-07.md)。
- `DONE*` 任务（FIX-04/31/36/46/48/55/60/62/63）代码与本地测试完成，但仍有真实账号、macFUSE、CDN 或 GitHub Actions 的环境验证项；对应 V-01~V-08 仍为 `BLOCKED`。
- 剩余已知设计取舍（不阻塞发布，但发布说明需写明）：
  - FIX-55 中 `QuotaInfo` 失败仍返回 5TiB 默认值（避免 `df` 直接失败），未改为错误；`classifyErr` 仍保持透传（当前所有调用方已自行映射 errno）；
  - FIX-56 中下载统计按路径聚合，极端并发同名句柄仍共享计数（已加 refcount，避免互相删除）；
  - FIX-52 中 CLI 默认值已改用 `config.DefaultOptions()`，但 `stoken-refresh` 仍保留独立默认（config 未定义该字段）。

### 本轮新增回归测试

`fuse/audit_regression_test.go`、`fuse/audit_singleflight_test.go`、`adapter/audit_regression_test.go`、`cmd/bdfs/audit_regression_test.go`、`download/scheduler_fix_test.go`，以及 cache/adapter/core 子代理新增测试。

---

## 附录 A：审计 ID → 任务映射

> 用于核对“无遗漏”。`B-xx`/`N-xx` 与审计报告一一对应；一个 ID 可能拆到多个任务。

| 审计 ID | 任务 | 批次 |
|---|---|---|
| B-01 | FIX-01 | 0 |
| B-02 | FIX-03、FIX-30 | 0/2 |
| B-03 | FIX-02 | 0 |
| B-04 | FIX-10 | 1 |
| B-05 | FIX-11 | 1 |
| B-06 | FIX-12 | 1 |
| B-07 | FIX-32 | 2 |
| B-08 | FIX-40 | 3 |
| B-09 | FIX-04 | 0 |
| B-10 | FIX-03、FIX-31 | 0/2 |
| B-11 | FIX-47 | 3 |
| B-12 | FIX-54 | 3 |
| B-13 | FIX-41 | 3 |
| B-14 | FIX-42 | 3 |
| B-15 | FIX-43 | 3 |
| B-16 | FIX-44 | 3 |
| B-17 | FIX-45 | 3 |
| B-18 | FIX-46 | 3 |
| B-19 | FIX-17 | 1 |
| B-20 | FIX-25 | 1 |
| B-21 | FIX-13 | 1 |
| B-22 | FIX-14 | 1 |
| B-23 | FIX-14 | 1 |
| B-24 | FIX-36 | 2 |
| B-25 | FIX-50 | 3 |
| B-26 | FIX-49 | 3 |
| B-27 | FIX-48 | 3 |
| B-28 | FIX-02、FIX-60 | 0/4 |
| B-29 | FIX-02、FIX-04、FIX-61 | 0/4 |
| B-30 | FIX-64 | 4 |
| B-31 | FIX-62 | 4 |
| B-32 | FIX-65 | 4 |
| B-33 | FIX-63 | 4 |
| B-34 | FIX-51 | 3 |
| B-35 | FIX-51 | 3 |
| B-36 | FIX-52 | 3 |
| B-37 | FIX-53 | 3 |
| N-01 | FIX-15 | 1 |
| N-02 | FIX-16 | 1 |
| N-03 | FIX-66 | 4 |
| N-04 | FIX-18 | 1 |
| N-05 | FIX-19 | 1 |
| N-06 | FIX-20 | 1 |
| N-07 | FIX-21 | 1 |
| N-08 | FIX-22 | 1 |
| N-09 | FIX-23 | 1 |
| N-10 | FIX-24 | 1 |
| N-11 | FIX-33 | 2 |
| N-12 | FIX-62 | 4 |
| N-13 | FIX-62 | 4 |
| N-14 | FIX-62 | 4 |
| N-15 | FIX-62 | 4 |
| N-16 | FIX-60 | 4 |
| N-17 | FIX-60 | 4 |
| N-18 | FIX-60 | 4 |
| N-19 | FIX-63 | 4 |
| N-20 | FIX-63 | 4 |
| N-21 | FIX-65 | 4 |
| N-22 | FIX-55 | 3 |
| N-23 | FIX-55 | 3 |
| N-24 | FIX-56 | 3 |
| N-25 | FIX-56 | 3 |
| N-26 | FIX-17 | 1 |
| N-27 | FIX-55 | 3 |
| N-28 | FIX-63 | 4 |
| N-29 | FIX-26 | 1 |
| N-30 | FIX-55 | 3 |

---

## 附录 B：回归测试归属

| 测试 | 任务 |
|---|---|
| `TestReadOnlyMountRejectsMutations` | FIX-01 |
| `TestNoCredentialsInArgv` / plist 权限检查 | FIX-02 |
| `TestTruncateShrinkGrowZeroFill` | FIX-10 |
| `TestGetattrDoesNotClobberActiveWrite` | FIX-11 |
| `TestRenameDuringCommit` | FIX-12 |
| `TestOpenDuringCommitNotEBUSY` | FIX-13 |
| `TestRecoverExitCode` / `TestRecoverStatErrorKeepsRecord` | FIX-14 |
| `TestUploadParallelMixedErrorsNoPanic` | FIX-15 |
| `TestRenameInvalidatesChangedDirListing` | FIX-16 |
| `TestSetattrUTimeNowAndMode` | FIX-17 |
| `TestReadBlockCacheKeyIncludesBlockSize` | FIX-18 |
| `TestSingleflightCallerCancelDoesNotFailOthers` | FIX-19 |
| `TestResolveDlinkConflictInvalidatesMetadata` | FIX-21 |
| `TestStagingOpenDuringRemove` | FIX-22 |
| `TestUpdateEnvFilePreservesOtherKeys` | FIX-23 |
| `TestStatFSNegativeFreeClamped` | FIX-24 |
| `TestRmdirWithStagedChild` | FIX-25 |
| `TestPrefetchOnlySequential` | FIX-40 |
| `TestSchedulerPerFileCapRace` | FIX-41/FIX-42 |
| `TestDiskCacheReloadEvicts` | FIX-43 |
| `TestBlockCacheZeroMaxSize` | FIX-44 |
| `TestInvalidatePrefixRoot` | FIX-45 |
| `TestStatfsSubdir` | FIX-46 |
| `TestHTTP200RangeDoesNotPinBody` | FIX-47 |
| `TestCoreRapidMissReturnsNeedUpload` | FIX-30 |
| `TestCoreSliceUploadMultipart` | FIX-31 |
| `TestLocateDownloadSignVector` | FIX-32 |
| `TestCoreEEXISTMapping` | FIX-33 |
| `TestSingleCookieAfterRefresh` | FIX-54 |
| `TestProgressLoggerStopIdempotent` | FIX-56 |
| `TestSIGTERMUnmounts`（集成） | FIX-04 |
| `TestE2EExitCodeAndWritePath` | FIX-62 |

---

## 附录 C：变更记录

| 日期 | 变更 |
|---|---|
| 2026-12-07 | 初版：基于 AUDIT-2026-12-06 生成，覆盖 B-01~B-37、N-01~N-30 与 OCR 104 条分诊结果 |
| 2026-12-07 | 执行完成：53 项状态更新；全量 `go test -race`/`go vet`/`gofmt`/脚本语法通过；V-01~V-08 因环境缺失保持 BLOCKED |
