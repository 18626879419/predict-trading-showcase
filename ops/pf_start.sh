#!/bin/bash
# 控制台「开启实盘」：root 所有（放在 root 目录 /usr/local/sbin，pf 用户不能替换）、
# 不接受参数，经 sudoers 授权给控制台用户。快照由 pf 写入，只按 JSON 解析成数字，不拼进任何命令。
# 步骤固定：pf-trader 未在运行 → 快照不过期且权益 > 熔断线（floor.json 合法时优先） → 备份并删除 KILL → 启动 pf-trader → 10 秒后确认 active。
set -u
[ $# -eq 0 ] || { echo "不接受参数"; exit 2; }
if systemctl is-active --quiet pf-trader; then
  if [ -f /opt/pf/live/KILL ]; then echo "pf-trader 正在停止（撤单并结算剩余持仓，通常 1–6 分钟），请稍后再点开启"; else echo "pf-trader 已在运行，未做任何改动"; fi
  exit 1
fi
EQ=$(/usr/bin/python3 -I - <<'PY'
import json, math, sys, time
try:
    s = json.load(open("/opt/pf/tasks/predict/live.json"))
    eq, fl, t = float(s["equity"]), float(s["floor"]), float(s["t"])
except Exception:
    print("读不到实盘快照，未开启", file=sys.stderr); sys.exit(1)
try:                                            # 2026-10-22 页面改的熔断线（floor.json，范围由 floor_ovr 校验）立即生效，不等下一分钟快照
    f = json.load(open("/opt/pf/live/floor.json"))["floor"]
    if not isinstance(f, bool) and isinstance(f, (int, float)) and math.isfinite(f) and 1 <= f <= 1_000_000:
        fl = float(f)
except Exception:
    pass
if not all(map(math.isfinite, (eq, fl, t))):
    print("快照数值异常，未开启", file=sys.stderr); sys.exit(1)
if time.time() - t > 180:
    print(f"实盘快照已过期（{int(time.time() - t)} 秒），未开启", file=sys.stderr); sys.exit(1)
if eq <= fl:
    print(f"权益 ${eq:.2f} 不高于熔断线 ${fl:.2f}，未开启", file=sys.stderr); sys.exit(1)
print(f"{eq:.2f}")
PY
) || exit 1
K=/opt/pf/live/KILL
if [ -f "$K" ]; then cp -p "$K" "$K.bak_$(date -u +%m%d%H%M%S)"; rm -f "$K"; fi
systemctl start pf-trader
sleep 10
if systemctl is-active --quiet pf-trader; then
  echo "{\"t\": \"$(date -u +%Y-%m-%dT%H:%M:%S.000000+00:00)\", \"ev\": \"console_start\", \"equity\": $EQ}" >> /opt/pf/live/ledger.jsonl
  echo "已开启：pf-trader 运行中（权益 \$$EQ）"
else
  echo "启动失败：pf-trader 状态 $(systemctl is-active pf-trader)"; exit 1
fi
