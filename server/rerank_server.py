"""
Cross-encoder 重排序推理服务（常驻子进程，stdin/stdout JSON Lines 协议）。

用途：供 Go 侧 SubprocessReranker 通过 os/exec 启动，替换 LLM prompt 重排序。
模型：cross-encoder/ms-marco-MiniLM-L-4-v2（~80MB），轻量 cross-encoder。

通信协议（JSON Lines）：
  输入（stdin） → {"query": "...", "passages": [{"id": 0, "text": "..."}, ...]}
  输出（stdout）→ {"order": [2, 0, 1], "scores": [0.92, 0.45, 0.12]}
  不适用（stdout）→ {"skipped": true}
  错误输出（stdout）→ {"error": "message"}

环境变量：
  RERANK_MODEL      模型名或本地路径，默认 cross-encoder/ms-marco-MiniLM-L-4-v2
  RERANK_DEVICE     推理设备，默认 cpu（可用 cuda / mps）
"""

from __future__ import annotations

import hashlib
import json
import math
from collections import OrderedDict
import os
import sys
import signal
import logging
import unicodedata
from typing import Any, Dict, List

# ── 日志：输出到 stderr（避免污染 stdout JSON Lines 协议） ──
logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s [rerank] %(levelname)s %(message)s",
    stream=sys.stderr,
)
logger = logging.getLogger("rerank_server")

# ── 模型加载 ──
# 优先使用环境变量，其次本地模型目录（预下载），最后 ModelScope 在线加载
_LOCAL_MODEL = os.path.join(os.path.dirname(os.path.abspath(__file__)), "models", "rerank")
_DEFAULT_MODEL = "cross-encoder/ms-marco-MiniLM-L-4-v2"
if os.path.exists(os.path.join(_LOCAL_MODEL, "model.safetensors")):
    _DEFAULT_MODEL = _LOCAL_MODEL
# 优先国内镜像，加速在线下载
os.environ.setdefault("HF_ENDPOINT", "https://hf-mirror.com")
MODEL_NAME = os.environ.get("RERANK_MODEL", _DEFAULT_MODEL)
DEVICE = os.environ.get("RERANK_DEVICE", "cpu")

def is_english_minilm(model_name: str) -> bool:
    """识别英文 MS MARCO MiniLM，包括保留了来源信息的本地模型。"""
    origin = model_name
    if os.path.isdir(model_name):
        try:
            with open(os.path.join(model_name, "config.json"), encoding="utf-8") as config:
                origin = json.load(config).get("_name_or_path", "")
        except (OSError, ValueError, AttributeError):
            return False
    return isinstance(origin, str) and origin.lower().startswith("cross-encoder/ms-marco-minilm-")


ENGLISH_MINILM = is_english_minilm(MODEL_NAME)
model = None


def get_model():
    """首次需要评分时再加载，语种不适用的请求直接返回。"""
    global model
    if model is None:
        import torch
        from sentence_transformers import CrossEncoder

        logger.info("加载 Cross-Encoder 模型: %s (device=%s)", MODEL_NAME, DEVICE)
        loaded = CrossEncoder(
            MODEL_NAME,
            device=DEVICE,
            default_activation_function=torch.nn.Sigmoid(),
        )
        if DEVICE == "cpu":
            try:
                loaded.model.half()
            except Exception:
                logger.info("模型 FP16 转换失败，保持默认精度")
        model = loaded
    return model


def contains_han(text: str) -> bool:
    return any(unicodedata.name(char, "").startswith("CJK") for char in text if ord(char) >= 0x3400)


