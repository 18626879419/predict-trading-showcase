"""predict.fun 交易接口：JWT 认证、市场信息、下单/查单/撤单、余额、授权、赎回。
依赖 predict-sdk（订单签名、链上授权与赎回）与 requests（长连接）。私钥只在内存中。"""
import json, socket, time
from datetime import datetime, timezone, timedelta
from decimal import Decimal, ROUND_DOWN
import requests
from eth_account import Account
from eth_account.messages import encode_defunct
from predict_sdk import OrderBuilder, ChainId, Side
from predict_sdk.types import LimitHelperInput, BuildOrderInput
import config
try:
    import coincurve                                   # C 实现的 secp256k1：纯签名 ~0.07ms（eth_account ~0.4ms+）
except ImportError:
    coincurve = None

UA = {"user-agent": "pf-live/1.0"}


class RateLimiter:
    """令牌桶（线程安全，进程内所有 Exchange 实例共享）。平台上限 240 次/分钟/key。"""
    def __init__(self, per_min, burst):
        import threading
        self.rate = per_min / 60.0; self.cap = burst; self.tokens = burst; self.t = time.monotonic(); self.lk = threading.Lock()

    def acquire(self):
        """返回等待毫秒数（用于记录限流排队）。"""
        t0 = time.monotonic()
        while True:
            with self.lk:
                now = time.monotonic(); self.tokens = min(self.cap, self.tokens + (now - self.t) * self.rate); self.t = now
                if self.tokens >= 1:
                    self.tokens -= 1; return (now - t0) * 1e3
                wait = (1 - self.tokens) / self.rate
            time.sleep(wait)


# 2026-10-13 实测：平台 250 次/分钟（响应头 ratelimit-policy "rpm";q=250;w=60），且同账户多个 key 共用一个额度。
# 实盘查询实际只用十几次/分钟，下单类在集中下单时排队→ 改为 POST 120（突发 30）+ GET 110 = 230 < 250
RL_GET = RateLimiter(110, 8)
RL_POST = RateLimiter(120, 30)


class ApiError(RuntimeError):
    def __init__(self, status, body):
        super().__init__(f"HTTP {status}: {str(body)[:300]}"); self.status, self.body = status, body


