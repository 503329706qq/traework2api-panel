#!/usr/bin/env bash
# deploy-release.sh —— 「发版式」一条命令把当前工作树部署到目标服务器（任意同构环境）。
#
# 为什么要有它：发版口径里版本号是**构建时注入**的（`-X main.appVersion=<版本串>`，源码默认
# `dev`），面板左下角显示 `'v' + version`。手工 `go build` 少写一个 `-X`，页面就变成 `vdev`
# ——2026-12-12 真踩过一次。所以编译/打包/上传/组装/上线/核对版本号全收进脚本，别再手敲。
#
# 做的十件事：
#   1) 算上海时间版本号（`2026.12.12.1513`：月日不补零、时不补零、分两位；不带 v）
#   2) `go test ./...`（`--skip-tests` 可跳；测试挂了不部署）
#   3) `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.appVersion=$VER"`
#   4) 打包 `traework2api-panel-v$VER-linux-amd64.tar.gz`（tw2api / config.example.json / README.md）
#   5) scp 到目标的 releases 目录
#   6) 远端跑 `traework2api-build-runtime.sh`：查资产、秒级组装镜像、打 `<tag>` 与 `latest`
#      ——**不在目标机上 go build**（小规格机器内存/IO 有限，编一次就可能把整机拖进 IO 死锁，
#      见 runtime 脚本头注释）
#   7) `docker compose up -d`（override 里 image 固定 `:latest`，所以上一步必须同时打 latest）
#   8) 探活 `/healthz`（200/503 都算起了）
#   9) 核对面板 `/panel/api/overview` 的 version == 版本串（防再出现 `vdev`）
#   10) 打一条对话冒烟（模型可换；失败只 WARN，因为模型会随上游下架而变）
#
# 用法：
#   # 必填三项：主机、目标机仓库目录、资产目录（脚本不内置任何生产地址）
#   DEPLOY_HOST=<ip/域名> DEPLOY_REPO=<目标机仓库路径> DEPLOY_RELEASES=<目标机资产路径> \
#   bash tools/deploy-release.sh
#   bash tools/deploy-release.sh --ver 2026.12.12.1600
#   bash tools/deploy-release.sh --no-deploy         # 只编译打包（产物路径会打印）
#   bash tools/deploy-release.sh --skip-tests --skip-smoke
#
# 环境变量（同名参数优先）：
#   DEPLOY_HOST(必填，无内置默认) DEPLOY_USER(root) DEPLOY_IDENTITY(默认探测 ~/.ssh/deploy-<host>)
#   DEPLOY_REPO(必填，目标机上的仓库目录) DEPLOY_RELEASES(必填，目标机上的发布资产目录)
#   DEPLOY_BUILDER(/usr/local/bin/traework2api-build-runtime.sh) DEPLOY_IMAGE(traework2api-panel)
#   DEPLOY_PORT(7864) DEPLOY_API_KEY(留空则跳过核对/冒烟) DEPLOY_SMOKE_MODEL(cn:deepseek-v4.1-flash)
#
# 退出码：0 成功；非 0 有失败（测试/编译/上传/组装/部署/版本核对），版本核对失败不静默。
set -euo pipefail

HOST=${DEPLOY_HOST:-}
USER=${DEPLOY_USER:-root}
IDENTITY=${DEPLOY_IDENTITY:-}
REPO=${DEPLOY_REPO:-}
RELEASES=${DEPLOY_RELEASES:-}
BUILDER=${DEPLOY_BUILDER:-/usr/local/bin/traework2api-build-runtime.sh}
IMAGE=${DEPLOY_IMAGE:-traework2api-panel}
PORT=${DEPLOY_PORT:-7864}
API_KEY=${DEPLOY_API_KEY:-}
SMOKE_MODEL=${DEPLOY_SMOKE_MODEL:-cn:deepseek-v4.1-flash}

VER=""
DO_DEPLOY=1
SKIP_TESTS=0
SKIP_SMOKE=0

step() { printf '\n== %s ==\n' "$*"; }
die() { printf '失败：%s\n' "$*" >&2; exit 1; }
note() { printf '  %s\n' "$*"; }

usage() { awk 'NR>1 && /^#/ { sub(/^# ?/, ""); print; next } NR>1 { exit }' "$0"; }

