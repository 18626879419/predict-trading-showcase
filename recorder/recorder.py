"""实时录制器：BTC 5m Up/Down 市场盘口 + Binance BTCUSDT 盘口中间价 + Chainlink 1s + 市场逐笔成交。

用法:  python3 recorder.py [--out rec] [--interval 0.5] [--duration 0(秒, 0=不停)] [--ws  盘口改用 websocket，需 API key]
       [--series btc-updown-5m[,eth-updown-5m,bnb-updown-15m...]]（默认只录 BTC 5m；多个系列时 book/tape 行带 "series"，
        Binance 写 *_binance_<sym>.csv / *_bntrade_<sym>.csv，Chainlink 写 *_chainlink_<ASSET>.csv；BTC 单系列保持原文件名）
输出（按 UTC 小时切文件，<out>/YYYYMMDD_HH_*）：
  *_book.jsonl     {"t":本地ms,"mid":marketId,"ws":窗口开始unix,"u":盘口updateTimestampMs,"a":[[p,q]..],"b":[[p,q]..]}
                   价格是 Up(outcome index 1) 的价格；买 Down 的卖价 = 1 - Up 买价
  *_binance.csv    local_ms,bid,ask,bid_qty,ask_qty   （bookTicker，仅在买一/卖一价变化时写）
  *_bntrade.csv    local_ms,trade_ms,price,qty,is_buyer_maker   （aggTrade）
  *_chainlink.csv  unix_sec,close   （2026-10-26 起只有每个窗口开始/结束两点：REST 市场 variantData.startPrice/endPrice，即结算用的 Chainlink 价；
                   之前是 GraphQL assetOhlc 1s）
  *_tape.jsonl     市场逐笔成交（所有交易者；2026-10-26 起来自 REST /v1/orders/matches，每个参与方一行，多 "role":"taker"/"maker"、"src":"rest"）
2026-10-26：graphql.predict.fun 被 Cloudflare 拦截（403），市场查询/开收盘价/成交改走 api.predict.fun REST（需 PREDICT_API_KEY）。
  *_clock.csv      local_ms,offset_ms,rtt_ms   （本地时钟 - Binance 服务器时钟，回测对齐用）
"""
import argparse, json, os, signal, sys, threading, time
from datetime import datetime, timezone

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from common import ws_proxy_kwargs, _opener
import urllib.error, urllib.parse, urllib.request

stop = threading.Event()
LEVELS = 20
SERIES = ["btc-updown-5m"]                  # 由 --series 设置
PERIOD = lambda sr: int(sr.rsplit("-", 1)[1][:-1]) * 60
ASSETS = lambda: sorted({sr.split("-")[0].upper() for sr in SERIES})
MULTI = lambda: SERIES != ["btc-updown-5m"]


class Rotating:
    """按 UTC 小时滚动的追加写文件。"""
    def __init__(self, out, suffix):
        self.out, self.suffix, self.key, self.f, self.lock = out, suffix, None, None, threading.Lock()

    def write(self, line):
        key = datetime.now(timezone.utc).strftime("%Y%m%d_%H")
        with self.lock:
            if key != self.key:
                if self.f: self.f.close()
                self.f = open(os.path.join(self.out, f"{key}_{self.suffix}"), "a", buffering=1)
                self.key = key
            self.f.write(line)


def now_ms():
    return int(time.time() * 1000)


def api_key():
    return os.environ["PREDICT_API_KEY"]


def rest(path, params=None):
    """api.predict.fun REST GET（2026-10-26 替代被 Cloudflare 拦截的 GraphQL）。"""
    url = "https://api.predict.fun" + path + ("?" + urllib.parse.urlencode(params) if params else "")
    req = urllib.request.Request(url, headers={"x-api-key": api_key(), "user-agent": "pf-recorder/1.0"})
    with _opener.open(req, timeout=15) as r:
        return json.load(r)


