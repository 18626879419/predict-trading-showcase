"""密钥只从环境变量读取（部署时由启动脚本从 AWS SSM SecureString 注入，不落盘、不打印）。"""
import os


def api_key():
    return os.environ["PREDICT_API_KEY"]


def wallet_pk():
    return os.environ["PF_PK"]