while [ $# -gt 0 ]; do
  case "$1" in
    --ver) VER=${2:?--ver 要值}; shift 2 ;;
    --host) HOST=${2:?}; shift 2 ;;
    --user) USER=${2:?}; shift 2 ;;
    --identity) IDENTITY=${2:?}; shift 2 ;;
    --repo) REPO=${2:?}; shift 2 ;;
    --releases) RELEASES=${2:?}; shift 2 ;;
    --api-key) API_KEY=${2:?}; shift 2 ;;
    --smoke-model) SMOKE_MODEL=${2:?}; shift 2 ;;
    --no-deploy|--build-only) DO_DEPLOY=0; shift ;;
    --skip-tests) SKIP_TESTS=1; shift ;;
    --skip-smoke) SKIP_SMOKE=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die "未知参数 $1（-h 看用法）" ;;
  esac
done

cd "$(dirname "$0")/.." || die "进不了仓库根"

[ -n "$HOST" ] || die "缺目标主机：用 --host <ip/域名> 或 DEPLOY_HOST 环境变量指定（脚本不内置默认地址）"
if [ "$DO_DEPLOY" = 1 ]; then
  [ -n "$REPO" ] || die "缺仓库目录：--repo 或 DEPLOY_REPO（目标机上的项目路径）"
  [ -n "$RELEASES" ] || die "缺资产目录：--releases 或 DEPLOY_RELEASES（目标机上的发布资产路径）"
fi

# 身份文件：显式给就用；没给而 ~/.ssh/deploy-<host> 在，就用它（与主机同名的约定命名）。
if [ -z "$IDENTITY" ] && [ -f "$HOME/.ssh/deploy-$HOST" ]; then
  IDENTITY="$HOME/.ssh/deploy-$HOST"
fi
SSH_BASE=(-o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15 -o ServerAliveInterval=10)
[ -n "$IDENTITY" ] && SSH_BASE+=(-i "$IDENTITY")
SCP_BASE=("${SSH_BASE[@]}")
REMOTE="$USER@$HOST"

# 上海时间：有 tzdata 就正常；没有时 `TZ=Asia/Shanghai date` 会**静默回落 UTC**（云主机/精简镜像
# 都这样），所以要比小时——两边的 hour 一样就说明没生效，改用 UTC+8 兜底（与 AGENTS.md 同一口径）。
shanghai_stamp() {
  local t
  if t=$(TZ=Asia/Shanghai date +%Y.%-m.%-d.%-H%M 2>/dev/null) && [ -n "$t" ] &&
     [ "$(TZ=UTC date +%H)" != "$(TZ=Asia/Shanghai date +%H)" ]; then
    printf '%s\n' "$t"
  else
    date -u -d '+8 hours' +%Y.%-m.%-d.%-H%M
  fi
}

if [ -z "$VER" ]; then
  VER=$(shanghai_stamp) || die "算不出上海时间版本号（date 不支持 -d？）"
fi
VER=${VER#v}                                  # 版本串不带 v：面板自己拼 v
TAG="v$VER"
case "$VER" in
  [0-9][0-9][0-9][0-9].[0-9]*.[0-9]*.[0-9]*) ;;
  *) die "版本串 $VER 不合口径：应形如 2026.12.12.1513（年月日.时分，不带 v）" ;;
esac

ASSET="traework2api-panel-$TAG-linux-amd64.tar.gz"
OUT="${TMPDIR:-/tmp}/tw2api-release-$VER"
TGZ="$OUT/$ASSET"
BASE="http://$HOST:$PORT"

step "版本 $TAG（注入 appVersion=$VER）"
note "目标 $REMOTE 仓库 $REPO releases $RELEASES"
git rev-parse --short HEAD >/dev/null 2>&1 && note "HEAD $(git rev-parse --short HEAD) $(git log -1 --format=%s)"
if [ -n "$(git status --porcelain 2>/dev/null)" ]; then
  note "WARN 工作区有未提交改动：本次部署的是工作树现状（不是某个 commit）"
fi

command -v go >/dev/null || die "找不到 go"
command -v tar >/dev/null || die "找不到 tar"
if [ "$DO_DEPLOY" = 1 ]; then
  command -v ssh >/dev/null || die "找不到 ssh"
  command -v scp >/dev/null || die "找不到 scp"
fi

if [ "$SKIP_TESTS" = 0 ]; then
  step "go test ./..."
  CGO_ENABLED=0 go test ./... 2>&1 | tail -20
else
  step "跳过测试（--skip-tests）"
fi

step "交叉编译 linux/amd64"
rm -rf "$OUT"; mkdir -p "$OUT/stage"
# -X 是发版的身份：漏了二进制就报 dev，面板左下角 vdev。
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags "-s -w -X main.appVersion=$VER" -o "$OUT/stage/tw2api" ./cmd/server
[ -s "$OUT/stage/tw2api" ] || die "产物为空"
# 先在本地自证一次：静态二进制里必须能 grep 到版本串，否则就是我们自己漏了 -X。
if ! grep -aq "$VER" "$OUT/stage/tw2api"; then
  die "产物里 grep 不到版本串 $VER：-X main.appVersion 没生效"