_market_cache = {}                          # (series, ws) -> mid；没找到的记 (None, 时间)，30 秒后再查
def market_for_window(ws, series="btc-updown-5m"):
    k = (series, ws)
    v = _market_cache.get(k)
    if isinstance(v, tuple) and time.time() - v[1] < 30: return None
    if v is None or isinstance(v, tuple):
        try:
            ms = (rest(f"/v1/categories/{series}-{ws}").get("data") or {}).get("markets") or []
        except urllib.error.HTTPError as e:
            if e.code != 404: raise
            ms = []
        _market_cache[k] = str(ms[0]["id"]) if ms else (None, time.time())
        v = _market_cache[k]
    return v if isinstance(v, str) else None


def current_markets(back=0, ahead=1):
    """各系列 当前窗口（及前/后若干个）的 (series, ws, mid)。"""
    out = []
    for sr in SERIES:
        P = PERIOD(sr); ws0 = int(time.time()) // P * P
        for ws in range(ws0 - back * P, ws0 + ahead * P + 1, P):
            mid = market_for_window(ws, sr)
            if mid: out.append((sr, ws, mid))
    return out


def book_loop(out, interval, log):
    from common import gql                  # 仅非 --ws 模式用（GraphQL 2026-10-26 起被拦，线上用 --ws）
    w = Rotating(out, "book.jsonl")
    q = 'query($m:ID!){market(id:$m){orderbook{updateTimestampMs asks bids}}}'
    last_u = None
    while not stop.is_set():
        t0 = time.time()
        try:
            ws = int(t0) // 300 * 300
            mid = market_for_window(ws)
            if mid:
                ob = gql(q, {"m": mid}, retries=1)["market"]["orderbook"]
                if ob and ob["updateTimestampMs"] != last_u:
                    last_u = ob["updateTimestampMs"]
                    w.write(json.dumps({"t": now_ms(), "mid": mid, "ws": ws, "u": ob["updateTimestampMs"],
                                        "a": ob["asks"][:LEVELS], "b": ob["bids"][:LEVELS]}) + "\n")
        except Exception as e:
            log(f"book err {str(e)[:150]}")
        stop.wait(max(0.0, interval - (time.time() - t0)))


def ws_book_loop(out, log, conns=3):
    """predict.fun websocket 盘口（需 API key）。写入与 book_loop 相同格式，额外带 "src":"ws"。
    2026-10-28：开 conns 条并行连接，按 mid 的 updateTimestampMs ≤ 已写入则丢弃（与实盘 trader 一致），行内 k=胜出连接序号。"""
    import websocket
    key = api_key()
    w = Rotating(out, "book.jsonl")
    last_u, lk = {}, threading.Lock()
    win, dup = [0] * conns, [0] * conns

    def run_conn(k):
        subs, req = {}, [0]  # mid -> (series, ws)

        def send_sub(app, method, mid):
            req[0] += 1
            app.send(json.dumps({"method": method, "requestId": req[0], "params": [f"predictOrderbook/{mid}"]}))

        def manage(app):
            while not stop.is_set() and app.sock and app.sock.connected:
                try:
                    want = {str(mid): (sr, ws) for sr, ws, mid in current_markets(0, 1)}
                    for mid in [m for m in subs if m not in want]:
                        send_sub(app, "unsubscribe", mid); subs.pop(mid)
                    for mid, ws in want.items():
                        if mid not in subs:
                            send_sub(app, "subscribe", mid); subs[mid] = ws
                except Exception as e:
                    log(f"ws{k} manage err {str(e)[:150]}")
                stop.wait(1)

        def on_msg(app, msg):
            t = now_ms(); d = json.loads(msg)
            if d.get("type") != "M":
                if d.get("success") is False: log(f"ws{k} resp err {msg[:200]}")
                return
            topic = d.get("topic", "")
            if topic == "heartbeat":
                app.send(json.dumps({"method": "heartbeat", "data": d["data"]})); return
            if topic.startswith("predictOrderbook/"):
                x = d["data"]; mid = topic.split("/", 1)[1]; u = x["updateTimestampMs"]
                if isinstance(u, (int, float)):
                    with lk:
                        if u <= last_u.get(mid, -1):
                            dup[k] += 1; return
                        last_u[mid] = u; win[k] += 1
                sr, ws = subs.get(mid, (None, None))
                row = {"t": t, "mid": mid, "ws": ws, "u": u, "a": x["asks"][:LEVELS], "b": x["bids"][:LEVELS], "src": "ws", "k": k}
                if MULTI(): row["series"] = sr
                w.write(json.dumps(row) + "\n")

        def on_open(app):
            subs.clear()
            threading.Thread(target=manage, args=(app,), daemon=True).start()

        backoff = 1
        while not stop.is_set():
            app = websocket.WebSocketApp("wss://ws.predict.fun/ws", header=[f"x-api-key: {key}"], on_open=on_open,
                                         on_message=on_msg, on_error=lambda _, e: log(f"predict ws{k} err {str(e)[:150]}"))
            threading.Thread(target=lambda: (stop.wait(), app.close()), daemon=True).start()
            t0 = time.time()
            app.run_forever(**ws_proxy_kwargs())
            if not stop.is_set():
                backoff = 1 if time.time() - t0 > 60 else min(60, backoff * 2)
                log(f"predict ws{k} reconnect in {backoff}s"); time.sleep(backoff)

    for k in range(conns):
        threading.Thread(target=run_conn, args=(k,), daemon=True).start()
    while not stop.is_set():
        stop.wait(300)
        log(f"ws_stats conns={conns} win={win} dup={dup}")


