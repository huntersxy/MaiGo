# Replyer 拒答重试减图与上游拒答留档

## 正常路径与拒答重试减图

- 正常请求路径不改上下文和历史图片，不清理 assistant Replay，图片数量与 prompt 内容保持与改动前一致，避免每轮修改中段 prompt 破坏前缀缓存。
- 仅当上游响应命中拒答时进入重试减图路径：`finish_reason=content_filter`、`stop_reason=refusal`、Gemini 安全类 `finishReason`、Provider 显式 refusal 内容块，或现有中英文拒答兜底文案。
- 首次请求原样发送；命中拒答后先写留档。若还有重试机会，只有下一次拒答重试请求才裁剪图片；重试成功则正常发送，不发送兜底文案；重试仍拒答则按现有策略放弃并再次留档。
- 配置项：`MAIGO_REPLYER_MAX_IMAGES`（环境变量，示例见根目录 `.env.example`）。
- 默认值：`3`。未设置、无法解析为整数或为负数时回退 `3`；设置为 `0` 表示拒答重试不发送图片。若 `bot.visual.max_image_num` 配置了更小的值，则取两者较小值。
- 生效范围：仅在拒答重试请求中，跨全部请求上下文保留最近 N 张图片；更早的图片替换为文本占位 `[图片已省略]`，不保留半截图片结构，保证请求合法。正常请求不应用该上限。

## 上游拒答留档

Replyer 在 `generator.go` 检测到上游拒答（重试或最终放弃）时，会把本次上游交互写入数据目录：

```text
<MAIBOT_INSTANCE_DIR 或当前目录>/data/refusal-archive/<YYYYMMDD_HHMMSS>_<request_id 前 12 位>/archive.json
<同目录>/assets/<sha256>.<扩展名>
```

- 每次检测到拒答都会留档，`action` 为 `retry`（即将重试）或 `abandon`（放弃本次回复）；同一请求重试仍拒答会产生两份留档。
- 写档失败只记录警告日志，不影响回复主流程；最终放弃时成功写入的路径会出现在 `result.ErrorDetails.refusal_archive`。
- 保留数量：`MAIGO_REFUSAL_ARCHIVE_LIMIT`，默认 `50`。写入后按目录修改时间自动删除最旧的多余留档；非法或非正数回退默认值。
- 留档不保存 API Key。图片写入 `assets/`，在 `request_items` 和 `messages` 中用相对路径 `image_path`、`image_sha256` 引用。
- 留档记录每次 attempt 的图片数、裁剪情况与上游响应元信息，便于判断“首次请求是否原样发送”“重试是否已减图”“重试仍拒答的 response_id/finish_reason”。

`archive.json` 主要字段：

| 字段 | 内容 |
| --- | --- |
| `created_at` / `action` / `refusal` | 留档时间、`retry`/`abandon`、检测到的拒答原因与完整文案 |
| `request` | 协议、operation、任务名、session/trace/request id、模型/Provider、目标消息、attempt/retry_count 及本次请求图片数/裁剪字段 |
| `image_policy` / `attempt_history` | 重试减图策略；每次 attempt 的 `action`、图片上限、源图片数、实际发送图片数、裁剪数量、`response_id`、`finish_reason`、`stop_reason`、`status`、`error`、`usage` 与 `provider_response` |
| `request_items` / `messages` | 完整请求上下文；图片为 `assets/` 引用；`messages` 为按角色整理的可读视图 |
| `provider_request` / `request_parameters` / `tool_definitions` | 可直接重建的重放参数 |
| `model_info` / `api_provider` | 模型标识与 Provider 重放配置（不含密钥） |
| `response` | `assistant_text`、`raw_text`、`reasoning_text`、`response_id`、`finish_reason`、`stop_reason`、`status`、`error`、`provider_refusal`、`provider_refusal_text`、`usage`、`output_items`、`provider_response` |
| `replay` | 针对本次留档生成的复现命令与说明 |

## 手动复现

工具：`cmd/refusal_replay` 保持不变，沿用 `cmd/llm_replay` 的重放构造能力，支持 `chat.completions`、OpenAI Responses 与 Gemini `generateContent`；Anthropic 留档会正常保存，但重放时会返回明确的“不支持”错误。凭据从环境变量读取：

```powershell
$env:MAIBOT_REPLAY_API_KEY = "你的 API Key"
```

常用命令（在仓库根目录执行）：

```powershell
# 完全去掉图片后再发
go run ./cmd/refusal_replay --no-images data/refusal-archive/20261230_213045_a1b2c3d4e5f6/archive.json

# 只保留最近 2 张图片后再发
go run ./cmd/refusal_replay --keep-images 2 data/refusal-archive/20261230_213045_a1b2c3d4e5f6/archive.json

# 替换关键词后再发（可重复 --replace）
go run ./cmd/refusal_replay --replace '旧关键词=新关键词' data/refusal-archive/20261230_213045_a1b2c3d4e5f6/archive.json

# 只检查构造出的请求体，不访问网络
go run ./cmd/refusal_replay --dump --no-images data/refusal-archive/20261230_213045_a1b2c3d4e5f6/archive.json
```

工具把上游原始响应写到 stdout（包含 `finish_reason` / `stop_reason` / 原文 / usage / error），把 HTTP 状态和解析摘要写到 stderr。被替换的图片段会变成 `[图片已移除]`（`--no-images`）或 `[图片已省略]`（`--keep-images` 超出的部分）文本占位，不会留下残缺的图片结构。
