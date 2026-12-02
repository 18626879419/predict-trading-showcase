#!/bin/bash
# 在 EC2（Ubuntu 24.04 arm64）上以 sudo 运行：sudo bash ~/pf_app/deploy/setup.sh
# 幂等：可重复执行（更新代码后再跑一次即可）
# 注意：公开版仅作部署示例，策略进程与部分服务未随仓库发布，请按需调整路径与单元
set -euo pipefail
SRC="$(cd "$(dirname "$0")/.." && pwd)"
echo "[1/6] 系统包"
apt-get update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq python3-venv python3-pip chrony rsync curl >/dev/null

echo "[2/6] 时钟同步：Amazon Time Sync Service（延迟测量依赖准确时钟）"
if ! grep -q "169.254.169.123" /etc/chrony/chrony.conf; then
  sed -i '1i server 169.254.169.123 prefer iburst minpoll 4 maxpoll 4' /etc/chrony/chrony.conf
fi
systemctl restart chrony; sleep 3; chronyc tracking | grep -E "Reference ID|System time" || true

echo "[3/6] 运行用户与目录"
id pf >/dev/null 2>&1 || useradd --system --home /opt/pf --shell /usr/sbin/nologin pf
mkdir -p /opt/pf/app /opt/pf/rec /opt/pf/reports /opt/pf/live
rsync -a --delete --exclude rec --exclude cache --exclude __pycache__ --exclude venv "$SRC"/ /opt/pf/app/

echo "[4/6] Python 虚拟环境"
[ -x /opt/pf/app/venv/bin/python ] || python3 -m venv /opt/pf/app/venv
/opt/pf/app/venv/bin/pip install -q --upgrade pip websocket-client boto3 requests eth-account predict-sdk coincurve
chown -R pf:pf /opt/pf
chmod +x /opt/pf/app/deploy/*.sh /opt/pf/app/ops/*.sh

echo "[5/6] 检查能否从 SSM 读取 API key（不打印内容）"
if sudo -u pf /opt/pf/app/venv/bin/python /opt/pf/app/deploy/get_param.py /app/api_key | wc -c | awk '{exit !($1>10)}'; then
  echo "  OK：已读到 /app/api_key"
else
  echo "  失败：请检查 EC2 实例角色是否附加了 iam-policy.json 的权限、参数名是否为 /app/api_key、区域是否 ap-northeast-1"; exit 1
fi

echo "[6/6] systemd 服务"
cp /opt/pf/app/deploy/systemd/pf-*.service /opt/pf/app/deploy/systemd/pf-*.timer /etc/systemd/system/
# 交易相关服务只安装不自动启用（实盘需人工启动）
systemctl daemon-reload
systemctl enable --now pf-recorder.service
systemctl restart pf-recorder.service
sleep 20
systemctl --no-pager --lines=5 status pf-recorder.service || true
ls -la /opt/pf/rec | tail -8
echo "完成。"
