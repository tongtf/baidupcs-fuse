# bdfs macOS 安装指南

## 前置依赖

```bash
# 1. 安装 macFUSE（内核扩展，需重启）
brew install --cask macfuse

# 2. 安装 Go
brew install go

# 3. 确认 curl 可用（macOS 自带）
curl --version
```

## 编译

```bash
# 克隆仓库（单模块；BaiduPCS-Go 依赖由 go.mod 自动下载）
git clone https://github.com/tongtf/baidupcs-fuse.git
cd baidupcs-fuse

# 编译
go build -o bdfs ./cmd/bdfs/
```

> 若模块代理不可用，可先设置国内镜像：`export GOPROXY=https://goproxy.cn,direct`。
> 首次构建会自动下载依赖，无需手动放置 BaiduPCS-Go 源码，也不需要 `go.work`。

## 运行

```bash
# 1. 创建挂载点（必须已存在，bdfs 不会自动创建），并交给当前用户
sudo mkdir -p /Volumes/bdpan
sudo chown "$(id -u):$(id -g)" /Volumes/bdpan

# 2. 写入凭据文件（KEY=VALUE，不要加引号），仅当前用户可读
cat > ~/.bdfs.env << 'EOF'
BDUSS=YOUR_BDUSS
STOKEN=YOUR_STOKEN
EOF
chmod 600 ~/.bdfs.env

# 3. 挂载（凭据只从文件读取，不出现在 argv/ps 中）
./bdfs mount \
  -mount /Volumes/bdpan \
  -env-file ~/.bdfs.env \
  -remote / \
  -enable-write \
  -max-parallel 10 \
  -read-block-size 33554432 \
  -block-cache-size 536870912 \
  -disk-cache-size 10737418240 \
  -curl-timeout 60s \
  -stoken-refresh 1h

# 4. 访问
ls /Volumes/bdpan/
```

> `-env-file` 只解析 `KEY=VALUE`，**不要写 `BDUSS="..."`**（引号会被当作值的一部分）。
> 也可以改用 `-bduss-file`（单行 BDUSS）或环境变量 `BDFS_BDUSS`/`BDFS_STOKEN`。

### 完整 CLI 参数

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-mount` | (必填) | 挂载点路径（**必须已存在**；安装脚本会创建） |
| `-bduss` | (必填*) | 百度 BDUSS cookie（*用 `-env-file`/`-bduss-file` 时无需） |
| `-stoken` | (可选) | 百度 STOKEN（可选，启用 PCS API 兼容模式） |
| `-use-core-pcs` | false | 使用 Core PCS API（需 -bduss + -stoken；默认走 pan-api） |
| `-remote` | `/` | 远端根路径 |
| `-enable-write` | false | 启用写操作 |
| `-allow-other` | false | 允许其他用户访问 |
| `-max-parallel` | 10 | 全局最大并发下载数（默认 10） |
| `-max-upload-parallel` | 2 | 单文件上传分片并发数（默认 2） |
| `-per-file-sem` | 1 | 单文件最大并发下载块数（默认 1=串行；>1=启用单文件并行，需配合 max-parallel） |
| `-read-block-size` | 33554432 (32MB) | 读缓存块大小 |
| `-upload-slice-size` | 8388608 (8MB) | 上传分片大小 |
| `-block-cache-size` | 536870912 (512MB) | 内存缓存上限 |
| `-disk-cache-size` | 10737418240 (10GB) | 磁盘缓存上限（0=不限） |
| `-curl-timeout` | 60s | curl 单次下载超时（默认 60s） |
| `-http-timeout` | 120s | HTTP 客户端超时（默认 120s） |
| `-stoken-refresh` | 1h | STOKEN 自动刷新间隔（0=禁用） |
| `-dir-refresh-interval` | 24h | 后台目录刷新间隔（0=禁用） |
| `-dir-ttl` | 5m | 目录列表缓存 TTL（默认 5m） |
| `-metadata-ttl` | 30s | 文件 stat 缓存 TTL |
| `-dlink-ttl` | 30m | dlink 缓存 TTL |
| `-account-key` | default | 账户标识（cache key 前缀） |
| `-env-file` | (空) | **启动时读取 BDUSS/STOKEN 的文件路径**（KEY=VALUE 格式，容错注释/首尾空格；文件缺失仅记日志不打断）。也可用环境变量 `$BDFS_BDUSS`/`$BDFS_STOKEN`。优先级：命令行 flag > env-file > 环境变量 |

## 开机启动（launchd）

```bash
# 1. 安装二进制
sudo mkdir -p /usr/local/bin
sudo install -m 0755 bdfs /usr/local/bin/bdfs

# 2. 创建 env 文件（KEY=VALUE，不要加引号；0600）
cat > ~/.bdfs.env << 'EOF'
BDUSS=YOUR_BDUSS
STOKEN=YOUR_STOKEN
EOF
chmod 600 ~/.bdfs.env

# 3. 创建挂载点并 chown 给当前用户（否则普通用户可能无法访问）
sudo mkdir -p /Volumes/bdpan
sudo chown "$(id -u):$(id -g)" /Volumes/bdpan

# 4. 安装 launchd 服务（凭据只放在 ~/.bdfs.env，plist 里不要填 BDUSS/STOKEN）
mkdir -p ~/Library/LaunchAgents
cp launchd/com.baidupcs-fuse.plist ~/Library/LaunchAgents/
# 编辑 plist：仅把 /Users/YOU 替换成你的用户名即可（无需再填 BDUSS/STOKEN）
nano ~/Library/LaunchAgents/com.baidupcs-fuse.plist
chmod 600 ~/Library/LaunchAgents/com.baidupcs-fuse.plist

# 5. 加载服务
launchctl load ~/Library/LaunchAgents/com.baidupcs-fuse.plist

# 6. 查看状态（必须确认真实挂载，而不是只看目录存在）
launchctl list | grep baidupcs
mount | grep '/Volumes/bdpan'
tail -f ~/Library/Logs/bdfs.log
```

> 也可以直接运行 [`scripts/install-macos.sh`](scripts/install-macos.sh) 完成以上步骤；
> 脚本会检查 macFUSE、创建挂载点、写入 0600 env 文件/plist，并验证实际挂载后才报告成功。

## 管理命令

```bash
# 停止
launchctl unload ~/Library/LaunchAgents/com.baidupcs-fuse.plist

# 重启
launchctl unload ~/Library/LaunchAgents/com.baidupcs-fuse.plist
launchctl load ~/Library/LaunchAgents/com.baidupcs-fuse.plist

# 卸载挂载点
umount /Volumes/bdpan
# 或
diskutil unmount force /Volumes/bdpan
```

## 注意事项

- **macFUSE 版本**：需 4.x+，支持 FUSE 协议 2.9
- **STOKEN 过期**：bdfs 内置 `--stoken-refresh 1h` 自动续期，只要进程不重启即可
- **BDUSS 过期**：约 30 天，过期后需更新 `~/.bdfs.env`
- **macOS 限制**：不支持 `NOTIFY`（内核主动推送），不影响正常读写
- **性能**：macOS 的 macFUSE 性能略低于 Linux，但足够日常使用
