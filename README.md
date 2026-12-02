# predict-trading-showcase

一个面向链上预测市场（predict.fun，BNB 链，5 分钟 BTC 涨跌市场）的**低延迟交易系统工程实践**：多源行情录制、Go 下单 sidecar（EIP-712 签名 + HTTP/2 多线路择优）、Python 控制面与资金熔断、监控快照与例行检查、AWS 东京单机部署与权限隔离。

> **公开版说明**：本仓库只展示工程实现。信号、定价模型、阈值、仓位规则、回测结论与收益数据均已移除（见 [SANITIZE_REPORT.md](SANITIZE_REPORT.md)）。实盘仅为小额验证，**不代表策略有效**：样本外检验没有确认稳定优势，相关经验见 [docs/lessons.md](docs/lessons.md)。

**English summary**: Engineering showcase of a low-latency trading stack for an on-chain prediction market: multi-source market-data recorder, a Go order-sending sidecar (EIP-712 signing, HTTP/2 multi-lane latency selection), a Python controller with kill-switch and equity circuit breaker, read-only monitoring, and a hardened single-host AWS deployment. Strategy logic and results are intentionally removed.

## 架构

```mermaid
flowchart LR
  subgraph Data[行情]
    BN[Binance 现货/永续 bookTicker · aggTrade]
    CL[结算参考价]
    PB[predict 盘口 ws ×3 取最先到达]
  end
  Data --> REC[recorder<br/>按小时滚动 jsonl/csv.gz]
  REC --> RP[(录制数据)]
  Data --> ENG[Go engine<br/>feed · model]
  CTRL[Python controller<br/>记账 · 对账 · 熔断 · 结算赎回] -- unix socket JSON --> SND[Go sender<br/>EIP-712 签名 · HTTP/2 多线路]
  ENG -- 订单通知 --> CTRL
  SND --> EX[(exchange REST)]
  CTRL --> LED[(ledger / risk_state)]
  LED --> SNAP[snapshot / check<br/>只读定时任务（设计说明）]
  SNAP --> WEB[控制台（仅 VPN 可达）]
  KILL{{KILL 文件 / floor.json}} -.-> CTRL
```

## 模块

| 目录 | 内容 | 语言 |
|---|---|---|
| `engine/eip712` | CTF Exchange 订单 EIP-712 哈希与 secp256k1 签名，与官方 Python SDK 逐字节对拍 | Go |
| `engine/predict` | REST 客户端：JWT（EIP-191）认证、HTTP/2 长连接保温、**多条独立连接测速择优**、下单/撤单 | Go |
| `engine/feed` | Binance 现货/永续 bookTicker（中间价历史、实现波动率）、盘口 ws、按小时 gzip 轻量录制 | Go |
| `engine/model` | 手续费模型、逐档吃单规划（额度裁剪、最小下单额）；不含定价模型 | Go |
| `engine/cmd/sender` | 下单 sidecar：Unix socket 行协议，Python 只发"买什么"，Go 负责签名和提交 | Go |
| `engine/cmd/probe` | 安全测速（0.01 价位 post-only 挂单即撤，不会成交）：测量提交 → 平台接受的延迟 | Go |
| `controller` | 交易接口（限流、签名、查单、赎回）、风控闸门与熔断、熔断线覆盖文件读侧 | Python |
| `recorder` | 多源行情录制、时钟偏差记录、延迟拆解 | Python |
| `ops` | 受控的"开启实盘"脚本（root 所有、无参数、sudoers 白名单） | Bash |
| `deploy` | EC2 初始化、systemd 单元、SSM 取密钥、最小权限 IAM 示例（**仅作示例**，策略进程未发布，不能直接一键部署） | Bash / systemd |

## 技术栈

Go（net/http HTTP/2、gorilla/websocket、secp256k1、keccak）· Python 3（requests、websocket-client、eth-account、coincurve）· AWS EC2 Graviton / SSM Parameter Store / IAM 实例角色 · systemd（timer、DynamicUser、MemoryMax、sandbox）· Tailscale

## 运行

```bash
# Go：编译与单元测试（已验证：go vet / go build / go test 通过）
cd engine && go test ./...

# Python：语法检查（已验证）
python3 -m py_compile controller/*.py recorder/*.py deploy/*.py

# 录制器（公开版环境未验证；需要平台 API key，只从环境变量读取）
export PREDICT_API_KEY=...
python3 recorder/recorder.py --out rec --ws

# 控制面配置（未验证）
cp controller/config.example.py controller/config.py
```

`engine/eip712` 的 SDK 对拍向量（`testdata/vectors.json`）没有随仓库发布，缺少向量时测试会自动跳过；可以用官方 Python SDK 生成后通过 `PF_VECTORS` 指定。

更多：[技术亮点](docs/highlights.md) · [架构设计](docs/architecture.md) · [踩坑与教训](docs/lessons.md)

## 声明

个人工程实践，与 predict.fun、Binance、Chainlink 等平台无任何关联；不构成投资建议。

## License

MIT
