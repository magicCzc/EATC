"""
EATC LiteLLM 自定义回调模块。

职责：
    1. 把统一请求 ID 回写为 ``X-Oneapi-Request-Id`` 响应头。
       背景：New API 只会捕获名为 ``X-Oneapi-Request-Id`` 的上游响应头，
       存入 ``logs.upstream_request_id``。LiteLLM 默认返回的是 ``x-request-id``，
       名称不一致会导致两侧记录无法关联，回写此头是打通关联的关键动作。
    2. 把逐条调用事件推送到自研用量中心，避免轮询数据库。

使用示例：
    >>> from eATC_callbacks import EATCUsageSink
    >>> sink = EATCUsageSink()
    >>> headers = await sink.async_post_call_response_headers_hook(
    ...     data={}, user_api_key_dict=None, response={}, request_headers={"x-request-id": "req_x"}
    ... )
    >>> headers["X-Oneapi-Request-Id"]
    'req_x'
"""

import json
import os
import threading
import time
from typing import Any, Dict, Optional

import httpx

try:
    from litellm.integrations.custom_logger import CustomLogger
except ImportError:  # pragma: no cover - 仅在脱离 LiteLLM 环境时可导入
    class CustomLogger:  # type: ignore[no-redef]
        """LiteLLM 不可用时的占位基类，保证模块可独立导入与测试。"""

# 与 New API 保持一致的头名称，见 New API common/constants.go 的 RequestIdKey。
HEADER_ONEAPI_REQUEST_ID = "X-Oneapi-Request-Id"
# LiteLLM 自有调用 ID 头。
HEADER_LITELLM_CALL_ID = "x-litellm-call-id"
# 网关入口层注入的统一请求 ID 头。
HEADER_REQUEST_ID = "x-request-id"
# 同一头的大写形式，HTTP 头名大小写不敏感但字典查找敏感，需一并处理。
HEADER_REQUEST_ID_UPPER = "X-Request-Id"

# 自研用量中心的接收地址。为空表示不推送，事件仅落本地日志。
USAGE_SINK_URL = os.environ.get("EATC_USAGE_SINK_URL", "").strip()
# 推送失败时的重试次数。
USAGE_SINK_MAX_RETRY = int(os.environ.get("EATC_USAGE_SINK_MAX_RETRY", "3"))
# 本地事件落盘路径，便于 Phase 0 离线核对。
USAGE_EVENT_LOG = os.environ.get("EATC_USAGE_EVENT_LOG", "").strip()


def _extract_upstream_request_id(response_obj: Any, hidden: Dict[str, Any]) -> Optional[str]:
    """从 LiteLLM 响应对象中提取供应商侧的请求 ID。

    参数说明：
    - response_obj: [Any] 上游响应对象（ModelResponse）
    - hidden: [Dict[str, Any]] litellm_params 上下文

    返回说明：
    - [Optional[str]] 供应商请求 ID，取不到返回 None

    说明：
        LiteLLM 会把供应商响应头以 llm_provider-{header} 前缀存入
        response_obj._hidden_params["additional_headers"]，
        例如 x-request-id → llm_provider-x-request-id。
    """
    # 优先从响应对象的隐藏参数中取，这是当前 LiteLLM 版本的真实存放位置。
    hidden_params = getattr(response_obj, "_hidden_params", None) or {}
    additional = hidden_params.get("additional_headers") or {}
    for key, value in additional.items():
        if key.lower() in ("llm_provider-x-request-id", "llm_provider-request-id"):
            return str(value)

    # 兼容旧版本：从 litellm_params.provider_response_headers 中找。
    provider_headers = hidden.get("provider_response_headers") or {}
    for key, value in provider_headers.items():
        if key.lower() in ("x-request-id", "request-id"):
            return str(value)

    return None