def write_result(data: Dict[str, Any]) -> None:
    """写 JSON 行到 stdout 并立即 flush，确保 Go 侧能及时读取。"""
    sys.stdout.write(json.dumps(data, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def handle_request(line: str) -> None:
    """处理单条 JSON 请求。"""
    try:
        req = json.loads(line)
    except json.JSONDecodeError as e:
        write_result({"req_id": "", "error": f"JSON 解析失败: {e}"})
        return

    req_id = req.get("req_id", "")
    query = req.get("query", "")
    passages = req.get("passages", [])

    # 防御性校验：query 类型（JSON null → None → ""）
    if not isinstance(query, str):
        query = str(query) if query is not None else ""
    if not query.strip() or not passages:
        write_result({"req_id": req_id, "order": [], "scores": [], "error": "query 或 passages 为空"})
        return

    # 构建 (query, passage) 对
    # 防御性校验：确保所有 passage text 都是字符串类型（JSON null → ""），
    # 避免 sentence_transformers 报 "TextInputSequence must be str"
    pairs = []
    ids = []
    for i, p in enumerate(passages):
        text = p.get("text", "")
        # 如果 text 不是字符串（如 None/null/数字/字典），转为空字符串
        if not isinstance(text, str):
            logger.warning("passage[%d] text 类型异常 (%s)，转为字符串", i, type(text).__name__)
            text = str(text) if text is not None else ""
        # 跳过空文本的 passage（无实际内容，送入 cross-encoder 也无意义）
        if not text.strip():
            continue
        pairs.append((query, text))
        ids.append(p.get("id", i))

    if not pairs:
        write_result({"req_id": req_id, "order": [], "scores": [], "error": "passages 无有效文本"})
        return

    # 英文模型的分数不能作为中文证据的充分性依据，整批沿用召回顺序。
    if ENGLISH_MINILM and (contains_han(query) or any(contains_han(text) for _, text in pairs)):
        write_result({"req_id": req_id, "skipped": True})
        return

    try:
        scores = score_pairs(pairs)
    except Exception as e:
        logger.error("模型推理失败: %s (pairs=%d)", e, len(pairs))
        write_result({"req_id": req_id, "error": f"模型推理失败: {e}"})
        return

    # 按分数降序排列
    indexed = list(zip(ids, scores))
    indexed.sort(key=lambda x: x[1], reverse=True)

    order = [i for i, _ in indexed]
    sorted_scores = [s for _, s in indexed]

    write_result({"req_id": req_id, "order": order, "scores": sorted_scores})


# 单进程串行推理，缓存随模型进程退出而清空，不保留问题和段落原文。
_SCORE_LIMIT = 4096
_scores: OrderedDict[bytes, float] = OrderedDict()


def score_pairs(pairs: list[tuple[str, str]]) -> list[float]:
    keys = []
    found = {}
    missing = {}
    for pair in pairs:
        query, text = pair
        key = hashlib.sha256(query.encode()).digest() + hashlib.sha256(text.encode()).digest()
        keys.append(key)
        if key in _scores:
            _scores.move_to_end(key)
            found[key] = _scores[key]
        else:
            missing[key] = pair

    if missing:
        raw = get_model().predict(list(missing.values()), show_progress_bar=False)
        values = raw.tolist() if hasattr(raw, "tolist") else raw
        scores = [float(v) for v in values] if isinstance(values, list) else [float(values)]
        if len(scores) != len(missing) or not all(map(math.isfinite, scores)):
            raise ValueError("重排分数无效")
        for key, score in zip(missing, scores):
            found[key] = _scores[key] = score
            if len(_scores) > _SCORE_LIMIT:
                _scores.popitem(last=False)

    return [found[key] for key in keys]


def main() -> None:
    """主循环：读取 stdin 逐行处理。"""
    # ── Windows 编码修复 ──
    # Go exec.Command 子进程的 stdin/stdout 管道在 Windows 上默认使用系统编码
    # （如 GBK/CP936），而非 UTF-8。这会导致中文字符在 Go→Python→Go 往返中
    # 出现双重编码损坏（mojibake: "如何重置" → "濡備綍閲嶇疆"）。
    # 显式重配置为 UTF-8 确保编码一致性。
    sys.stdin.reconfigure(encoding="utf-8")
    sys.stdout.reconfigure(encoding="utf-8")

    # 优雅退出
    running = True

    def on_signal(signum, frame):
        nonlocal running
        logger.info("收到信号 %s，正在退出...", signum)
        running = False

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGINT, on_signal)

    for line in sys.stdin:
        if not running:
            break
        line = line.strip()
        if not line:
            continue
        handle_request(line)

    logger.info("rerank_server 已退出")


if __name__ == "__main__":
    main()