def binance_loop(out, log):
    import websocket
    syms = [a.lower() + "usdt" for a in ASSETS()]
    sfx = lambda sym: "" if not MULTI() else f"_{sym}"
    wb = {sym: Rotating(out, f"binance{sfx(sym)}.csv") for sym in syms}; wt = {sym: Rotating(out, f"bntrade{sfx(sym)}.csv") for sym in syms}
    last = {}

    def on_msg(_, msg):
        t = now_ms()
        d = json.loads(msg); s, x = d.get("stream", ""), d.get("data", {}); sym = s.split("@")[0]
        if s.endswith("@bookTicker"):
            k = (x["b"], x["a"])
            if k != last.get(sym):
                last[sym] = k
                wb[sym].write(f"{t},{x['b']},{x['a']},{x['B']},{x['A']}\n")
        elif s.endswith("@aggTrade"):
            wt[sym].write(f"{t},{x['T']},{x['p']},{x['q']},{int(x['m'])}\n")

    url = "wss://stream.binance.com:9443/stream?streams=" + "/".join(f"{sym}@bookTicker/{sym}@aggTrade" for sym in syms)
    while not stop.is_set():
        app = websocket.WebSocketApp(url, on_message=on_msg,
                                     on_error=lambda _, e: log(f"binance ws err {str(e)[:150]}"))
        threading.Thread(target=lambda: (stop.wait(), app.close()), daemon=True).start()
        app.run_forever(ping_interval=20, ping_timeout=10, **ws_proxy_kwargs())
        if not stop.is_set():
            log("binance ws reconnect"); time.sleep(2)


def chainlink_loop(out, log):
    """2026-10-26：GraphQL 1s 价格不可用，改为每个窗口写开盘（startPrice @ws）和收盘（endPrice @ws+周期）两点，即平台结算用的 Chainlink 价。"""
    ws_ = {a: Rotating(out, "chainlink.csv" if not MULTI() else f"chainlink_{a}.csv") for a in ASSETS()}
    done = set()                            # (asset, unix_sec)
    while not stop.is_set():
        try:
            for sr, ws, mid in current_markets(1, 0):
                a, P = sr.split("-")[0].upper(), PERIOD(sr)
                if (a, ws) in done and (a, ws + P) in done: continue
                vd = (rest(f"/v1/markets/{mid}").get("data") or {}).get("variantData") or {}
                for t, k in ((ws, "startPrice"), (ws + P, "endPrice")):
                    if vd.get(k) is not None and (a, t) not in done:
                        ws_[a].write(f"{t},{vd[k]}\n"); done.add((a, t))
        except Exception as e:
            log(f"chainlink err {str(e)[:150]}")
        if len(done) > 100000: done.clear()
        stop.wait(10)


