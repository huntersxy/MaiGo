# 跟进 MaiBot

## 核对版本

- [版本定义](../internal/common/version/version.go) 的 `Baseline` 表示移植目标，`RequiredWebUIVersion` 表示官方 Dashboard 版本。核对 [发布工作流](../.github/workflows/release.yml) 和 [Docker 构建](../Dockerfile) 实际打包的资源。
- [配置加载器](../internal/config/maibot/loader.go) 定义 Bot 与模型配置目标版本。分别检查首次生成和已有实例升级，核对迁移结果、配置约束与 WebUI 保存后的内容。
- Python Bridge 实际安装的 SDK 由 [pyproject.toml](../python_bridge/pyproject.toml) 和锁文件决定。对照 [Go SDK 契约版本](../plugins/sdk/plugin.go) 和[宿主版本比较逻辑](../internal/plugin_runtime/host/sdk_version.go)，按 [插件验收规则](plugin-runtime-agents.md) 分别检查两种第三方插件。
- 按 [项目规则](../AGENTS.md) 逐提交阅读和移植，同一版本在对应提交打标签。核对上游标签与本仓库标签时分别读取两个仓库的 Git 对象。

## 对齐复核清单

以下来自 v1.4.11 对照中需要继续关注的行为。复核时从目标版本源码和实际运行结果确认，不能根据条目直接判断缺失或已完成。

| 领域 | 核对内容 |
| --- | --- |
| 独立 Agent | 每聊天与共享会话、会话回收和远端容量、恢复时避免重复写入、排队取消、权限审批及 IM 提醒、模式变更与计划渲染 |
| 回复 | Planner 直接回复和工具重试、附件部分失败的逐项回执、语音降级、纯附件失败后的处理。区分回复补充器失败和消息送达后的 `post_delivery_errors` |
| 模型 | DeepSeek、StepFun 语音协议，Gemini 与 OpenAI Responses 请求和返回，嵌入及 ASR 协议选择 |
| 插件与 WebUI | 内置工具禁用范围、数据库错误响应、ZIP 覆盖安装、清理预览、Agent 会话快照与事件流。用官方 Dashboard 验证交互 |
| 适配器 | QQ 群身份和资料存储、Telegram 媒体及存储、微信游标及恢复。见[实机验收](adapter-parity.md) |
| 桌宠 | 游戏模式、Windows 快捷键、面板避让及滚动、Android 远端皮肤缓存，按客户端分别检查 |
| 性能 | 批量聊天名查询、可见区域渲染、后台轮询、调度窗口和缓存淘汰。按相同负载对照响应和资源占用 |

[Go 平台差异](platform-differences.md) 与经确认的[规则断句差异](reply-splitter.md) 分开维护。线上核验见[宿主部署](host-deploy.md)。
