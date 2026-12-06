#!/bin/bash
# scripts/e2e-test.sh — bdfs 端到端测试
#
# 需要真实 BDUSS 与网络访问。凭据通过环境变量或文件传入，绝不出现在 argv:
#   BDFS_BDUSS='xxx' ./scripts/e2e-test.sh
#   BDFS_ENV_FILE=~/.bdfs.env ./scripts/e2e-test.sh
#   BDFS_BDUSS_FILE=~/.bdfs.bduss ./scripts/e2e-test.sh
#
# 覆盖：只读挂载/列目录/stat/df/读文件；-enable-write 挂载/写/读回/删除；卸载。
# 任意一步失败最终 exit 1（凭据缺失则 SKIP exit 0）。

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "$SCRIPT_DIR" || exit 1

BDFS_BIN="${BDFS_BIN:-./bdfs}"
REMOTE_PATH="${REMOTE_PATH:-/}"
# macOS 的 $TMPDIR 常以 "/" 结尾且 /var 是指向 /private/var 的符号链接；
# 解析成物理路径后，mount 输出才能按路径精确匹配。
TMP_ROOT="${TMPDIR:-/tmp}"
TMP_ROOT="$(cd "$TMP_ROOT" 2>/dev/null && pwd -P)" || TMP_ROOT=/tmp
TMP_ROOT="${TMP_ROOT%/}"
[ -n "$TMP_ROOT" ] || TMP_ROOT=/tmp

RO_MOUNT="$(mktemp -d "$TMP_ROOT/bdfs-e2e-ro.XXXXXX")" || exit 1
RW_MOUNT="$(mktemp -d "$TMP_ROOT/bdfs-e2e-rw.XXXXXX")" || exit 1
CACHE_DIR="$(mktemp -d "$TMP_ROOT/bdfs-e2e-cache-ro.XXXXXX")" || exit 1
WRITE_CACHE_DIR="$(mktemp -d "$TMP_ROOT/bdfs-e2e-cache-rw.XXXXXX")" || exit 1

RO_PID=""
RW_PID=""
FAILS=0

pass() { echo "PASS: $*"; }
fail() { echo "FAIL: $*"; FAILS=$((FAILS + 1)); }
skip() { echo "SKIP: $*"; }

# 跨平台挂载判断：优先 mountpoint/findmnt，退化到 mount 输出匹配。
is_mounted() {
    local mp="$1"
    if command -v mountpoint >/dev/null 2>&1 && mountpoint -q "$mp" 2>/dev/null; then
        return 0
    fi
    if command -v findmnt >/dev/null 2>&1 && findmnt -M "$mp" >/dev/null 2>&1; then
        return 0
    fi
    mount 2>/dev/null | grep -F " on $mp " >/dev/null 2>&1
}

unmount_path() {
    local mp="$1"
    if command -v fusermount3 >/dev/null 2>&1 && fusermount3 -u "$mp" 2>/dev/null; then
        return 0
    fi
    if command -v fusermount >/dev/null 2>&1 && fusermount -u "$mp" 2>/dev/null; then
        return 0
    fi
    if umount "$mp" 2>/dev/null; then
        return 0
    fi
    # macOS 兜底
    diskutil unmount force "$mp" >/dev/null 2>&1 || true
}

# 先 TERM，最多等 60s，仍未退出则 KILL，最后回收子进程。
stop_proc() {
    local pid="${1:-}"
    [ -n "$pid" ] || return 0
    if kill -0 "$pid" 2>/dev/null; then
        kill -TERM "$pid" 2>/dev/null || true
        local waited=0
        while kill -0 "$pid" 2>/dev/null && [ "$waited" -lt 300 ]; do
            sleep 0.2
            waited=$((waited + 1))
        done
        if kill -0 "$pid" 2>/dev/null; then
            echo "WARN: PID $pid 未在 60s 内退出，发送 KILL"
            kill -KILL "$pid" 2>/dev/null || true
        fi
    fi
    wait "$pid" 2>/dev/null || true
}

