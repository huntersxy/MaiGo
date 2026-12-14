# 管理员只读运维快照

`GET /api/host/ops/v1/snapshot` 走宿主已有的 HTTP 监听，不开新端口，不需要 SSH 或 Dashboard 会话。它不发模型请求，不抓取历史日志或原始请求，不创建任务，也不写数据库。对单个 Host 只允许一个正在采集的请求，最多采集 8 个已就绪的 Worker；采样缺失数见 `missing_workers`。返回 200 表示宿主返回了快照，不等于 Bot 或模型可用。

[接口契约](../internal/services/ops_snapshot/contract.go) · [宿主聚合](../internal/host/ops_snapshot.go) · [内存分析](memory-optimization.md)

## 启用

默认关闭，未配置或格式错误的凭证返回 404。为宿主服务生成独立随机 32 字节（例如 `openssl rand -hex 32`），将 64 位小写十六进制字符串放入仅服务管理员可读的环境配置 `MAIGO_OPS_READ_TOKEN`。不要使用 Dashboard 密码、模型密钥或 URL 查询参数。服务重启后生效；清除变量并重启可撤销，换值并重启可轮换。这是能读取错误详情的管理员凭证，不要当作普通指标令牌分发。Worker IPC 使用单独派生的凭证，宿主不会把外部凭证传给 Worker。

远程访问使用 HTTPS，并在反向代理上只放行这个精确路径给受信网络或访问控制层，不要记录 Authorization 请求头，也不要启用缓存。其余路径仍按原有权限处理。普通请求不带 Cookie，只带 Authorization 头：

```http
GET /api/host/ops/v1/snapshot HTTP/1.1
Authorization: Bearer <只读凭证>
```

## 比较效果

- `revision` 是运行二进制内的构建提交，未注入时可为空。Worker 的 `started_at` 用于识别重启；等待 Worker 就绪再采集。变更版本或重启后重新保存基线。
- `inbound` / `outbound` 是 Worker 启动后的入站消息和成功发送的消息段数。用两次快照的差值看区间，不是群聊数或会话数。
- `model_calls` / `replyer_calls` 是全部 / Replyer 的模型包装器**尝试**，含失败和路由重试；客户端内部可能在一次尝试内发出多个 HTTP 请求。尝试数不是 HTTP 请求数或用户请求数。成功请求的时延包含完整返回，平均值可用 `successful_duration_ms_sum` 的差值除以成功数差值。时延分桶是互斥桶，最后一个桶大于所有上界；两次快照相减后可估算 p95 所落的桶。它不是模型首字、QQ 首条消息时延或模型推理纯耗时。
- `failure_reasons` 将 `failures` 按固定类别互斥计数：限流（429）、鉴权或拒绝（401/403）、付款（402）、请求参数（400）、找不到（404）、请求过大（413）、上游 5xx、其他 HTTP、超时、中断、消费方提前关闭、网络、空响应、解析和其他。每次失败只落一类；看到 401/403 不能据此断定具体的账号或计费故障。它只分类包装器观察到的失败，不含尚未发起调用的路由错误。
- `workers[].recent_failures` 给出每个 Worker 最近 12 次失败（新记录在前）。每条含时间、耗时、任务、供应商、模型、可用的本地和上游请求 ID、HTTP 状态和原始报错文本；HTTP 错误优先用客户端保留的上游错误正文。单条报错最多 2048 字节，额外截断由 `error_truncated` 标记，配置的 API key 出现时替换为 `[REDACTED]`。上游错误可能回显请求内容，不要公开分享快照。已禁用请求快照的调用（例如私密屏幕输入）只参与计数，不进入详情。详情仅在内存保留、重启清空。
- `usage_samples`、`cache_reported_samples` 给出对应数据的覆盖数。用量与 `estimated_cost` 按现有 MaiGo 用量链路与配置定价累计；估算金额不是供应商账单，未上报的缓存命中不会凭空补齐。
- `cgroup_v2_memory` 仅在当前进程的非根 cgroup v2 内存文件可用时提供。它是当前 cgroup（可能含多个进程）的内存总量，不是 Go 堆；峰值可跨同一 cgroup 内的进程重启。可用时也返回匿名页（`anon_bytes`）、文件页（`file_bytes`，其中 `inactive_file_bytes` 是非活跃文件页）、内核内存（`kernel_bytes`）、当前 swap 和 OOM 累计计数。这些字段是独立读取的，不保证相加等于当前总量。
- `workers[].process_write_bytes` 是 Linux Worker 自启动以来归到该进程的写盘字节数（`/proc/self/io` 的 `write_bytes`），不是整套服务写盘量或数据库文件增量。只比较同一 Worker 启动周期内的差值。资源字段不可读或不受支持时省略，实际为零时保留。
- 若 `missing_workers` 不为零、Worker 被替换、版本或启动时间有变，不要直接将两份多 Worker 汇总相减。需要历史时，由调用方保存快照；该接口不新增存储和后台采集。
