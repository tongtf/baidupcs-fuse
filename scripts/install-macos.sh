#!/bin/bash
# bdfs macOS 一键安装脚本
#
# 用法:
#   ./install-macos.sh                     # 交互式输入 BDUSS/STOKEN
#   ./install-macos.sh -b <BDUSS> -s <STOKEN> [-m <挂载点>] [-i <安装目录>]
#   BDFS_BDUSS=... BDFS_STOKEN=... ./install-macos.sh
#
# 安全约定: 凭据只写入 0600 的 env 文件，launchd plist 只引用 -env-file，
# 不把 BDUSS/STOKEN 写进 plist/argv。

set -euo pipefail

BDUSS="${BDFS_BDUSS:-}"
STOKEN="${BDFS_STOKEN:-}"
MOUNT_POINT="/Volumes/bdpan"
INSTALL_DIR="/usr/local/bin"
ENV_FILE="$HOME/.bdfs.env"

usage() {
    echo "用法: $0 [-b <BDUSS>] [-s <STOKEN>] [-m <挂载点>] [-i <安装目录>]"
    echo ""
    echo "选项:"
    echo "  -b    BDUSS cookie（省略时读取 \$BDFS_BDUSS，仍为空则交互输入）"
    echo "  -s    STOKEN（可选；省略时读取 \$BDFS_STOKEN，仍为空则交互输入）"
    echo "  -m    挂载点路径（默认 /Volumes/bdpan，必须已存在或由本脚本创建）"
    echo "  -i    二进制安装目录（默认 /usr/local/bin）"
    echo ""
    echo "凭据只写入 0600 的 $ENV_FILE；launchd 通过 -env-file 读取，plist 中无明文。"
    exit 1
}

die() {
    echo "❌ $*" >&2
    exit 1
}

# 生成的 plist 可能包含用户路径，做最小 XML 转义。
xml_escape() {
    printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' -e 's/"/\&quot;/g'
}

while getopts "b:s:m:i:h" opt; do
    case $opt in
        b) BDUSS="$OPTARG" ;;
        s) STOKEN="$OPTARG" ;;
        m) MOUNT_POINT="$OPTARG" ;;
        i) INSTALL_DIR="$OPTARG" ;;
        h|*) usage ;;
    esac
done

# 交互补全凭据（不回显，不进入 argv/history）。
if [ -z "$BDUSS" ] && [ -t 0 ]; then
    read -r -s -p "BDUSS: " BDUSS || true
    echo
fi
if [ -z "$STOKEN" ] && [ -t 0 ]; then
    read -r -s -p "STOKEN（可留空，直接回车跳过）: " STOKEN || true
    echo
fi

[ -n "$BDUSS" ] || die "缺少 BDUSS（用 -b、BDFS_BDUSS 或交互输入）"
case "$BDUSS$STOKEN" in
    *$'\n'*|*$'\r'*) die "凭据中不能包含换行" ;;
esac
[ -n "$MOUNT_POINT" ] || die "挂载点不能为空"
[ -n "$INSTALL_DIR" ] || die "安装目录不能为空"
# 去除尾斜杠，mount 输出不会带尾斜杠，否则最终挂载校验会误判失败。
while [ "${MOUNT_POINT%/}" != "$MOUNT_POINT" ]; do
    MOUNT_POINT="${MOUNT_POINT%/}"
done
[ -n "$MOUNT_POINT" ] || MOUNT_POINT="/"
while [ "${INSTALL_DIR%/}" != "$INSTALL_DIR" ]; do
    INSTALL_DIR="${INSTALL_DIR%/}"
done
[ -n "$INSTALL_DIR" ] || INSTALL_DIR="/usr/local/bin"

SCRIPT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
BUILD_DIR="$(mktemp -d "${TMPDIR:-/tmp}/bdfs-build.XXXXXX")"
cleanup() {
    rm -rf "$BUILD_DIR"
}
trap cleanup EXIT

echo "=== bdfs macOS 安装 ==="
echo "挂载点: $MOUNT_POINT"
echo "安装目录: $INSTALL_DIR"
echo "凭据文件: $ENV_FILE"
echo ""

# 1. 检查 macFUSE。
# 新版本 macOS 可能没有 kextstat 或 macFUSE 以 system extension 形式安装；
# 因此同时接受 kextstat / systemextensionsctl / 文件系统目录三种证据，避免误判。
macfuse_detected() {
    if command -v kextstat >/dev/null 2>&1 && kextstat 2>/dev/null | grep -qi 'macfuse'; then
        return 0
    fi
    if command -v systemextensionsctl >/dev/null 2>&1 && systemextensionsctl list 2>/dev/null | grep -qi 'macfuse'; then
        return 0
    fi
    if [ -d /Library/Filesystems/macfuse.fs ]; then
        return 0
    fi
    return 1
}

if macfuse_detected; then
    echo "✅ macFUSE 已安装"
else
    echo "⚠️  未检测到 macFUSE（kextstat/systemextensionsctl/文件系统目录均无结果）"
    echo "   将继续安装，并以最终实际挂载结果为准，避免误判导致安装失败。"
    echo "   若最终挂载失败，请执行: brew install --cask macfuse 后重启电脑再重试。"
fi

# 2. 编译 bdfs（构建产物放在临时目录，避免污染仓库/固定 /tmp 路径）。
echo "🔨 编译 bdfs..."
cd "$SCRIPT_DIR"
go build -o "$BUILD_DIR/bdfs" ./cmd/bdfs/
echo "✅ 编译完成"

