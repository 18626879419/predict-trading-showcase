"""本地延迟实测。python3 latency.py [rec_dir]
1) Binance aggTrade：本机收到时间 - 成交撮合时间（扣除本机时钟偏差）
2) predict.fun ws 盘口：本机收到时间 - updateTimestampMs（扣除偏差；假设 predict.fun 服务器与 Binance 时钟同步）
3) 本机 -> api.predict.fun REST 往返（带 key 的轻量 GET，近似下单请求的网络往返）"""
import glob, json, os, sys, time, urllib.request, statistics
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import PROXY
rec = sys.argv[1] if len(sys.argv) > 1 else os.path.join(os.path.dirname(os.path.abspath(__file__)), "rec")
q = lambda xs: [round(xs[int(len(xs) * p)]) for p in (.1, .5, .9, .99)] if xs else None
# 时钟偏差（本机 - Binance）
off = []
for f in sorted(glob.glob(os.path.join(rec, "*_clock.csv"))):
    for l in open(f):
        t, o, rtt = map(float, l.split(",")); off.append((t, o, rtt))
offs = sorted(o for _, o, _ in off[-60:]); OFF = statistics.median(offs)
print(f"本机时钟 - Binance 时钟：中位数 {OFF:.0f}ms（最近 {len(offs)} 次，测量 RTT 中位数 {statistics.median(r for *_, r in off[-60:]):.0f}ms）")
# 1) Binance
bl = []
for f in sorted(glob.glob(os.path.join(rec, "*_bntrade.csv")))[-2:]:
    for l in open(f):
        a = l.split(","); bl.append(float(a[0]) - OFF - float(a[1]))
bl.sort(); print(f"[1] Binance 成交 -> 本机收到 (ms) 10/50/90/99%: {q(bl)}  n={len(bl)}")
# 2) predict ws
pl = []
for f in sorted(glob.glob(os.path.join(rec, "*_book.jsonl")))[-2:]:
    for l in open(f):
        r = json.loads(l)
        if r.get("src") == "ws": pl.append(r["t"] - OFF - r["u"])
pl.sort(); print(f"[2] predict.fun 盘口更新 -> 本机收到 (ms) 10/50/90/99%: {q(pl)}  n={len(pl)}")
# 3) REST RTT
key = os.environ["PREDICT_API_KEY"].strip()
op = urllib.request.build_opener(urllib.request.ProxyHandler({"https": PROXY} if PROXY else {}))
rt = []
for i in range(30):
    t0 = time.perf_counter()
    try:
        op.open(urllib.request.Request("https://api.predict.fun/v1/markets?first=1", headers={"x-api-key": key, "user-agent": "Mozilla/5.0"}), timeout=20).read()
        rt.append((time.perf_counter() - t0) * 1000)
    except Exception as e:
        print("  err", str(e)[:100])
    time.sleep(0.3)
rt.sort(); print(f"[3] 本机 -> api.predict.fun REST 往返 (ms，keep-alive 未复用) 10/50/90%: {q(rt)[:3]}")
b, p, r = statistics.median(bl), statistics.median(pl), statistics.median(rt)
print(f"\n估算端到端反应延迟（Binance 撮合 -> 订单到达 predict.fun）≈ [1] {b:.0f} + 计算 ~1 + 下单单程 {r/2:.0f} ≈ {b + 1 + r/2:.0f}ms")
print(f"  对照：同机房目标约 5–25ms")
