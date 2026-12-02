"""公共工具：代理、GraphQL、Chainlink 1s 价格。"""
import json, math, os, time, urllib.request

PROXY = os.environ.get("PF_PROXY", "none")
if PROXY.lower() in ("", "none", "direct"):  # 服务器上直连：PF_PROXY=none
    PROXY = None
GQL_URL = "https://graphql.predict.fun/graphql"
HEADERS = {"content-type": "application/json", "origin": "https://predict.fun",
           "referer": "https://predict.fun/", "user-agent": "Mozilla/5.0"}
_opener = urllib.request.build_opener(urllib.request.ProxyHandler({"https": PROXY, "http": PROXY} if PROXY else {}))


def ws_proxy_kwargs():
    """websocket-client run_forever 的代理参数；直连时为空。"""
    if not PROXY: return {}
    host, port = PROXY.replace("http://", "").split(":")
    return dict(http_proxy_host=host, http_proxy_port=int(port), proxy_type="http")


def https_conn(host, timeout=20):
    """长连接 HTTPSConnection（有代理则走 CONNECT 隧道）。"""
    import http.client
    if not PROXY: c = http.client.HTTPSConnection(host, 443, timeout=timeout)
    else:
        ph, pp = PROXY.replace("http://", "").split(":")
        c = http.client.HTTPSConnection(ph, int(pp), timeout=timeout); c.set_tunnel(host, 443)
    c.connect(); return c
CHAINLINK_FEED = {"BTC": "1", "ETH": "2", "BNB": "3"}  # assetOhlc priceFeedId
HERE = os.path.dirname(os.path.abspath(__file__))


def http_json(url, body=None, timeout=30, headers=None):
    req = urllib.request.Request(url, data=json.dumps(body).encode() if body is not None else None,
                                 headers=headers or {"user-agent": "Mozilla/5.0"})
    with _opener.open(req, timeout=timeout) as r:
        return json.load(r)


def gql(query, variables=None, retries=4):
    for i in range(retries):
        try:
            d = http_json(GQL_URL, {"query": query, "variables": variables or {}}, headers=HEADERS)
            if d.get("errors"):
                raise RuntimeError(str(d["errors"])[:300])
            return d["data"]
        except Exception:
            if i == retries - 1:
                raise
            time.sleep(1 + i)


Q_OHLC = """query($id:ID!,$to:Int!){assetOhlc(priceFeedId:$id,resolution:_1s,countback:1000,toTimestamp:$to,provider:CHAINLINK){
 data{edges{node{timestamp close}}}}}"""


def chainlink_1s(asset, t_from, t_to):
    """返回 {unix_sec: close}，区间 [t_from, t_to]，每次请求最多 1000 根。"""
    out, to = {}, int(t_to)
    while to >= t_from:
        edges = gql(Q_OHLC, {"id": CHAINLINK_FEED[asset], "to": to})["assetOhlc"]["data"]["edges"]
        if not edges:
            break
        for e in edges:
            out[int(e["node"]["timestamp"])] = e["node"]["close"]
        to = int(edges[0]["node"]["timestamp"]) - 1
    return {t: p for t, p in out.items() if t_from <= t <= t_to}


def load_chainlink_cached(asset, t_from, t_to, cache_dir=None):
    """按 UTC 天缓存到 backtest/cache/chainlink_<asset>_<YYYYMMDD>.csv。"""
    from datetime import datetime, timezone
    cache_dir = cache_dir or os.path.join(HERE, "cache")
    os.makedirs(cache_dir, exist_ok=True)
    px = {}
    day0 = int(t_from) // 86400 * 86400
    for d in range(day0, int(t_to) + 1, 86400):
        tag = datetime.fromtimestamp(d, timezone.utc).strftime("%Y%m%d")
        f = os.path.join(cache_dir, f"chainlink_{asset}_{tag}.csv")
        complete = d + 86400 <= time.time() - 120
        if os.path.exists(f):
            for line in open(f):
                t, p = line.split(",")
                px[int(t)] = float(p)
            continue
        data = chainlink_1s(asset, d, min(d + 86399, int(time.time()) - 2))
        if complete:
            with open(f, "w") as fo:
                for t in sorted(data):
                    fo.write(f"{t},{data[t]}\n")
        px.update(data)
    return px


