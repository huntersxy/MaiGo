# 内存分析与验收

## 看哪个数

服务整体预算用 cgroup v2 的 `memory.current` 和 `memory.peak`。查看 `memory.stat` 的 `anon`、`file`、`inactive_file` 与 `kernel` 分析构成。峰值可能跨进程重启，先确认统计窗口。远程 Bridge 在其他服务或容器中时单独统计。

```sh
systemctl show maigo.service -p MainPID -p MemoryCurrent -p MemoryPeak -p MemoryHigh -p MemoryMax
cg=$(systemctl show maigo.service -p ControlGroup --value)
if [ -n "$cg" ] && [ "$cg" != / ]; then
  cat "/sys/fs/cgroup$cg/memory.stat"
  cat "/sys/fs/cgroup$cg/memory.events"
fi
```

- 用进程的 `/proc/<pid>/smaps_rollup` 查看 PSS，按宿主、各 Bot Worker、Go 插件子进程和托管 Bridge 归因。直接相加 RSS 会重复计算共享页。
- Go 堆采样只覆盖对应进程的部分分配。Go 运行时、SQLite、文件映射和内核开销与 cgroup 数值存在重叠，不能直接相加。结合[只读快照](ops-snapshot.md)检查版本、缺失 Worker 和重启。
- [systemd 模板](../deploy/host/maigo.service) 的 `MemoryHigh=300M` 是软水位，按 300 MiB 计算。查看实际服务及覆盖配置。关注 `memory.events` 中 high、oom 和 oom_kill 的增量。
- [环境模板](../deploy/host/maigo.env.example) 的 `GOMEMLIMIT` 是单个 Go 运行时的软限制，`GOGC` 影响回收频率。已有实例的环境文件可能不同。降低堆预算时同时检查 CPU 和回复耗时。

## 存储与缓存

[主库](../internal/common/database/manager.go) 限制为一条连接。[A_Memorix](../internal/A_memorix/core/storage/sqlite_connection.go) 每个连接池最多打开 4 条、保留 1 条空闲连接。两者的 SQLite 页缓存建议值均为每连接 2048 KiB，按需使用。排查时同时看连接数、并发查询和文件缓存，不能把页缓存建议值当作常驻内存。

[话题图](topic-graph-parity.md) 构建期间的向量矩阵与常驻索引分开评估。表达向量索引使用 JSON 清单及关联 NPZ，文件映射产生的驻留页也会影响服务读数。保留原始索引和清单。

## 比较修改效果

1. 固定提交、实例数量、插件模式、库规模和负载。记录启动时间、采样区间及单位。
2. 分别观察冷启动、预热、聊天高峰、索引构建和空闲回落。记录典型值、峰值、回落时间、请求延迟和错误。
3. 切换版本或更换 Worker 后重建基线。短时低值不能证明长期达标。调整数据库或检索参数时，额外核对召回结果、排序和写入行为。