class EATCUsageSink(CustomLogger):
    """统一调用事件接收器，同时负责请求 ID 回写。

    设计要点：
        - 事件投递采用「先落盘再推送」的顺序，避免进程退出时丢事件。
        - 推送失败只记录不抛出，不能因为用量上报问题影响模型调用主链路。
    """

    def __init__(self) -> None:
        """初始化事件落盘文件句柄与线程锁。"""
        self._lock = threading.Lock()
        self._event_file = None
        if USAGE_EVENT_LOG:
            try:
                self._event_file = open(USAGE_EVENT_LOG, "a", encoding="utf-8")
            except OSError as exc:  # pragma: no cover - 文件不可写时降级为仅日志
                print(f"[EATC] 无法打开事件落盘文件 {USAGE_EVENT_LOG}: {exc}")
        else:
            # IMPORTANT: 路径缺失时不能静默。
            # 实测踩过的坑：环境变量没注入，事件不落盘，
            # 断言「用量事件包含统一请求 ID」会莫名失败却查不出原因。
            print(
                "[EATC] 警告: 未设置 EATC_USAGE_EVENT_LOG，用量事件不会落盘。"
                "请通过环境变量指定落盘路径。"
            )

    async def async_post_call_response_headers_hook(
        self,
        data: Dict[str, Any],
        user_api_key_dict: Optional[Any] = None,
        response: Optional[Any] = None,
        request_headers: Optional[Dict[str, str]] = None,
        **kwargs: Any,
    ) -> Dict[str, str]:
        """在响应头中加入统一请求 ID。

        参数说明：
        - data: [Dict[str, Any]] 请求负载
        - user_api_key_dict: [Optional[Any]] 调用方密钥信息
        - response: [Optional[Any]] 上游响应
        - request_headers: [Optional[Dict[str, str]]] 客户端传入的请求头

        返回说明：
        - [Dict[str, str]] 需要附加到响应的头
        """
        headers: Dict[str, str] = {}
        incoming = request_headers or {}

        # 统一请求 ID 的来源优先级：
        #   1. 请求体 metadata.request_id —— 入口代理注入，最可靠
        #   2. New API 通过渠道 header_override 透传的 X-Oneapi-Request-Id
        #   3. 客户端直接传入的 x-request-id
        #   4. LiteLLM 自身调用 ID（兜底，保证该头始终存在）
        #
        # IMPORTANT: New API 只捕获上游响应中名为 X-Oneapi-Request-Id 的头来填充
        # logs.upstream_request_id。该头缺失时两侧日志无法关联，
        # 因此这里必须保证它一定被回写。
        request_id = (
            incoming.get(HEADER_ONEAPI_REQUEST_ID)
            or incoming.get(HEADER_REQUEST_ID)
            or incoming.get(HEADER_REQUEST_ID_UPPER)
        )

        # 从请求体 metadata 中取入口代理注入的 request_id。
        metadata = (data or {}).get("metadata") or {}
        if isinstance(metadata, dict):
            request_id = metadata.get("request_id") or request_id

        # 附带 LiteLLM 自身调用 ID，供自研用量中心做双键关联。
        call_id = None
        if response is not None:
            hidden = getattr(response, "_hidden_params", None) or {}
            call_id = hidden.get("litellm_call_id")
        if not call_id:
            call_id = (data or {}).get("litellm_call_id")

        if not request_id and call_id:
            request_id = str(call_id)

        if request_id:
            headers[HEADER_ONEAPI_REQUEST_ID] = str(request_id)

        if call_id:
            headers[HEADER_LITELLM_CALL_ID] = str(call_id)
        return headers

    async def async_log_success_event(self, kwargs: Dict[str, Any], response_obj: Any, start_time: Any, end_time: Any) -> None:
        """记录一次成功调用。

        参数说明：
        - kwargs: [Dict[str, Any]] 调用上下文
        - response_obj: [Any] 上游响应
        - start_time: [Any] 开始时间
        - end_time: [Any] 结束时间
        """
        await self._emit(kwargs, response_obj, start_time, end_time, success=True)

    async def async_log_failure_event(self, kwargs: Dict[str, Any], response_obj: Any, start_time: Any, end_time: Any) -> None:
        """记录一次失败调用。

        参数说明：
        - kwargs: [Dict[str, Any]] 调用上下文
        - response_obj: [Any] 错误响应
        - start_time: [Any] 开始时间
        - end_time: [Any] 结束时间
        """
        await self._emit(kwargs, response_obj, start_time, end_time, success=False)

    async def _emit(self, kwargs: Dict[str, Any], response_obj: Any, start_time: Any, end_time: Any, success: bool) -> None:
        """构造统一调用事件并投递。

        参数说明：
        - kwargs: [Dict[str, Any]] 调用上下文
        - response_obj: [Any] 上游响应或错误
        - start_time: [Any] 开始时间
        - end_time: [Any] 结束时间
        - success: [bool] 本次调用是否成功
        """
        try:
            event = self.build_event(kwargs, response_obj, start_time, end_time, success)
        except Exception as exc:  # pragma: no cover - 事件构造异常不能影响主链路
            print(f"[EATC] 构造调用事件失败: {exc}")
            return

        self._write_local(event)
        await self._push(event)

    @staticmethod
    def build_event(
        kwargs: Dict[str, Any],
        response_obj: Any,
        start_time: Any,
        end_time: Any,
        success: bool,
    ) -> Dict[str, Any]:
        """构造统一调用事件结构。

        参数说明：
        - kwargs: [Dict[str, Any]] 调用上下文
        - response_obj: [Any] 上游响应或错误
        - start_time: [Any] 开始时间
        - end_time: [Any] 结束时间
        - success: [bool] 本次调用是否成功

        返回说明：
        - [Dict[str, Any]] 统一调用事件
        """
        standard = kwargs.get("standard_callback_dynamic_params") or {}
        hidden = kwargs.get("litellm_params") or {}

        # Token 统计优先取上游真实 usage。
        # IMPORTANT: LiteLLM 的 usage 真实来源是 response_obj.usage（ModelResponse 上），
        # kwargs 顶层通常没有 usage 键。取不到时明确标记为 UNKNOWN，绝不伪造数值。
        usage = kwargs.get("usage") or {}
        if not usage and response_obj is not None:
            raw_usage = getattr(response_obj, "usage", None)
            if raw_usage is not None:
                if hasattr(raw_usage, "model_dump"):
                    usage = raw_usage.model_dump()
                elif isinstance(raw_usage, dict):
                    usage = raw_usage
        input_tokens = usage.get("prompt_tokens")
        output_tokens = usage.get("completion_tokens")
        measurement_type = "ACTUAL"
        if input_tokens is None or output_tokens is None:
            measurement_type = "UNKNOWN"

        # 延迟计算。
        latency_ms = None
        try:
            if start_time is not None and end_time is not None:
                latency_ms = int((end_time - start_time).total_seconds() * 1000)
        except Exception:  # pragma: no cover - 时间类型差异容错
            latency_ms = None

        # 上游请求 ID：供应商（模型服务商）自己回传的请求编号。
        #
        # IMPORTANT: LiteLLM 把供应商响应头统一以 llm_provider-{header} 的形式
        # 存放在 response_obj._hidden_params["additional_headers"] 里，
        # 例如 x-request-id → llm_provider-x-request-id。
        # 这里按多种可能位置依次查找，取不到就留空，绝不伪造。
        upstream_request_id = _extract_upstream_request_id(response_obj, hidden)

        # 统一请求 ID 的取回顺序：
        #   1. metadata.request_id —— 入口代理在请求体 metadata 中注入，最可靠
        #   2. standard.request_id —— LiteLLM 标准回调参数
        #   3. litellm_params.metadata.request_id —— 兜底
        metadata = hidden.get("metadata") or {}
        request_id = (
            metadata.get("request_id")
            or standard.get("request_id")
            or metadata.get("trace_id")
        )

        return {
            "request_id": request_id,
            "trace_id": standard.get("trace_id"),
            "call_id": standard.get("litellm_call_id") or hidden.get("litellm_call_id"),
            "upstream_request_id": upstream_request_id,
            "model": kwargs.get("model"),
            "model_id": standard.get("model_id"),
            "api_base": standard.get("api_base"),
            "status": "success" if success else "failure",
            "error_code": None if success else str(kwargs.get("exception_type") or "upstream_error"),
            "input_tokens": input_tokens,
            "output_tokens": output_tokens,
            "total_tokens": usage.get("total_tokens"),
            "measurement_type": measurement_type,
            "response_cost": standard.get("response_cost"),
            "latency_ms": latency_ms,
            "start_time": start_time.isoformat() if hasattr(start_time, "isoformat") else str(start_time),
            "end_time": end_time.isoformat() if hasattr(end_time, "isoformat") else str(end_time),
            "occurred_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            "source": "litellm",
        }

    def _write_local(self, event: Dict[str, Any]) -> None:
        """把事件写入本地文件。

        参数说明：
        - event: [Dict[str, Any]] 统一调用事件
        """
        if self._event_file is None:
            return
        with self._lock:
            try:
                self._event_file.write(json.dumps(event, ensure_ascii=False) + "\n")
                self._event_file.flush()
            except OSError as exc:  # pragma: no cover
                print(f"[EATC] 写入事件文件失败: {exc}")

    async def _push(self, event: Dict[str, Any]) -> None:
        """把事件推送到自研用量中心。

        参数说明：
        - event: [Dict[str, Any]] 统一调用事件
        """
        if not USAGE_SINK_URL:
            return

        for attempt in range(1, USAGE_SINK_MAX_RETRY + 1):
            try:
                async with httpx.AsyncClient(timeout=5.0) as client:
                    resp = await client.post(USAGE_SINK_URL, json=event)
                if resp.status_code < 300:
                    return
                print(f"[EATC] 用量事件投递失败 status={resp.status_code} attempt={attempt}")
            except Exception as exc:
                print(f"[EATC] 用量事件投递异常 attempt={attempt}: {exc}")
            await asyncio_sleep(0.5 * attempt)


async def asyncio_sleep(seconds: float) -> None:
    """异步休眠。

    参数说明：
    - seconds: [float] 休眠秒数
    """
    import asyncio

    await asyncio.sleep(seconds)


# LiteLLM 的 callbacks 配置项要求指向实例而非类，
# 指向类会报「neither a CustomLogger instance nor a callable」。
proxy_handler_instance = EATCUsageSink()