fi
note "tw2api $(wc -c <"$OUT/stage/tw2api") 字节，版本串已在二进制里"

cp config.example.json README.md "$OUT/stage/"
tar -czf "$TGZ" -C "$OUT/stage" tw2api config.example.json README.md
note "打包 $TGZ（$(wc -c <"$TGZ") 字节）"

if [ "$DO_DEPLOY" = 0 ]; then
  step "--no-deploy：到此为止"
  note "产物：$TGZ"
  exit 0
fi

REMOTE="$(printf '%s' "$REMOTE")"
ssh_run() { ssh "${SSH_BASE[@]}" "$REMOTE" "$@"; }

step "上传到 $RELEASES"
ssh_run "mkdir -p '$RELEASES'" || die "建目录失败"
scp "${SCP_BASE[@]}" -q "$TGZ" "$REMOTE:$RELEASES/" || die "scp 失败"
ssh_run "ls -l '$RELEASES/$ASSET'" | sed 's/^/  /'

step "远端组装镜像（$BUILDER，不在目标机上编译）"
PREV=$(ssh_run "docker images '$IMAGE' --format '{{.Tag}}' | grep -v '^latest\$' | head -1" || true)
if [ -n "$PREV" ]; then note "部署前在跑：$PREV（回滚位）"; fi
ssh_run "'$BUILDER' '$TAG' '$RELEASES/$ASSET' 2>&1 | tail -6" || die "镜像组装失败"
ssh_run "docker image inspect '$IMAGE:$TAG' >/dev/null" || die "镜像 $TAG 不存在"
ssh_run "docker image inspect '$IMAGE:latest' >/dev/null" || die "镜像 latest 不存在"

step "compose up -d"
ssh_run "cd '$REPO' && docker compose up -d 2>&1 | tail -3" || die "compose up 失败"

step "探活与版本核对"
sleep 8
ssh_run "docker ps --filter name=traework2api --format '{{.Names}} | {{.Image}} | {{.Status}}'" | sed 's/^/  /'
HEALTH=$(ssh_run "curl -s -o /dev/null -w '%{http_code}' 'http://127.0.0.1:$PORT/healthz'" || true)
case "$HEALTH" in 200|503) note "healthz=$HEALTH" ;; *) die "healthz 不是 200/503（拿到 ${HEALTH:-空}）" ;; esac
[ "$HEALTH" = 503 ] && note "WARN 503：上游/账号池无可用，进程活着（本次只核对版本面）"

if [ -z "$API_KEY" ]; then
  step "跳过版本核对与冒烟（未给 --api-key / DEPLOY_API_KEY）"
else
  SEEN=$(ssh_run "curl -s -H 'Authorization: Bearer $API_KEY' 'http://127.0.0.1:$PORT/panel/api/overview'" 2>/dev/null |
    sed -n 's/.*"version"[ ]*:[ ]*"\([^"]*\)".*/\1/p' || true)
  if [ "$SEEN" != "$VER" ]; then
    die "面板报的版本是 '${SEEN:-空}'，期望 '$VER'（vdev 那类问题的直接判据）"
  fi
  note "overview.version=$SEEN（页面左下角显示 v$SEEN）"

  if [ "$SKIP_SMOKE" = 0 ]; then
    CODE=$(ssh_run "curl -s -o /tmp/live-smoke.out -w '%{http_code}' -X POST 'http://127.0.0.1:$PORT/v1/chat/completions' \
      -H 'Content-Type: application/json' -H 'Authorization: Bearer $API_KEY' \
      --data '{\"model\":\"$SMOKE_MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"只回复两个字：收到\"}],\"max_tokens\":16,\"stream\":false}'" || true)
    case "$CODE" in
      200) note "冒烟 $SMOKE_MODEL → 200" ;;
      *) note "WARN 冒烟 $SMOKE_MODEL → ${CODE:-空}（模型常被上游下架，非部署失败；详情 ssh 看 /tmp/live-smoke.out）" ;;
    esac
  fi
fi

step "完成：$TAG"
note "镜像 $IMAGE:$TAG（= :latest），资产 $RELEASES/$ASSET"
if [ -n "$PREV" ]; then
  note "回滚：docker tag $IMAGE:$PREV $IMAGE:latest && cd $REPO && docker compose up -d"
fi
note "想同时对外发版（CI 造 Release）还需：git push origin main && git push origin $TAG"