cleanup() {
    echo "=== 清理 ==="
    stop_proc "$RW_PID"
    stop_proc "$RO_PID"
    RW_PID=""
    RO_PID=""
    local mp
    for mp in "$RO_MOUNT" "$RW_MOUNT"; do
        [ -n "$mp" ] || continue
        if is_mounted "$mp"; then
            unmount_path "$mp"
        fi
        rmdir "$mp" 2>/dev/null || true
    done
    rm -rf "$CACHE_DIR" "$WRITE_CACHE_DIR" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# 等待实际挂载；进程提前退出则立即失败。
wait_for_mount() {
    local mp="$1" pid="$2" timeout="${3:-30}"
    local i=0
    while [ "$i" -lt $((timeout * 5)) ]; do
        if is_mounted "$mp"; then
            return 0
        fi
        if [ -n "$pid" ] && ! kill -0 "$pid" 2>/dev/null; then
            return 1
        fi
        sleep 0.2
        i=$((i + 1))
    done
    return 1
}

# 凭据：环境变量优先；兼容旧的 BDUSS 变量，但转成 BDFS_BDUSS 由子进程继承。
if [ -z "${BDFS_BDUSS:-}" ] && [ -n "${BDUSS:-}" ]; then
    export BDFS_BDUSS="$BDUSS"
fi
# 兼容同一仓库其他工具使用的变量名。
if [ -z "${BDFS_ENV_FILE:-}" ] && [ -n "${BDFS_ENV:-}" ]; then
    BDFS_ENV_FILE="$BDFS_ENV"
fi
if [ -z "${BDFS_BDUSS_FILE:-}" ] && [ -n "${BDUSS_FILE:-}" ]; then
    BDFS_BDUSS_FILE="$BDUSS_FILE"
fi
if [ -n "${BDFS_ENV_FILE:-}" ] && [ ! -r "$BDFS_ENV_FILE" ]; then
    echo "FAIL: BDFS_ENV_FILE 不存在或不可读: $BDFS_ENV_FILE" >&2
    exit 1
fi
if [ -n "${BDFS_BDUSS_FILE:-}" ] && [ ! -r "$BDFS_BDUSS_FILE" ]; then
    echo "FAIL: BDFS_BDUSS_FILE 不存在或不可读: $BDFS_BDUSS_FILE" >&2
    exit 1
fi
if [ -z "${BDFS_BDUSS:-}" ] && [ -z "${BDFS_ENV_FILE:-}" ] && [ -z "${BDFS_BDUSS_FILE:-}" ]; then
    echo "SKIP: 未提供凭据，跳过 E2E 测试"
    echo "用法: BDFS_BDUSS='xxx' $0"
    echo "  或: BDFS_ENV_FILE=~/.bdfs.env $0"
    echo "  或: BDFS_BDUSS_FILE=~/.bdfs.bduss $0"
    exit 0
fi

# 凭据 flag：绝不用 -bduss/-stoken 传值。
CRED_ARGS=()
if [ -n "${BDFS_ENV_FILE:-}" ]; then
    CRED_ARGS=(-env-file "$BDFS_ENV_FILE")
elif [ -n "${BDFS_BDUSS_FILE:-}" ]; then
    CRED_ARGS=(-bduss-file "$BDFS_BDUSS_FILE")
fi

if [ ! -x "$BDFS_BIN" ]; then
    echo "构建 bdfs..."
    if ! go build -o "$BDFS_BIN" ./cmd/bdfs/; then
        echo "FAIL: 构建 bdfs 失败" >&2
        exit 1
    fi
fi

# 用全局变量回传 PID，避免命令替换把后台进程 stdout 管道一直占住。
STARTED_PID=""
start_mount() {
    local mp="$1" cache="$2"
    shift 2
    "$BDFS_BIN" mount \
        -mount "$mp" \
        -remote "$REMOTE_PATH" \
        -cache-dir "$cache" \
        -max-parallel 1 \
        -per-file-sem 1 \
        "${CRED_ARGS[@]+"${CRED_ARGS[@]}"}" \
        "$@" &
    STARTED_PID=$!
}

# ---------------------------------------------------------------------------
echo "=== 1. 只读挂载 ==="
start_mount "$RO_MOUNT" "$CACHE_DIR"
RO_PID="$STARTED_PID"
if wait_for_mount "$RO_MOUNT" "$RO_PID" 30; then
    pass "只读挂载成功 (PID=$RO_PID)"
else
    fail "只读挂载未激活（进程可能已退出）"
fi

if is_mounted "$RO_MOUNT"; then
    LIST_FILE="$(mktemp "$TMP_ROOT/bdfs-e2e-list.XXXXXX")"
    if ls -1 "$RO_MOUNT" > "$LIST_FILE" 2>/dev/null; then
        pass "ls 成功"
        sed -n '1,5p' "$LIST_FILE"
    else
        fail "ls 失败"
    fi

    if stat "$RO_MOUNT" >/dev/null 2>&1; then
        pass "stat 成功"
    else
        fail "stat 失败"
    fi

    if df "$RO_MOUNT" >/dev/null 2>&1; then
        pass "df 成功"
        df "$RO_MOUNT"
    else
        fail "df 失败"
    fi

    FIRST_FILE=""
    if [ -n "$LIST_FILE" ] && [ -f "$LIST_FILE" ]; then
        FIRST_FILE="$(sed -n '1p' "$LIST_FILE")"
    fi
    if [ -n "$FIRST_FILE" ]; then
        if [ -f "$RO_MOUNT/$FIRST_FILE" ]; then
            if cat "$RO_MOUNT/$FIRST_FILE" >/dev/null 2>&1; then
                pass "cat $FIRST_FILE 成功"
            else
                fail "cat $FIRST_FILE 失败"
            fi
        else
            skip "$FIRST_FILE 是目录或非普通文件，跳过 cat"
        fi
    else
        skip "目录为空，跳过 cat"
    fi
    rm -f "$LIST_FILE"

    echo "=== 2. 卸载（只读） ==="
    stop_proc "$RO_PID"
    RO_PID=""
    if ! is_mounted "$RO_MOUNT"; then
        pass "只读卸载成功"
    else
        unmount_path "$RO_MOUNT"
        if ! is_mounted "$RO_MOUNT"; then
            pass "只读卸载成功（兜底卸载）"
        else
            fail "只读卸载后仍挂载"
        fi
    fi
else
    fail "只读挂载点不可用，跳过后续只读用例"
    stop_proc "$RO_PID"
    RO_PID=""
fi

# ---------------------------------------------------------------------------
echo "=== 3. 写模式挂载（-enable-write） ==="
start_mount "$RW_MOUNT" "$WRITE_CACHE_DIR" -enable-write
RW_PID="$STARTED_PID"
if wait_for_mount "$RW_MOUNT" "$RW_PID" 30; then
    pass "写模式挂载成功 (PID=$RW_PID)"
else
    fail "写模式挂载未激活（进程可能已退出）"
fi

if is_mounted "$RW_MOUNT"; then
    TEST_FILE="$RW_MOUNT/bdfs-e2e-write-$(date +%s).txt"
    EXPECTED="e2e write $(date)"
    if printf '%s\n' "$EXPECTED" > "$TEST_FILE" 2>/dev/null; then
        pass "写文件成功"
        if ACTUAL="$(cat "$TEST_FILE" 2>/dev/null)"; then
            if [ "$ACTUAL" = "$EXPECTED" ]; then
                pass "读回内容一致"
            else
                fail "读回内容不一致: got='$ACTUAL' want='$EXPECTED'"
            fi
        else
            fail "读回文件失败"
        fi
        if rm -f "$TEST_FILE" 2>/dev/null && [ ! -e "$TEST_FILE" ]; then
            pass "删除测试文件成功"
        else
            fail "删除测试文件失败"
        fi
    else
        fail "写文件失败（确认启用了 --enable-write 且账号有写权限）"
    fi

    echo "=== 4. 卸载（写模式） ==="
    stop_proc "$RW_PID"
    RW_PID=""
    if ! is_mounted "$RW_MOUNT"; then
        pass "写模式卸载成功"
    else
        unmount_path "$RW_MOUNT"
        if ! is_mounted "$RW_MOUNT"; then
            pass "写模式卸载成功（兜底卸载）"
        else
            fail "写模式卸载后仍挂载"
        fi
    fi
else
    fail "写模式挂载点不可用，跳过写用例"
    stop_proc "$RW_PID"
    RW_PID=""
fi

# ---------------------------------------------------------------------------
echo ""
if [ "$FAILS" -ne 0 ]; then
    echo "=== E2E 测试失败：$FAILS 项 ==="
    exit 1
fi
echo "=== E2E 测试全部通过 ==="
exit 0
