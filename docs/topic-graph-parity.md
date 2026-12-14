# 话题图检索与 Go 实现差异

## Go 实现

- `internal/A_memorix/core/retrieval/topic_graph_types.go`：完整 `TopicGraphConfig` 默认值、图快照、紧凑索引结构与存储端口。
- `topic_graph_index.go`：段落/实体/关系读取，段落-实体与段落-关系关联、IDF、字面匹配器、探针草图、CSLS 偏置、后备零分布、结构+同义增强图、图平滑、软话题与重要性求解。
- `topic_graph_solver.go` / `topic_graph_importance.go`：互近邻同义边、软球面 EM、批量 PPR、节点/关系/段落话题重要性、查询路由中心与话题摘要。
- `topic_graph_stats.go` / `topic_graph_math.go` / `topic_graph_sparse.go`：EVT 分位、时效、尾部偏度、极值门限、量化/中位数/标准差、CSR/CSC 运算。
- `topic_graph_incremental.go`：旧索引兼容的 O(ΔN) 增量投影；删除旧段落、漂移超限、节点减少或前缀重排时返回不可投影，由调用方全量重建。
- `topic_graph.go`：在线检索的显著性自举赋权、双池粗召回、图扩散、主题门控、多通道校准与拒识。
- `internal/A_memorix/core/runtime/native/topic_graph_runtime.go`：按存储身份与窗口缓存检索器；`EnsureIndex` 复用缓存、尝试增量投影、失败后全量重建。
- 调用链：`maisaka.runtime.SearchRecentGroupMemory` → `memorix.Host.RetrieveRecentChatContext` → Host facade → Kernel → `MemorySearchService.RetrieveRecentChatContext` → native `ExecuteRecentChatContext` → `TopicGraphRetriever.RetrieveFromMessages`。

索引只保留段落哈希/时间/时效/CSLS 偏置、节点名与 IDF、关系端点与权重、稀疏矩阵、探针与话题矩阵；构建期段落/实体/关系向量矩阵在返回时释放，不进入长期缓存。

## 重建与异常

- 空消息、纯标点/语气词、空检索范围、零段落或零向量时返回空结果。
- 消息维度与索引维度不一致、编码数量不一致、元数据/向量查询失败时返回错误；未初始化存储或编码器时拒绝构造。
- 段落删除、段落漂移超限、节点数量减少或节点顺序变化时增量投影返回不可用，自动全量重建；强制重建入口为 `EnsureIndex(true)`。
- 索引缓存键包含图版本、节点版本、段落/图向量数、段落数与最大更新时间；存储身份或窗口变化时重建检索器。

## 数值与并发边界

- 实体近邻在有效向量子集上按块计算内积。向量按 float32 存取，并列分数采用稳定顺序，上游 NumPy 排序的并列次序可能不同。
- 字面匹配使用按字节构建的 Aho-Corasick，支持重叠命中。对照时应包含重叠词条，不能直接用非重叠计数替代。
- 在 `graphProjectionMu` 内捕获快照，注意与关系图投影写入互斥的范围。修改存储时同时复核并发读取与更新。

复核时固定编码器、消息、图数据与时间，分别对照全量构建、追加后的增量投影、删除后的重建，以及空输入、并列和拒识场景。比较段落 ID、排名和分数，并将构建峰值与常驻内存分开记录。
