#!/bin/bash
# Go 下单 sidecar 启动脚本：密钥从 AWS SSM SecureString 读取后只放进进程环境变量（不落盘、不打印）
G=/opt/pf/app/deploy/get_param.py; PY=/opt/pf/app/venv/bin/python
export PREDICT_API_KEY="$($PY $G "${PF_PARAM_API_KEY:?}")"; export PF_PK="$($PY $G "${PF_PARAM_WALLET_PK:?}")"
exec "$(dirname "$0")/bin/sender" "$@"
