"""运行参数与风控限额（示例）。复制为 config.py 后按需修改；风控限额修改需人工确认，不要在运行时改。
策略相关参数（信号阈值、模型参数、仓位规则）已从公开版移除。"""
import os

# --- 路径 ---
STATE_DIR = os.environ.get("PF_STATE_DIR", "/opt/pf/live")
KILL_FILE = os.path.join(STATE_DIR, "KILL")              # 存在即停止下单，需人工删除才能恢复
STATE_FILE = os.path.join(STATE_DIR, "risk_state.json")

# --- 接口 ---
REST = "https://api.predict.fun"

# --- 风控限额（示例值） ---
LIMITS = dict(
    max_order_usd=1.0,        # 单笔订单
    max_market_usd=2.0,       # 单个市场累计投入
    max_open_usd=20.0,        # 同时持仓（未结算成本合计）
    daily_loss_stop=None,     # 当日止损；None 关闭
    total_loss_kill=None,     # 累计亏损熔断；None 关闭
    max_orders_per_min=60,    # 客户端下单限流
    max_consec_fail=5,        # 连续下单失败 → 暂停
    fail_pause_s=600,
    min_bnb=0.001,            # gas 余额低于此值停止下单（保留赎回 gas）
)

# --- 按资金熔断（不依赖记账）：USDT + 未结算持仓成本 ≤ EQUITY_FLOOR → 写 KILL ---
EQUITY_FLOOR = 10.0
EQUITY_PAUSE = None       # 低于此值暂停新订单（不熔断）；None 关闭

ORDER_TTL_S = 125         # 平台要求 LIMIT 单 ≥2 分钟；未成交部分靠主动撤单
SENDER_SOCK = os.path.join(STATE_DIR, "send.sock")   # Go 下单 sidecar；None = Python 直接下单

ENGINE_ORDER_USD = 1.0           # Go 引擎单笔
ENGINE_MAX_PER_MARKET_USD = 2.0  # Go 引擎每市场
