#!/bin/bash
# systemd 启动脚本：从 SSM 取 API key，直连（不走代理）启动 websocket 录制器
set -euo pipefail
APP=/opt/pf/app
export PF_PROXY=none
export PREDICT_API_KEY="$($APP/venv/bin/python $APP/deploy/get_param.py /app/api_key)"
cd $APP/recorder
exec $APP/venv/bin/python recorder.py --out /opt/pf/rec --ws
