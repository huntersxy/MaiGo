# MaiGo —— Maibot On Golang

[![License](https://img.shields.io/badge/license-GPLv3-blue.svg)](https://github.com/huntersxy/maigo/blob/main/LICENSE)
[![GitHub stars](https://img.shields.io/github/stars/huntersxy/maigo.svg)](https://github.com/huntersxy/maigo/stargazers)
[![GitHub issues](https://img.shields.io/github/issues/huntersxy/maigo.svg)](https://github.com/huntersxy/maigo/issues)
[![GitHub pull requests](https://img.shields.io/github/issues-pr/huntersxy/maigo.svg)](https://github.com/huntersxy/maigo/pulls)

## 描述

MaiGo 是 MaiBot 的 Golang 移植版本，致力于在保持原版逻辑与行为的同时实现更低的内存占用和可选的 Go 平台专属优化。

MaiBot 拥有丰富的功能模块，支持 QQ 群聊/私聊智能对话、多平台适配器接入（OneBot/NapCat/SnowLuma 通过插件）、LLM 多模型路由与任务分配、Maisaka 规划器、Focus 共享组多会话协同、消息去抖与心流调度、主动发言与退避、回复生成、长期记忆 A_Memorix、人物画像、黑话/表达方式/表情包学习、工具系统、插件运行时、MCP 客户端、WebUI 管理后台、文件传输与媒体处理、桌面宠物、ACP 外接 Agent、统计遥测、配置热重载、日志系统、自动更新等。

## 模块文档

- [文档导航](docs/README.md) 汇总移植差异、开发接口、部署及排障说明。

- [插件系统（PLUGINS.md）](./PLUGINS.md)：进程内原生插件、`go_native`（`MaiGo/plugins/sdk`）与独立 `python_bridge` 双模式、`Host` 生命周期与 宿主能力。
- [适配器与 Platform I/O 系统（ADAPTERS.md）](./ADAPTERS.md)：`Platform I/O` 路由与策略中枢、独立 Go OneBot 插件及三类进程内适配器（QQ 官方、Telegram、微信 ClawBot）、`maim_bridge` 与入/出站全链路。


## 部署

### Docker

```bash
docker compose up -d --build
docker compose logs maigo | grep "WebUI 临时登录密码"
```

WebUI 在 `http://<host>:7468`。容器内以宿主模式运行，Bot 在 `bots/<id>/` 下由宿主拉起，
运行状态用 `docker compose exec maigo /app/maigo host status` 查询。

compose 默认使用清华 APK/PyPI 与 `goproxy.cn` 构建，可在 `.env` 中覆盖：

```bash
MAIGO_APK_MIRROR=mirrors.tuna.tsinghua.edu.cn
MAIGO_PIP_INDEX_URL=https://pypi.tuna.tsinghua.edu.cn/simple
MAIGO_GOPROXY=https://goproxy.cn,direct
MAIGO_GOSUMDB=sum.golang.google.cn
```

Docker Hub 拉取基础镜像失败时，把 `deploy/daemon.json.example` 的
`registry-mirrors` 合并进 Docker 的 `daemon.json` 并重启引擎。

端口冲突时：

```bash
MAIBOT_WEB_PORT=8080 docker compose up -d
```

首次启动自动生成配置与 `MAIBOT_SECRET_KEY`，密钥保存在 data 卷的 `.secret_key`。
模型 `api_key` 在 WebUI 填写，内置适配器在 WebUI「适配器设置」启用并配置。

视觉模型可理解 GIF 动图：Go 后端把按时间抽取的最多四帧拼成一张编号分镜，复用现有 VLM 或支持看图的回复模型，无需配置视频模型。超出动画解码预算时只看首帧；超出画布预算则不解码。这个后端扩展不需要修改上游 WebUI。

### 非 Docker

从源码构建的 Linux 环境需 cgo 与 `libwebp`。按 [RequiredWebUIVersion](internal/common/version/version.go) 安装对应版本的 `maibot-dashboard` 后把 `MAIBOT_DASHBOARD_DIR` 指向其 `dist`。
发行包和 Docker 镜像使用内置 SQLite amalgamation。源码构建可用 `CGO_ENABLED=1` 和
`-tags "sqlite_fts5 sqlite_stat4 sqlite_math_functions sqlite_dbstat"` 选用同一后端。
无 C 工具链的开发和交叉构建可继续使用 Go 后端，启动日志会记录实际驱动。
Python 插件由独立 `python_bridge` 运行：默认 `MAIGO_GRPC_BRIDGE_MODE=managed`，存在启用中的 Python 插件时按需拉起 `python_bridge/`（需 `uv`）；也可设为 `remote` 由外部容器拨号接入，详见 [python_bridge/README.md](python_bridge/README.md)。
非 Docker 首次启动需设置 `MAIBOT_SECRET_KEY`（`openssl rand -base64 32`）。

systemd 宿主部署（静态二进制 + 自动部署）见 [docs/host-deploy.md](docs/host-deploy.md)：
CI 在 push `main` 时构建并创建 `rolling-<短提交>` Release，再经受限密钥通知服务器；
服务器下载并切换版本，健康检查失败时尝试回滚。手动执行 `update.sh` 会取最新的滚动构建。

## 适配器生命周期

Platform IO 中的插件网关驱动负责路由与投递，插件宿主管理适配器连接。网关重连只更新路由绑定，禁用、重载和关停时停止连接。

## 算法参考文献

- **表达方式召回：TurboQuant 4-bit MSE（实验）**。Amir Zandieh 等，[*TurboQuant: Online Vector Quantization with Near-optimal Distortion Rate*](https://arxiv.org/abs/2504.19874)，2025。[MaiGo 实现](./internal/chat/replyer/expressionvector/expression_vector_turboquant.go)以分块随机 Walsh–Hadamard 变换近似论文的随机旋转，使用 16 级标量量化直接估算相似度，不使用 QJL。持久化表达索引默认启用；设置环境变量 `MAIGO_EXPRESSION_TURBOQUANT=0` 并重启即可恢复 FP32，无需迁移索引。
- **表达方式召回：最大边际相关性（MMR）**。Jaime Carbonell、Jade Goldstein，[*The Use of MMR, Diversity-Based Reranking for Reordering Documents and Producing Summaries*](https://doi.org/10.1145/290941.291025)，SIGIR 1998。[MaiGo 实现](./internal/chat/replyer/expressionvector/expression_vector_mmr.go)用 MMR 对候选表达去冗余，并通过延迟计算相似度惩罚保持逐轮选择结果（[#38](https://github.com/huntersxy/MaiGo/pull/38)）。
- **A_Memorix 主题图：Aho–Corasick 多模式匹配**。Alfred V. Aho、Margaret J. Corasick，[*Efficient String Matching: An Aid to Bibliographic Search*](https://doi.org/10.1145/360825.360855)，CACM 1975。[MaiGo 实现](./internal/A_memorix/core/retrieval/topic_graph_aho.go)用连续数组存储自动机的转移和输出（[#37](https://github.com/huntersxy/MaiGo/pull/37)）。
- **A_Memorix 图检索：个性化 PageRank（PPR）**。Glen Jeh、Jennifer Widom，[*Scaling Personalized Web Search*](https://doi.org/10.1145/775152.775191)，WWW 2003。[MaiGo 实现](./internal/A_memorix/core/retrieval/pagerank.go)以查询实体为种子，用幂迭代计算图相关性。排队和求解共用超时预算（[#40](https://github.com/huntersxy/MaiGo/pull/40)），不改变求解方法。
- **A_Memorix 大图 PageRank：GraphCSR 度数分组**。Xinbiao Gan 等，[*GraphCSR: A Space and Time-Efficient Sparse Matrix Representation for Web-scale Graph Processing*](https://doi.org/10.1145/3696410.3714833)，WWW 2025。[MaiGo 实现](./internal/A_memorix/core/storage/graph_store_algorithm.go)在 32,768 至 65,536 节点且边数至少为节点数两倍的全图中按入度分组，以更小的行元数据为启用条件，保留原浮点求和次序；局部子图路径和磁盘格式不变。

## 贡献

欢迎任何形式的贡献！请遵循以下步骤：

1. **Fork** 本仓库。
2. **创建分支**：`git checkout -b feature/your-feature`。
3. **提交代码**：遵循代码规范，保持代码清晰。
4. **验证改动**。遵守[仓库规则](AGENTS.md)，记录构建结果、实际操作和观察到的行为。
5. **提交 PR**：在 `main` 分支上发起 Pull Request，描述所做更改。
6. **代码审查**：项目维护者将进行审查，可能会提出修改建议。

提交 PR 前请确保 `go build ./...` 与 `go test ./...` 通过。

## 许可证

本项目采用 **GPL v3** 许可证。详情请参见 [LICENSE](LICENSE)。

---
