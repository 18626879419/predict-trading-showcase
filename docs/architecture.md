# 架构设计

## 进程与职责

| 进程 | 用户 | 职责 | 是否交易 |
|---|---|---|---|
| recorder | pf | 多源行情录制 | 否 |
| controller（Python） | pf | 记账、跟踪成交、撤剩余、链上对账、资金熔断、结算赎回 | 是 |
| sender（Go） | pf | 订单签名与提交，HTTP/2 多线路保温 | 是（只执行） |
| engine（Go，公开版不含策略） | pf | 行情驱动的定价与下单规划，经 socket 通知 controller 登记 | 是 |
| snapshot / check（timer，设计说明） | pf | 快照与例行检查，不下单、不撤单 | 否 |
| console | 独立用户 | 仅 VPN 可达的控制台，只能调用白名单脚本 | 否 |

## 关键交互

（engine 的下单闸门与额度退回逻辑与策略耦合，公开版只保留设计说明。）

```mermaid
sequenceDiagram
  participant E as Go engine
  participant C as Python controller
  participant S as Go sender
  participant X as Exchange
  E->>E: 行情更新 → 定价 → 额度闸门（读 controller 每秒写的闸门文件，过期则不下单）
  E->>X: 提交订单
  E->>C: unix socket 通知（订单哈希、价格、计划数量）
  alt 通知失败
    E->>X: 立即撤单并暂停下单
  end
  C->>X: 跟踪成交 / 到期撤单
  C->>C: 撤单确认 + 宽限期 → 写 done.jsonl
  E->>E: 读取 done.jsonl，退回未成交额度
  C->>S: controller 自己的订单 {"op":"buy",...}
  S->>X: 签名 + POST（走最快线路）
```

## 设计原则

1. **单一事实来源**：资金和持仓以链上与平台数据为准，本地账本只用来加速；对账不一致时封禁该市场，而不是继续交易。
2. **失败即停**：任何不确定状态（socket 不通、闸门文件过期、网络错误导致订单状态未知）都按"不下单"处理。
3. **可回滚**：每次部署前备份二进制和配置（带时间戳后缀），参数修改走人工确认。
4. **观测与交易分离**：监控进程只读，控制台只能通过固定脚本改变状态。

## 部署

- AWS ap-northeast-1，t4g.small（arm64），Ubuntu 24.04，gp3 30GB，强制 IMDSv2，安全组只对指定 IP 开放 SSH。
- `deploy/setup.sh` 是幂等的：安装依赖 → 时钟同步（chrony / Amazon Time Sync）→ 创建系统用户与目录 → 建 venv → 校验 SSM 可读 → 安装 systemd 单元。
- 控制台只监听 VPN 网卡，公网不可达。
