"""风控闸门与熔断。状态持久化到 STATE_FILE；永久熔断写 KILL 文件，需人工删除才能恢复。"""
import json, os, threading, time
from datetime import datetime, timezone
import config


def _today():
    return datetime.now(timezone.utc).strftime("%Y-%m-%d")


class Risk:
    def __init__(self, limits=None, state_file=None, kill_file=None):
        self.L = dict(limits or config.LIMITS)
        self.state_file = state_file or config.STATE_FILE
        self.kill_file = kill_file or config.KILL_FILE
        self.s = dict(daily={}, total_realized=0.0, market_spent={}, open_cost={}, consec_fail=0, paused_until=0)
        if os.path.exists(self.state_file):
            with open(self.state_file) as f:
                self.s.update(json.load(f))
        self.s.setdefault("engine_spent", {})
        self.order_ts = []
        self.blocked = set()             # 漏记成交的市场：不再下新单（替代自动熔断，避免对账异常时误停全局）
        self._lk = threading.RLock()     # 多线程（下单/对账/结算）都会记账

    # ---------- 持久化 ----------
    def save(self):
        with self._lk:
            self._save()

    def _save(self):
        os.makedirs(os.path.dirname(self.state_file) or ".", exist_ok=True)
        tmp = self.state_file + ".tmp"
        with open(tmp, "w") as f:
            json.dump(self.s, f); f.flush(); os.fsync(f.fileno())
        os.replace(tmp, self.state_file)

    def killed(self):
        return os.path.exists(self.kill_file)

    def kill(self, reason):
        os.makedirs(os.path.dirname(self.kill_file) or ".", exist_ok=True)
        with open(self.kill_file, "w") as f:
            f.write(f"{datetime.now(timezone.utc).isoformat()} {reason}\n")

    def block(self, market_id):
        self.blocked.add(str(market_id))

    # ---------- 闸门 ----------
    def allow(self, market_id, want_usd, bnb_balance, now=None):
        """返回 (允许的金额 USD, 原因)。允许金额为 0 表示拒绝。"""
        now = now or time.time()
        L, s = self.L, self.s
        if self.killed():
            return 0.0, "killed"
        if str(market_id) in self.blocked:
            return 0.0, "blocked_untracked"
        if now < s["paused_until"]:
            return 0.0, "paused_after_failures"
        if L.get("daily_loss_stop") is not None and s["daily"].get(_today(), 0.0) <= -L["daily_loss_stop"]:
            return 0.0, "daily_loss_stop"
        if L.get("total_loss_kill") is not None and s["total_realized"] <= -L["total_loss_kill"]:
            self.kill(f"total_realized={s['total_realized']:.2f}")
            return 0.0, "killed"
        if bnb_balance is not None and bnb_balance < L["min_bnb"]:
            return 0.0, "low_bnb"
        self.order_ts = [t for t in self.order_ts if now - t < 60]
        if len(self.order_ts) >= L["max_orders_per_min"]:
            return 0.0, "rate_limit"
        room = min(L["max_order_usd"],
                   L["max_market_usd"] - s["market_spent"].get(str(market_id), 0.0),
                   L["max_open_usd"] - sum(s["open_cost"].values()),
                   want_usd)
        if room < getattr(config, "MIN_ORDER_USD", 0.5):   # 低于平台最小下单额
            return 0.0, "limit_reached"
        return room, "ok"

    def allow_engine(self, market_id, want_usd, bnb_balance, now=None):
        """Go 引擎订单的额度：同 allow 的熔断/暂停/漏记封市场/当日止损/gas/每分钟下单数/总持仓检查，
        每场独立计数 engine_spent ≤ ENGINE_MAX_PER_MARKET_USD，单笔 ≤ ENGINE_ORDER_USD。"""
        now = now or time.time()
        L, s = self.L, self.s
        if self.killed(): return 0.0, "killed"
        if str(market_id) in self.blocked: return 0.0, "blocked_untracked"
        if now < s["paused_until"]: return 0.0, "paused_after_failures"
        if L.get("daily_loss_stop") is not None and s["daily"].get(_today(), 0.0) <= -L["daily_loss_stop"]:
            return 0.0, "daily_loss_stop"
        if bnb_balance is not None and bnb_balance < L["min_bnb"]: return 0.0, "low_bnb"
        self.order_ts = [t for t in self.order_ts if now - t < 60]
        if len(self.order_ts) >= L["max_orders_per_min"]: return 0.0, "rate_limit"
        room = min(config.ENGINE_ORDER_USD,
                   config.ENGINE_MAX_PER_MARKET_USD - s["engine_spent"].get(str(market_id), 0.0),
                   L["max_open_usd"] - sum(s["open_cost"].values()),
                   want_usd)
        if room < getattr(config, "MIN_ORDER_USD", 0.5):
            return 0.0, "engine_limit"
        return room, "ok"

    def on_engine_fill(self, market_id, cost_usd):
        with self._lk:
            m = str(market_id)
            self.s["engine_spent"][m] = self.s["engine_spent"].get(m, 0.0) + cost_usd
            self.s["open_cost"][m] = self.s["open_cost"].get(m, 0.0) + cost_usd
            self.save()

    # ---------- 事件 ----------
    def on_order_sent(self, now=None):
        self.order_ts.append(now or time.time())

    def pause(self, secs, now=None):
        """暂停所有新订单 secs 秒（如权益跌到 EQUITY_PAUSE 时暂停，不熔断）。"""
        with self._lk:
            now = now or time.time()
            self.s["paused_until"] = max(self.s["paused_until"], now + secs)
            self.save()

    def on_order_result(self, ok, now=None):
        with self._lk:
            now = now or time.time()
            if ok:
                self.s["consec_fail"] = 0
            else:
                self.s["consec_fail"] += 1
                if self.s["consec_fail"] >= self.L["max_consec_fail"]:
                    self.s["paused_until"] = now + self.L["fail_pause_s"]; self.s["consec_fail"] = 0
            self.save()

    def on_fill(self, market_id, cost_usd):
        with self._lk:
            m = str(market_id)
            self.s["market_spent"][m] = self.s["market_spent"].get(m, 0.0) + cost_usd
            self.s["open_cost"][m] = self.s["open_cost"].get(m, 0.0) + cost_usd
            self.save()

    def on_settle(self, market_id, realized_pnl):
        with self._lk:
            m = str(market_id)
            self.s["open_cost"].pop(m, None)
            d = _today()
            self.s["daily"][d] = self.s["daily"].get(d, 0.0) + realized_pnl
            self.s["total_realized"] += realized_pnl
            if self.L.get("total_loss_kill") is not None and self.s["total_realized"] <= -self.L["total_loss_kill"]:
                self.kill(f"total_realized={self.s['total_realized']:.2f}")
            self.save()
