#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# 熔断线覆盖文件（/opt/pf/live/floor.json，网页控制台写入）的读侧：
# 文件内容 {"floor": 100, "t": "2026-01-01T00:00:00+00:00", "by": "console"}。
# 实盘每轮用 effective() 取当前熔断线：覆盖文件合法就用它，否则回落 config.EQUITY_FLOOR。
# 只用标准库，对外函数一律不抛异常——坏文件不能把实盘搞挂。
import json
import math
import os

import config

FLOOR_MIN = 1       # 允许的熔断线下限（含）
FLOOR_MAX = 1_000_000    # 允许的熔断线上限（含）


def path(state_dir=None):
    # 覆盖文件固定放 STATE_DIR 下，测试时可显式传目录
    return os.path.join(state_dir or config.STATE_DIR, 'floor.json')


def read(state_dir=None):
    """读覆盖文件 → (值 or None, 状态)；状态 ∈ {'ok', 'missing', 'invalid'}。"""
    try:
        p = path(state_dir)
    except Exception:
        return None, 'invalid'
    try:
        with open(p, 'r', encoding='utf-8') as f:
            data = json.load(f)
    except FileNotFoundError:
        return None, 'missing'
    except Exception:
        return None, 'invalid'
    v = data.get('floor') if isinstance(data, dict) else None
    # bool 是 int 的子类，要单独排除；字符串 "120" 一律不认
    if isinstance(v, bool) or not isinstance(v, (int, float)):
        return None, 'invalid'
    try:
        v = float(v)
    except Exception:
        return None, 'invalid'
    if not math.isfinite(v) or v < FLOOR_MIN or v > FLOOR_MAX:
        return None, 'invalid'
    return v, 'ok'


def effective(cfg=None, state_dir=None):
    """当前生效的熔断线 → (值, 'console' | 'config')。"""
    cfg = cfg if cfg is not None else config
    try:
        v, st = read(state_dir)
        if st == 'ok':
            return v, 'console'
    except Exception:
        pass    # 覆盖层出任何问题都退回配置默认值
    try:
        return getattr(cfg, 'EQUITY_FLOOR', None), 'config'
    except Exception:
        return None, 'config'
