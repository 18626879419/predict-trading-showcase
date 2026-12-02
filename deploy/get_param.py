"""从 AWS SSM Parameter Store 读取 SecureString 并输出到 stdout（供 systemd 启动脚本使用）。
用法：python3 get_param.py /app/api_key   （依赖 EC2 实例角色，不需要在机器上放任何 AWS 凭证）"""
import sys
import boto3
print(boto3.client("ssm", region_name="ap-northeast-1").get_parameter(Name=sys.argv[1], WithDecryption=True)["Parameter"]["Value"], end="")
