# MaiGo 文档导航

维护项目先读 [仓库规则](../AGENTS.md)。判断功能是否存在时查看对应实现与配置，判断线上版本时核对运行进程。版本号、构建通过和历史截图都不能单独证明功能已经上线。

| 任务 | 从哪里看 |
| --- | --- |
| 跟进 MaiBot | [版本来源与待核对项](upstream-alignment.md) · [Go 平台差异](platform-differences.md) |
| 调整回复 | [规则断句及与上游的差异](reply-splitter.md) · [拒答重试减图与拒答留档](replyer-refusal-archive.md) |
| 修改插件 | [维护与验收规则](plugin-runtime-agents.md) · [宿主能力](plugin-capabilities.md) · [插件开发](../PLUGINS.md) |
| 接入模型或表单 | [语音与联网格式](plugin-provider-formats.md) · [目标选择器](plugin-target-selector.md) |
| 接入消息平台 | [适配器开发](../ADAPTERS.md) · [类型边界与实机验收](adapter-parity.md) |
| 桌宠及网页渲染 | [桌宠与插件接口](desktop-pet.md) · [Playwright 资源](html-render-playwright.md) |
| 记忆和身份 | [话题图检索](topic-graph-parity.md) · [人物迁移](person-migration.md) |
| 部署与排障 | [发布与回滚](host-deploy.md) · [只读快照](ops-snapshot.md) · [内存分析](memory-optimization.md) |

## 更新文档

改动行为时，更新对应专题和必要的差异说明。版本依赖优先链接到定义处，验收清单写清观察方法。单次发布结果、临时目录、具体机器的数据和旧基准留在提交记录中。查阅已删除的记录可用 `git log -- docs` 和 `git show <提交>:docs/<文件名>`。
