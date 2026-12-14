# 适配器边界与实机验收

[适配器总览](../ADAPTERS.md) 介绍路由与生命周期。QQ 官方、Telegram、微信 ClawBot 的驱动位于 [Platform I/O](../internal/platform_io/drivers)，SnowLuma 位于[独立插件目录](../plugins/snowluma_adapter)。比对上游时同时检查实际加载的插件清单、配置迁移与运行产物。

## Go 与 Python 的类型边界

- 通用 JSON 对象将整数保存在 `int64` 中，超出范围的整数保留为 `json.Number`。消息 ID 在宿主消息里使用字符串。Telegram Bot API 的 chat ID、message ID 和 UTF-16 偏移按协议发送为整数。QQ 上传的文件大小和分片大小按协议发送为字符串，序号仍为整数。
- 原生配置根据 SDK schema 处理默认值、布尔、整数、浮点和字符串列表。显式 `null`、小数形式的非整数和越界配置会报错。Python 配置整数可以任意大，Go 配置整数以目标架构的 `int` 为界。
- Go 适配器从宿主的 `OutboundMessageEnvelope` 获取路由、消息段和附件。QQ 私聊被动回复锚点与显示引用分别处理，Telegram 只有显式 reply 段才生成 Bot API 的回复参数。
- FFmpeg 按平台从 PATH 或既有插件环境的媒体工具目录解析。Go 的 JPEG、PNG、WebP 编码器与 Pillow 可以产生不同字节，平台侧行为按方法、尺寸、媒体类型和内容核对。
- Linux 发布版与 Docker 镜像静态链接 rlottie 渲染 Telegram TGS。自定义构建使用 `-tags=rlottie`、CGO 和 rlottie 开发库。TGS 按矢量贴纸规格处理，GIF 调色板由 Go 生成。APNG 和 WebP 出站按原帧序和时长生成 GIF，动画解码受 Go 的像素预算限制。

## 按平台验证

| 平台 | 重点观察 |
| --- | --- |
| QQ 官方 | 长 ID、OpenID 与 UnionID 绑定、群资料、私聊被动回复锚点与显示引用、被动窗口及序号、上传与分段发送、禁言/撤回/踢人权限 |
| Telegram | 论坛话题、UTF-16 偏移、显式引用、相册与表态、代理、头像、TGS 入站和 APNG/WebP 出站。检查实际构建是否启用 rlottie |
| 微信 ClawBot | 扫码、多账号换绑、iLink 媒体、用户过滤、断线恢复后去重和游标提交 |
| SnowLuma | 对端实现与权限、配置校验、正则过滤、身份查询租约到期后的路由、图片下载与回退、嵌套转发及环检测 |

使用授权的测试账号和会话分别记录收发结果。协议回放不能证明平台侧权限和实际投递。管理操作会影响成员，验收前确认操作对象与授权范围。
