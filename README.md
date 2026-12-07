# baidupcs-fuse

[![CI](https://github.com/tongtf/baidupcs-fuse/actions/workflows/ci.yml/badge.svg)](https://github.com/tongtf/baidupcs-fuse/actions/workflows/ci.yml)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/badge/go-1.23%2B-blue)](https://go.dev/dl/)

百度网盘 **FUSE 挂载**客户端（Go）。把百度网盘以文件系统方式挂到本地，Linux/macOS 上可直接 `cat`/`cp`/`vim` 云文件，并可选启用上传（写）路径。

> ⚠️ **免责声明**：本项目仅供学习与个人数据备份使用。请遵守百度网盘服务条款与相关法律法规，作者不对使用本工具产生的任何后果负责。滥用（尤其是高并发抓取）可能触发账号限速甚至封号。

---

## 下载

从 [Releases](https://github.com/tongtf/baidupcs-fuse/releases/latest) 下载对应平台的压缩包：

| 平台 | 发布资产 |
|---|---|
| Linux x86_64 | `baidupcs-fuse-<version>-linux-amd64.tar.gz` |
| Linux ARM64 | `baidupcs-fuse-<version>-linux-arm64.tar.gz` |
| macOS Intel | `baidupcs-fuse-<version>-darwin-amd64.tar.gz` |
| macOS Apple Silicon | `baidupcs-fuse-<version>-darwin-arm64.tar.gz` |

每个包包含：

- `bdfs`：主程序
- `parallelprobe`：下载/吞吐诊断工具
- `README.md`、`USAGE.md`、`CHANGELOG.md`、`LICENSE`、`NOTICE`、`THIRD-PARTY-LICENSES.md`
- Linux：`systemd/bdfs.service`
- macOS：`launchd/com.baidupcs-fuse.plist`、`INSTALL-macos.md`、`scripts/install-macos.sh`
- `BUILD-INFO.txt`：版本、commit、构建目标

校验下载：

```bash
# Linux
sha256sum -c baidupcs-fuse-<version>-checksums.txt
# macOS
shasum -a 256 -c baidupcs-fuse-<version>-checksums.txt
```

安装：

```bash
tar -xzf baidupcs-fuse-<version>-linux-amd64.tar.gz
sudo install -m 0755 baidupcs-fuse-<version>-linux-amd64/bdfs /usr/local/bin/bdfs
sudo install -m 0755 baidupcs-fuse-<version>-linux-amd64/parallelprobe /usr/local/bin/parallelprobe
```

## 前置依赖

Linux：

```bash
# Debian/Ubuntu
sudo apt install fuse3 curl
# Fedora/RHEL
sudo dnf install fuse3 curl
```

macOS：

- 安装 [macFUSE](https://macfuse.github.io/)（推荐 `brew install --cask macfuse`）
- `curl` 为系统自带

`curl` 是下载路径的运行时依赖，`fuse3`（Linux）/ macFUSE（macOS）提供 FUSE 支持。

## 快速开始

```bash
# 获取 BDUSS：浏览器登录 pan.baidu.com → F12 → Application → Cookies → BDUSS
# 写入 0600 凭据文件（KEY=VALUE，不要加引号）
cat > ~/.bdfs.env << 'EOF'
BDUSS=YOUR_BDUSS
STOKEN=YOUR_STOKEN
EOF
chmod 600 ~/.bdfs.env

# 挂载点必须已存在（bdfs 不会自动创建）
sudo mkdir -p /mnt/bdpan
sudo chown "$(id -u):$(id -g)" /mnt/bdpan

bdfs mount \
  -mount /mnt/bdpan \
  -env-file ~/.bdfs.env \
  -remote / \
  --enable-write \
  --max-parallel 10
```

> macOS 挂载点通常放在 `/Volumes/` 下；安装脚本会自动创建并设置属主。

挂载后可直接操作：

```bash
ls /mnt/bdpan/
cat /mnt/bdpan/某个文件.txt      # 触发按需下载 + 缓存
cp remote-file ./local-copy
bdfs status                      # 查看传输统计与缓存状态
bdfs recover                     # 列出并重传失败的上传
bdfs refresh -path /文档         # 刷新指定目录元数据缓存
```

卸载：

```bash
fusermount3 -u /mnt/bdpan        # Linux
umount /Volumes/bdpan            # macOS
```

> 完整命令、全部参数与默认值、典型场景和常见问题见 [`USAGE.md`](USAGE.md)。

## 常用参数

> 按场景选择参数、推荐值和调优取舍见 [`docs/CONFIGURATION.md`](docs/CONFIGURATION.md)。

| 参数 | 默认 | 说明 |
|---|---|---|
| `-mount` | (必填) | 挂载点（必须已存在） |
| `-bduss` | (必填*) | BDUSS cookie（*也可用 `-env-file`/`-bduss-file`/环境变量） |
| `-stoken` | - | STOKEN；缺省时走 pan-api 兼容模式 |
| `-remote` | `/` | 映射的云端根路径 |
| `--enable-write` | false | 启用上传（写）路径，非 VIP 用户谨慎 |
| `--max-parallel` | 10 | 全局下载并发；保守值可设 `1` |
| `--max-upload-parallel` | 2 | 单文件上传分片并发 |
| `--read-block-size` | 32MB | 读缓存块大小（字节） |
| `--block-cache-size` | 512MB | 内存读缓存容量 |
| `--disk-cache-size` | 10GB | 磁盘缓存容量（`0`=不限） |
| `--allow-other` | false | 允许其他用户访问挂载点（慎用） |
| `-use-core-pcs` | false | 使用 Core PCS API（需 BDUSS+STOKEN） |
| `-cache-dir` | `~/.cache/baidupcs-fuse` | 缓存根目录（按账号隔离） |
| `-bduss-file` | - | 从单行文件读取 BDUSS |
| `--async-close` | false | close 后台上传（默认同步等待） |

其他子命令：`bdfs status`、`bdfs recover`、`bdfs refresh [-path <云端路径>]`。

## 开机挂载

- Linux：使用包内 [`systemd/bdfs.service`](systemd/bdfs.service)，凭据放在 `/etc/bdfs.env`（0600），通过 `-env-file` 读取。
- macOS：使用 [`INSTALL-macos.md`](INSTALL-macos.md)、[`launchd/com.baidupcs-fuse.plist`](launchd/com.baidupcs-fuse.plist) 或 `scripts/install-macos.sh`。

## 常见问题

| 现象 | 处理 |
|---|---|
| `Transport endpoint is not connected` | `fusermount3 -u -z /mnt/bdpan` 或 `umount -l` |
| 读取 403/超时 | 稍后重试；检查 `curl` 是否可执行 |
| 并发下载被限速 | 降低 `--max-parallel` 或设为 `1` |
| 上传失败/中断 | `bdfs status` 查看进度，`bdfs recover` 重传 |
| 挂载点无法写入 | 确认使用了 `--enable-write`，且挂载点属主正确 |

更多排查见 [`USAGE.md`](USAGE.md) 与 [`docs/DEVELOPMENT.md`](docs/DEVELOPMENT.md)。

## 安全须知

- **切勿提交凭据**：`BDUSS`/`STOKEN` 是百度网盘登录凭证。本仓库已忽略 `.bdfs.env`、`*.env`、`*.creds` 等；优先使用 `-env-file` 或 `-bduss-file`，避免出现在 shell history / `ps`。
- **限速风险**：高并发下载易触发百度网盘限流，非 VIP 用户建议 `--max-parallel 1`。
- 上传失败会保留本地 staging 与失败清单；确认内容前不要手工删除缓存目录。

## 文档

| 文档 | 内容 |
|---|---|
| [`USAGE.md`](USAGE.md) | 完整命令/参数手册、典型场景、FAQ |
| [`docs/CONFIGURATION.md`](docs/CONFIGURATION.md) | 场景化参数配置、推荐值、调优与反例 |
| [`docs/diagrams/`](docs/diagrams/) | 架构、包依赖、读写时序、流程图、状态机 SVG 图例 |
| [`INSTALL-macos.md`](INSTALL-macos.md) | macOS 安装与 macFUSE 配置 |
| [`CHANGELOG.md`](CHANGELOG.md) | 版本变更记录 |
| [`docs/DEVELOPMENT.md`](docs/DEVELOPMENT.md) | 开发/构建/测试/发布与实现约定（开发者入口） |
| [`docs/design-v2.md`](docs/design-v2.md) | 可执行设计方案 |
| [`docs/adr/`](docs/adr/) | 架构决策记录 |
| [`specs/`](specs/) | `CloudFS` / 读路径 / 并发读写接口契约 |

## 许可证

本仓库采用 [Apache-2.0](LICENSE)。版权与归属声明见 [NOTICE](NOTICE)。核心依赖 [BaiduPCS-Go](https://github.com/qjfoidnh/BaiduPCS-Go) 同为 Apache-2.0；其余第三方库归属与协议详见 [THIRD-PARTY-LICENSES.md](THIRD-PARTY-LICENSES.md)。