# 3. 安装二进制（安装目录可能不存在，需要先创建）。
echo "📦 安装到 $INSTALL_DIR/bdfs..."
sudo mkdir -p "$INSTALL_DIR"
sudo install -m 0755 "$BUILD_DIR/bdfs" "$INSTALL_DIR/bdfs"
echo "✅ 安装完成"

# 4. 创建挂载点，并交给调用者，避免挂载后普通用户无法访问。
echo "📁 创建挂载点 $MOUNT_POINT..."
sudo mkdir -p "$MOUNT_POINT"
sudo chown "$(id -u):$(id -g)" "$MOUNT_POINT"
echo "✅ 挂载点就绪（owner=$(id -un)）"

# 5. 创建 env 文件。umask 077 保证文件从创建起就不可被其他用户读取，
#    避免“先 0644 写入、再 chmod 600”之间的凭据泄漏窗口。
echo "🔑 写入凭据文件 $ENV_FILE..."
mkdir -p "$(dirname "$ENV_FILE")"
(
    umask 077
    {
        printf 'BDUSS=%s\n' "$BDUSS"
        if [ -n "$STOKEN" ]; then
            printf 'STOKEN=%s\n' "$STOKEN"
        fi
    } > "$ENV_FILE"
)
chmod 600 "$ENV_FILE"
echo "✅ 凭据文件就绪（0600，plist/argv 中无明文）"

# 6. 创建日志与缓存目录。
mkdir -p "$HOME/Library/Logs"
CACHE_DIR="$HOME/.cache/baidupcs-fuse"
mkdir -p "$CACHE_DIR"
chmod 700 "$CACHE_DIR"

# 7. 生成 launchd plist（只通过 -env-file 读取凭据）。
echo "📝 生成 launchd plist..."
LAUNCH_AGENTS_DIR="$HOME/Library/LaunchAgents"
mkdir -p "$LAUNCH_AGENTS_DIR"
PLIST_FILE="$LAUNCH_AGENTS_DIR/com.baidupcs-fuse.plist"
LOG_FILE="$HOME/Library/Logs/bdfs.log"

MP_XML="$(xml_escape "$MOUNT_POINT")"
INSTALL_XML="$(xml_escape "$INSTALL_DIR/bdfs")"
CACHE_XML="$(xml_escape "$CACHE_DIR")"
ENV_XML="$(xml_escape "$ENV_FILE")"
HOME_XML="$(xml_escape "$HOME")"
LOG_XML="$(xml_escape "$LOG_FILE")"

(
    umask 077
    cat > "$PLIST_FILE" << EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.baidupcs-fuse</string>
    <key>ProgramArguments</key>
    <array>
        <string>$INSTALL_XML</string>
        <string>mount</string>
        <string>-mount</string>
        <string>$MP_XML</string>
        <!-- 凭据仅通过 -env-file 从 0600 文件读取，勿在此处填写 BDUSS/STOKEN -->
        <string>-remote</string>
        <string>/</string>
        <string>-cache-dir</string>
        <string>$CACHE_XML</string>
        <string>-enable-write</string>
        <string>-max-parallel</string>
        <string>10</string>
        <string>-per-file-sem</string>
        <string>3</string>
        <string>-read-block-size</string>
        <string>33554432</string>
        <string>-upload-slice-size</string>
        <string>8388608</string>
        <string>-block-cache-size</string>
        <string>536870912</string>
        <string>-curl-timeout</string>
        <string>60s</string>
        <string>-stoken-refresh</string>
        <string>1h</string>
        <string>-env-file</string>
        <string>$ENV_XML</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>/usr/local/bin:/usr/bin:/bin:/opt/homebrew/bin</string>
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <dict>
        <key>SuccessfulExit</key>
        <false/>
    </dict>
    <!-- 崩溃重启退避，避免认证失败时形成重启风暴 -->
    <key>ThrottleInterval</key>
    <integer>30</integer>
    <key>StandardOutPath</key>
    <string>$LOG_XML</string>
    <key>StandardErrorPath</key>
    <string>$LOG_XML</string>
    <key>WorkingDirectory</key>
    <string>$HOME_XML</string>
</dict>
</plist>
EOF
)
chmod 600 "$PLIST_FILE"
echo "✅ launchd plist 就绪（0600）"

# 8. 加载服务（兼容新旧 launchctl 语法）。
echo "🚀 启动服务..."
launchctl bootout "gui/$(id -u)/com.baidupcs-fuse" 2>/dev/null || true
launchctl unload "$PLIST_FILE" 2>/dev/null || true
if ! launchctl bootstrap "gui/$(id -u)" "$PLIST_FILE" 2>/dev/null; then
    launchctl load "$PLIST_FILE"
fi

# 9. 验证真实挂载（不能只看目录存在；卸载后目录仍在）。
echo "⏳ 等待挂载就绪..."
mounted=0
i=0
while [ "$i" -lt 30 ]; do
    if mount | grep -F " on $MOUNT_POINT " >/dev/null 2>&1; then
        mounted=1
        break
    fi
    i=$((i + 1))
    sleep 1
done

if [ "$mounted" -eq 1 ]; then
    echo ""
    echo "🎉 安装成功！"
    echo "   挂载点: $MOUNT_POINT"
    echo "   日志:   $LOG_FILE"
    echo "   管理:   launchctl kickstart -k gui/$(id -u)/com.baidupcs-fuse"
    echo "   停止:   launchctl bootout gui/$(id -u)/com.baidupcs-fuse"
else
    echo ""
    echo "❌ 服务已加载，但 30 秒内未检测到实际挂载" >&2
    echo "   请检查日志: tail -n 50 $LOG_FILE" >&2
    echo "   服务状态:   launchctl print gui/$(id -u)/com.baidupcs-fuse" >&2
    exit 1
fi