class Exchange:
    def __init__(self, api_key, private_key):
        self.api_key = api_key
        self.acct = Account.from_key(private_key)
        self.address = self.acct.address
        self.builder = OrderBuilder.make(ChainId.BNB_MAINNET, private_key)
        self._cc = coincurve.PrivateKey(bytes.fromhex(private_key[2:] if private_key.startswith("0x") else private_key)) if coincurve else None
        self.http = requests.Session()
        self.http.headers.update({"x-api-key": api_key, "content-type": "application/json", **UA})
        self.jwt = None; self.jwt_at = 0; self.last_rl_ms = 0.0; self.last_use = 0.0; self.last_net = {}
        self._mkt = {}

    # ---------------- HTTP ----------------
    def _req(self, method, path, auth=False, **kw):
        h = {"Authorization": f"Bearer {self.jwt}"} if auth else {}
        self.last_rl_ms = (RL_POST if method == "POST" else RL_GET).acquire()
        # 2026-10-15 网络耗时诊断（只记录）：距上次请求的空闲秒数、是否新建了连接、到收到响应头的耗时
        idle = time.time() - self.last_use if self.last_use else None
        pool = getattr(self, "_pool", None); nc0 = pool.num_connections if pool is not None else None
        conn_retry = False
        try:
            r = self.http.request(method, config.REST + path, headers=h, timeout=10, **kw)
        except requests.exceptions.ConnectionError:
            # 2026-10-15 第 2 步：连接被平台断开（RemoteDisconnected 等）。GET 幂等 → 立即用新连接重试一次；
            # POST 不在这里重试（下单由 buy_limit 按哈希查单后决定是否重发）
            if not (getattr(config, "NET_RETRY", False) and method == "GET"):
                raise
            conn_retry = True
            r = self.http.request(method, config.REST + path, headers=h, timeout=10, **kw)
        self.last_use = time.time()
        self._pool = getattr(r.raw, "_pool", None) or pool               # requests 实际使用的连接池（首次请求后才知道）
        self.last_net = dict(idle_s=round(idle, 1) if idle is not None else None,
                             new_conn=None if nc0 is None else (True if self._pool is not pool else self._pool.num_connections > nc0),
                             hdr_ms=round(r.elapsed.total_seconds() * 1e3, 1), status=r.status_code, retry="conn" if conn_retry else False)
        if r.status_code == 429:                   # 被限流：等 1 秒重试一次
            time.sleep(1.0); (RL_POST if method == "POST" else RL_GET).acquire()
            r = self.http.request(method, config.REST + path, headers=h, timeout=10, **kw); self.last_net["retry"] = "429"
        if r.status_code == 401 and auth:          # JWT 过期 → 重新认证一次
            self.auth(); h = {"Authorization": f"Bearer {self.jwt}"}
            r = self.http.request(method, config.REST + path, headers=h, timeout=10, **kw); self.last_net["retry"] = "401"
        try:
            body = r.json()
        except ValueError:
            body = r.text
        if r.status_code >= 400 or (isinstance(body, dict) and body.get("success") is False):
            raise ApiError(r.status_code, body)
        return body

    def auth(self):
        msg = self._req("GET", "/v1/auth/message")["data"]["message"]
        sig = self.acct.sign_message(encode_defunct(text=msg)).signature.hex()
        if not sig.startswith("0x"): sig = "0x" + sig
        d = self._req("POST", "/v1/auth", json={"signer": self.address, "message": msg, "signature": sig})
        self.jwt = d["data"]["token"]; self.jwt_at = time.time()
        return self.jwt

    def account(self):
        return self._req("GET", "/v1/account", auth=True)["data"]

    # ---------------- 市场 ----------------
    def market(self, market_id, fresh=False):
        m = self._mkt.get(market_id)
        if fresh or not m:
            d = self._req("GET", f"/v1/markets/{market_id}")["data"]
            m = dict(id=d["id"], title=d["title"], status=d["status"], trading=d.get("tradingStatus"),
                     fee_bps=int(d["feeRateBps"]), neg=bool(d["isNegRisk"]), yb=bool(d["isYieldBearing"]),
                     condition_id=d["conditionId"], slug=d.get("categorySlug"),
                     start_price=(d.get("variantData") or {}).get("startPrice"),
                     end_price=(d.get("variantData") or {}).get("endPrice"),
                     resolution=d.get("resolution"),
                     won=[o["indexSet"] for o in d["outcomes"] if o.get("status") == "WON"],
                     tokens={o["indexSet"]: o["onChainId"] for o in d["outcomes"]})
            self._mkt[market_id] = m
        return m

    def market_by_slug(self, slug):
        d = self._req("GET", f"/v1/categories/{slug}")["data"]
        ms = d.get("markets") or []
        return ms[0]["id"] if ms else None

    # ---------------- 订单 ----------------
    @staticmethod
    def to_wei(x, decimals=2):
        """精确十进制转换：先按 decimals 位小数截断，再 ×1e18。避免浮点误差（0.57×1e18 = 0.5699…→ SDK 截成 0.569 被拒）。"""
        q = Decimal(str(x)).quantize(Decimal(1).scaleb(-decimals), rounding=ROUND_DOWN)
        return int(q * (10 ** 18))

    @staticmethod
    def _camel(signed, h):
        sig = signed.signature if str(signed.signature).startswith("0x") else "0x" + signed.signature
        return {"hash": h, "salt": str(signed.salt), "maker": signed.maker, "signer": signed.signer, "taker": signed.taker,
                "tokenId": str(signed.token_id), "makerAmount": str(signed.maker_amount), "takerAmount": str(signed.taker_amount),
                "expiration": int(signed.expiration), "nonce": str(signed.nonce), "feeRateBps": str(signed.fee_rate_bps),
                "side": int(signed.side), "signatureType": int(signed.signature_type), "signature": sig}

    def buy_limit(self, market_id, index_set, price, qty, ttl_s=None, post_only=False, fill_or_kill=False):
        """限价买入 outcome(index_set: 1=Up, 2=Down)。返回 (resp_data, timings_ms)。
        fill_or_kill=True：提交 MARKET + isFillOrKill + isMinAmountOut，签名金额与限价单相同
        （makerAmount = price×qty、takerAmount = qty → 最差均价 = price）；不能全部成交就整单取消，不留挂单。
        平台不支持 LIMIT 单 FOK（实测 400 create_order_fill_or_kill_not_supported）。"""
        if fill_or_kill and post_only:
            raise ValueError("fill_or_kill 与 post_only 不能同时为 True")
        t0 = time.perf_counter()
        m = self.market(market_id)
        if getattr(config, "SENDER_SOCK", None):
            res = self._buy_via_sender(m, index_set, price, qty, ttl_s, post_only, fill_or_kill)
            if res is not None:
                return res
        amt = self.builder.get_limit_order_amounts(LimitHelperInput(
            side=Side.BUY, price_per_share_wei=self.to_wei(round(price, 2)), quantity_wei=self.to_wei(qty, 2)))
        exp = datetime.now(timezone.utc) + timedelta(seconds=ttl_s or config.ORDER_TTL_S)
        order = self.builder.build_order("LIMIT", BuildOrderInput(
            side=Side.BUY, token_id=m["tokens"][index_set], maker_amount=amt.maker_amount, taker_amount=amt.taker_amount,
            fee_rate_bps=m["fee_bps"], expires_at=exp))
        td = self.builder.build_typed_data(order, is_neg_risk=m["neg"], is_yield_bearing=m["yb"])
        h = self.builder.build_typed_data_hash(td)
        if self._cc:                                    # 与 eth_account 签名逐字节一致（已在服务器验证 300/300）
            raw = self._cc.sign_recoverable(bytes.fromhex(h[2:]), hasher=None)
            from predict_sdk.types import SignedOrder
            o2 = self.builder._message_to_order(td.message)
            signed = SignedOrder(salt=o2.salt, maker=o2.maker, signer=o2.signer, taker=o2.taker, token_id=o2.token_id,
                                 maker_amount=o2.maker_amount, taker_amount=o2.taker_amount, expiration=o2.expiration, nonce=o2.nonce,
                                 fee_rate_bps=o2.fee_rate_bps, side=o2.side, signature_type=o2.signature_type,
                                 signature="0x" + (raw[:64] + bytes([raw[64] + 27])).hex())
        else:
            signed = self.builder.sign_typed_data_order(td)
        t1 = time.perf_counter()
        body = {"data": {"order": self._camel(signed, h), "pricePerShare": str(amt.price_per_share),
                         "strategy": "MARKET" if fill_or_kill else "LIMIT", "isFillOrKill": bool(fill_or_kill), "isPostOnly": bool(post_only)}}
        if fill_or_kill:
            body["data"]["isMinAmountOut"] = True
        try:
            d = self._req("POST", "/v1/orders", auth=True, json=body)["data"]
        except requests.exceptions.ConnectionError:
            if not getattr(config, "NET_RETRY", False):
                raise
            d = self._recover_post(h, body)
        t2 = time.perf_counter()
        d.setdefault("orderHash", h)
        return d, dict(sign_ms=(t1 - t0) * 1e3, post_ms=(t2 - t1) * 1e3, rl_ms=getattr(self, "last_rl_ms", 0.0), net=dict(getattr(self, "last_net", {})),
                       maker_amount=int(amt.maker_amount), taker_amount=int(amt.taker_amount))

    def _recover_post(self, h, body):
        """下单 POST 时连接被断开（2026-10-15 第 2 步）：订单可能已被接受。先按哈希查单，查到就当成功；
        查不到（404）才用同一份签名订单重发一次（同一哈希，平台不会重复建单）；重发报错再查一次。"""
        time.sleep(0.3)
        try:
            o = self.order(h)
            self.last_net["recovered"] = "found"
            return {"orderHash": h, "orderId": str(o["id"]), "recovered": "found"}
        except ApiError as e:
            if e.status != 404:
                raise
        try:
            d = self._req("POST", "/v1/orders", auth=True, json=body)["data"]
            d["recovered"] = "reposted"; self.last_net["recovered"] = "reposted"
            return d
        except (ApiError, requests.exceptions.ConnectionError):
            time.sleep(0.3)
            o = self.order(h)                         # 仍查不到 → 抛 404，按下单失败处理
            self.last_net["recovered"] = "found_after_repost"
            return {"orderHash": h, "orderId": str(o["id"]), "recovered": "found_after_repost"}

    # ---------------- Go 下单进程（2026-10-15 第 3 步，config.SENDER_SOCK 开启） ----------------
    def _sender_call(self, msg, timeout=10.0):
        """发一行 JSON 给 Go sender，读一行响应。返回 (响应, 是否已发出)。连不上返回 (None, False) → 调用方走 Python 原路径。"""
        sock = getattr(self, "_ss", None)
        sent = False
        for attempt in range(2):
            try:
                if sock is None:
                    sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM); sock.settimeout(timeout)
                    sock.connect(config.SENDER_SOCK); self._ss = sock; self._sf = sock.makefile("rb")
                sock.sendall((json.dumps(msg) + "\n").encode()); sent = True
                line = self._sf.readline()
                if not line:
                    raise ConnectionError("sender closed")
                return json.loads(line), True
            except OSError:
                try:
                    sock.close()
                except Exception:
                    pass
                self._ss = sock = None
                if sent:                              # 已发出但没拿到响应：订单状态未知，不能换路径重发
                    return None, True
        return None, False

    def _recover_sender(self, h):
        """Go sender POST 网络错误后按哈希查单：查到 → 当成功；两次 404 → None（按下单失败处理，漏记的话对账熔断兜底）。"""
        for wait in (0.5, 1.5):
            time.sleep(wait)
            try:
                o = self.order(h)
                return {"orderHash": h, "orderId": str(o["id"]), "recovered": "found"}
            except ApiError as e:
                if e.status != 404:
                    raise
        return None

    def sender_fok_ok(self, market_id):
        """自检（2026-10-24）：让 Go sender 只构造不提交一笔 fill_or_kill 单，确认提交体为 MARKET + isFillOrKill + isMinAmountOut。
        旧版 sender 会忽略未知字段、把单子当普通限价单挂着 → 必须先自检通过才启用 FOK 下单。未配置 sender（走 Python）视为通过。"""
        if not getattr(config, "SENDER_SOCK", None):
            return True, "python"
        m = self.market(market_id)
        msg = dict(op="build", token=m["tokens"][1], price2=50, qty2=200, fee_bps=int(m["fee_bps"]), ttl_s=125, post_only=False,
                   fill_or_kill=True, neg=False, yb=False, salt="1", exp=int(time.time()) + 300)
        r, _ = self._sender_call(msg, timeout=5.0)
        d = ((r or {}).get("body") or {}).get("data") or {}
        ok = d.get("strategy") == "MARKET" and d.get("isFillOrKill") is True and d.get("isMinAmountOut") is True
        return ok, ("ok" if ok else f"sender 不支持 fill_or_kill：{json.dumps(d.get('strategy'))}/{d.get('isFillOrKill')}/{d.get('isMinAmountOut')}")

    def _buy_via_sender(self, m, index_set, price, qty, ttl_s, post_only, fill_or_kill=False):
        """返回 (data, timings) 或 None（sender 不可用/不支持 → 调用方走 Python 原路径）。"""
        if m["neg"] or m["yb"]:
            return None
        msg = dict(op="buy", token=m["tokens"][index_set], price2=self.to_wei(round(price, 2)) // 10 ** 16,
                   qty2=self.to_wei(qty, 2) // 10 ** 16, fee_bps=int(m["fee_bps"]), ttl_s=int(ttl_s or config.ORDER_TTL_S),
                   post_only=bool(post_only), fill_or_kill=bool(fill_or_kill), neg=bool(m["neg"]), yb=bool(m["yb"]))
        t0 = time.perf_counter()
        self.last_rl_ms = RL_POST.acquire()           # 与 Python 路径共用同一个限流计数（平台 250 次/分钟、同账户共用）
        # 等待要长于 Go 端 HTTP 超时（10 秒），否则 Go 迟到的响应（含订单哈希）收不到（否则已成交的订单会被误判为失败）
        r, sent = self._sender_call(msg, timeout=getattr(config, "SENDER_TIMEOUT_S", 25.0))
        t1 = time.perf_counter()
        if r is None and not sent:
            return None
        if r is None:
            raise ApiError(0, "sender: 已发出但无响应（订单状态未知）")
        recovered = None
        if not r.get("ok"):
            if r.get("unsupported"):
                return None
            if (r.get("status") or 0) == 0 and r.get("hash") and r.get("body") is None:
                recovered = self._recover_sender(r["hash"])  # Go 端网络错误：订单可能已被接受，按哈希查单
            if recovered is None:
                raise ApiError(r.get("status") or 0, r.get("body") or r.get("err"))
        d = recovered or r["data"]; self.last_use = time.time()
        self.last_net = dict(via="go", reused=r.get("reused"), go_post_ms=r.get("post_ms"), sign_us=r.get("sign_us"))
        if recovered:
            self.last_net["recovered"] = recovered["recovered"]
        return d, dict(sign_ms=r.get("sign_us", 0) / 1e3, post_ms=(t1 - t0) * 1e3, rl_ms=self.last_rl_ms, net=dict(self.last_net),
                       maker_amount=int(r["maker_amount"]), taker_amount=int(r["taker_amount"]))

    def order(self, order_hash):
        return self._req("GET", f"/v1/orders/{order_hash}", auth=True)["data"]

    def open_orders(self):
        return self._req("GET", "/v1/orders", auth=True, params={"status": "OPEN", "first": 100})["data"]

    def cancel(self, order_ids):
        return self._req("POST", "/v1/orders/remove", auth=True, json={"data": {"ids": [str(i) for i in order_ids]}})

    def activity(self, first=50):
        return self._req("GET", "/v1/account/activity", auth=True, params={"first": first})["data"]

    def positions(self, **params):
        return self._req("GET", "/v1/positions", auth=True, params=params)["data"]

    def book(self, market_id):
        """REST 盘口（Up 价格计价）：dict(asks=[[p,q]..升序], bids=[[p,q]..降序], u=updateTimestampMs)。"""
        d = self._req("GET", f"/v1/markets/{market_id}/orderbook")["data"]
        return dict(asks=d.get("asks") or [], bids=d.get("bids") or [], u=d.get("updateTimestampMs"))

    # ---------------- 链上 ----------------
    _ERC1155_ABI = [{"name": "balanceOf", "type": "function", "stateMutability": "view",
                     "inputs": [{"name": "account", "type": "address"}, {"name": "id", "type": "uint256"}],
                     "outputs": [{"name": "", "type": "uint256"}]}]

    def ctf_balance(self, token_id):
        """链上 ERC-1155 份额余额（CONDITIONAL_TOKENS），单位：份。"""
        w3 = self.builder._web3
        c = w3.eth.contract(address=w3.to_checksum_address("0x22DA1810B194ca018378464a58f6Ac2B10C9d244"), abi=self._ERC1155_ABI)
        return c.functions.balanceOf(self.address, int(token_id)).call() / 1e18

    def usdt(self):
        return self.builder.balance_of("USDT") / 1e18

    def bnb(self):
        return self.builder._web3.eth.get_balance(self.address) / 1e18

    def approvals_ok(self):
        """只检查 BTC 5m（非 negRisk、非 yield-bearing）买入与赎回实际需要的授权：CTF_EXCHANGE 的 ERC20 额度与 ERC1155 授权。
        Split/NegRisk/YieldBearing 相关授权不需要。"""
        steps = [s for s in self.builder.get_all_approval_steps(is_yield_bearing=False) if s.id.endswith(":CTF_EXCHANGE")]
        return bool(steps) and all(c.satisfied for c in self.builder.check_approvals(steps))

    def set_approvals(self):
        return self.builder.set_approvals(is_yield_bearing=False)

    def redeem(self, market_id, index_set):
        m = self.market(market_id, fresh=True)
        return self.builder.redeem_positions(m["condition_id"], index_set, is_neg_risk=m["neg"], is_yield_bearing=m["yb"])

    def merge(self, market_id, shares):
        """YES+NO 各 shares 份合并成 USDT。返回 (ok: bool, info: str)。shares 向下取整到 1e-6 份后转 wei。"""
        m = self.market(market_id)
        amount = int(Decimal(str(shares)).quantize(Decimal("0.000001"), rounding=ROUND_DOWN) * Decimal(10**18))
        r = self.builder.merge_positions(m["condition_id"], amount, is_neg_risk=bool(m["neg"]), is_yield_bearing=bool(m["yb"]))
        return bool(getattr(r, "success", False)), str(getattr(r, "cause", "") or getattr(r, "receipt", ""))[:200]
