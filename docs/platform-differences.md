# 宿主平台的必要差异

本页记录运行时和存储实现差异。产品行为调整见[规则断句](reply-splitter.md)，版本核对见[上游对齐](upstream-alignment.md)。

- **启动与更新**：Python 由 `launcher.py` 常驻并分阶段执行 `bootstrap.py`、`updater.py`。Go 由稳定的 `maigo-manager` 启动版本化宿主，宿主退出后由 Manager 调用 `self_update.ApplyPending`，等待健康检查通过后再确认新二进制。
- **终端输入**：宿主命令与 IPC 路径一致；Go 使用标准输入逐行读取，不提供 prompt_toolkit 的历史浏览和 Tab 补全。
- **Windows 进程回收**：Python 使用 Job Object；Go 使用进程树信号与 `taskkill /T /F`，语义同为停止 Worker 及其子进程。
- **插件依赖分析**：Python 在 Bot 目录启动 `requirements_report` 子进程；Go 直接读取插件 Manifest，并调用同一套 PEP 440 与依赖流水线代码。
- **更新方式**。源码与包环境走不同的[检测](../internal/common/self_update/check.go)和[执行](../internal/common/self_update/apply.go)分支。包环境会检查工具目录及 uv 安装凭据。systemd 发布包使用[宿主部署脚本](host-deploy.md)。
- **HTML 渲染**：Go 通过 CDP 驱动 Chromium，浏览器内执行上游同版本的 Playwright 选择器。自动下载和复用沿用上游的 Chromium 构建及缓存路径。Alpine 镜像提供系统 Chromium；其他宿主可使用系统浏览器、配置现有调试端点或启用托管下载。
- **配置文件回写**：Go 的 TOML 编码器不保留原文件注释与列对齐；Python 使用 tomlkit 保留。字段值、校验与事务语义一致。
- **Dashboard 版本检查**：宿主启动仍解析原版 dashboard 构建目录；Go 不读取 Python 包元数据做前后端版本兼容提示。

## A_Memorix 存储

A_Memorix 的 SQLite 事务在 Go 中独占一条池连接。事务内调用其他存储方法时显式传递 `tx.Conn()`，嵌套事务在原连接上使用保存点；普通调用仍从池中取连接。这对应 Python 按线程复用事务连接的行为。


主库与记忆库使用不同的连接上限，见[内存分析](memory-optimization.md)。话题图的数值、并发和重建边界见[检索说明](topic-graph-parity.md)。

- **双向量池 SQ8 缓存与话题图离线快照**：`embedding.paragraph_index_cache_mib`、`embedding.graph_index_cache_mib`、`retrieval.topic_index_snapshot`、`retrieval.topic_build_scratch_dir` 已纳入配置定义、校验与运行时接线；Go 侧保留现有内存向量扫描与话题图构建实现，尚未引入独立磁盘分页 SQ8 索引及离线 `.topic-index.npz` 快照生成器。