def tape_loop(out, log):
    """2026-10-26 改走 REST /v1/orders/matches：每笔撮合拆成 taker + 各 maker 各一行，字段同原 GraphQL matchEventLog
    （transactionHash/amountFilled/priceExecuted/quoteType BID|ASK/timestamp/outcome.index/account.address），name 为空。"""
    w = Rotating(out, "tape.jsonl")
    seen = set()
    while not stop.is_set():
        try:
            for sr, wsx, mid in current_markets(1, 0):
                cur = None
                for _ in range(5):                  # 最多 5 页（500 笔），遇到已记录的就停
                    q = {"marketId": mid, "first": 100}
                    if cur: q["after"] = cur
                    d = rest("/v1/orders/matches", q)
                    ms = d.get("data") or []; new = False
                    for m in ms:
                        for role, x in [("taker", m["taker"])] + [("maker", y) for y in m.get("makers") or []]:
                            k = (m["transactionHash"], x["hash"], role)
                            if k in seen: continue
                            seen.add(k); new = True
                            row = {"t": now_ms(), "mid": mid, "ws": wsx, **({"series": sr} if MULTI() else {}),
                                   "transactionHash": m["transactionHash"], "amountFilled": x["amount"], "priceExecuted": x["price"],
                                   "quoteType": x["quoteType"].upper(), "timestamp": m["executedAt"],
                                   "outcome": {"index": x["outcome"]["indexSet"]}, "account": {"address": x["signer"], "name": None},
                                   "role": role, "order_hash": x["hash"], "src": "rest"}
                            w.write(json.dumps(row) + "\n")
                    cur = d.get("cursor")
                    if not ms or not cur or not new: break
        except Exception as e:
            log(f"tape err {str(e)[:150]}")
        if len(seen) > 500000: seen.clear()
        stop.wait(10)


def clock_loop(out, log):
    from common import http_json
    w = Rotating(out, "clock.csv")
    while not stop.is_set():
        try:
            best = None
            for _ in range(3):
                t0 = time.time() * 1000
                st = http_json("https://api.binance.com/api/v3/time", timeout=10)["serverTime"]
                t1 = time.time() * 1000
                if best is None or t1 - t0 < best[1]: best = ((t0 + t1) / 2 - st, t1 - t0)
            w.write(f"{now_ms()},{best[0]:.0f},{best[1]:.0f}\n")
        except Exception as e:
            log(f"clock err {str(e)[:150]}")
        stop.wait(60)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "rec"))
    ap.add_argument("--interval", type=float, default=0.5)
    ap.add_argument("--duration", type=float, default=0)
    ap.add_argument("--ws", action="store_true", help="盘口改用 predict.fun websocket（需 API key），替代 GraphQL 轮询")
    ap.add_argument("--series", default="btc-updown-5m", help="逗号分隔的市场系列")
    ap.add_argument("--ws_conns", type=int, default=3, help="predict 盘口 ws 并行连接数（取最先到达，2026-10-28）")
    a = ap.parse_args()
    global SERIES
    SERIES = a.series.split(",")
    if a.ws is False and MULTI(): sys.exit("多系列只支持 --ws")
    os.makedirs(a.out, exist_ok=True)
    lw = Rotating(a.out, "recorder.log")
    log = lambda m: lw.write(f"{datetime.now(timezone.utc).isoformat()} {m}\n")
    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    signal.signal(signal.SIGINT, lambda *_: stop.set())
    ths = [threading.Thread(target=f, args=args, daemon=True) for f, args in
           [(ws_book_loop, (a.out, log, a.ws_conns)) if a.ws else (book_loop, (a.out, a.interval, log)), (binance_loop, (a.out, log)),
            (chainlink_loop, (a.out, log)), (tape_loop, (a.out, log)), (clock_loop, (a.out, log))]]
    for t in ths: t.start()
    log(f"started pid={os.getpid()}")
    t_end = time.time() + a.duration if a.duration else None
    while not stop.is_set():
        if t_end and time.time() > t_end: stop.set()
        stop.wait(1)
    log("stopping"); time.sleep(1.5)


if __name__ == "__main__":
    main()
