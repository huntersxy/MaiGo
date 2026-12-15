package native

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"MaiGo/internal/A_memorix/core/storage"
)

type storageCleanup struct{ r *Runtime }

type cleanupRun struct {
	*Runtime
	meta                                  *storage.Store
	worker                                string
	completed, cancelled, failed, deleted int
}

type cleanupEntry struct {
	job storage.StorageCleanupJob
	ids []string
}

// ProcessPendingStorageCleanupJobs 在删除服务的清理锁内执行。只在有任务时持有向量重建锁。
func (c storageCleanup) ProcessPendingStorageCleanupJobs(ctx context.Context, operationID string, limit int) (map[string]any, error) {
	r := c.r
	meta := r.metadataStore
	if meta == nil {
		return nil, errors.New("metadata store 未初始化")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	operationID = strings.TrimSpace(operationID)
	summaries := map[string]map[string]int{}
	result := map[string]any{"claimed": 0, "completed": 0, "failed": 0, "cancelled": 0, "deleted_vectors": 0, "operations": summaries}
	if operationID == "" {
		conn, err := meta.Conn()
		if err != nil {
			return nil, err
		}
		var pending bool
		err = conn.QueryRow(`SELECT EXISTS(SELECT 1 FROM delete_operations WHERE status IN ('pending_cleanup','restore_pending'))
     OR EXISTS(SELECT 1 FROM storage_cleanup_jobs WHERE status IN ('pending','running','failed'))`).Scan(&pending)
		if err != nil {
			return nil, err
		}
		if !pending {
			return result, nil
		}
	}
	lock := r.kernel.VectorRebuildLock()
	if !lock.TryLock() {
		return result, nil
	}
	defer lock.Unlock()
	if r.kernel.VectorPersistBlockedUntilRebuild() {
		return result, nil
	}
	run := cleanupRun{Runtime: r, meta: meta, worker: meta.CreateCleanupWorkerToken()}
	jobs, err := meta.ClaimStorageCleanupJobs(run.worker, storage.ClaimCleanupJobsOptions{Limit: limit, OperationID: operationID})
	if err != nil {
		return nil, err
	}
	operations := map[string]bool{}
	var scope []string
	if operationID != "" {
		operations[operationID] = true
		scope = []string{operationID}
	}
	for _, job := range jobs {
		operations[job.OperationID] = true
	}
	for i := 0; i < len(jobs); {
		j := i + 1
		// 相邻删除任务按实际向量池合并，不跨越图重建或向量恢复。
		if jobs[i].Action == "vector_delete" {
			for j < len(jobs) && jobs[j].Action == "vector_delete" && run.pool(jobs[j].ResourceType) == run.pool(jobs[i].ResourceType) {
				j++
			}
		}
		if err := run.process(ctx, jobs[i:j]); err != nil {
			return nil, err
		}
		i = j
	}
	reconciled, err := meta.ReconcileSettledDeleteOperations(scope)
	if err != nil {
		return nil, err
	}
	for _, id := range reconciled {
		operations[id] = true
	}
	for id := range operations {
		summary, err := meta.SummarizeStorageCleanupJobs(id)
		if err != nil {
			return nil, err
		}
		summaries[id] = summary
	}
	result["claimed"] = len(jobs)
	result["completed"] = run.completed
	result["cancelled"] = run.cancelled
	result["failed"] = run.failed
	result["deleted_vectors"] = run.deleted
	return result, nil
}

func (c *cleanupRun) pool(kind string) *storage.VectorStore {
	if !c.kernel.DualVectorPoolsEnabled() {
		return c.vectorStore
	}
	if kind == "paragraph" {
		return c.paragraphVectorStore
	}
	return c.graphVectorStore
}

func (c *cleanupRun) finish(job storage.StorageCleanupJob, cancel bool, cause error) error {
	if cause == nil {
		status := "completed"
		if cancel {
			status = "cancelled"
		}
		ok, err := c.meta.CompleteStorageCleanupJob(job.JobID, c.worker, status)
		if err == nil && ok {
			if cancel {
				c.cancelled++
			} else {
				c.completed++
			}
			return nil
		}
		if err == nil {
			err = fmt.Errorf("storage cleanup job 租约已失效: %d", job.JobID)
		}
		cause = err
	}
	delay := 1 << min(8, max(0, job.AttemptCount-1))
	_, err := c.meta.FailStorageCleanupJob(job.JobID, c.worker, cause.Error(), float64(delay))
	c.failed++
	c.logger.Warning(fmt.Sprintf("storage cleanup job 失败: job_id=%d action=%s err=%v", job.JobID, job.Action, cause))
	return err
}

func (c *cleanupRun) authorize(job storage.StorageCleanupJob) (*storage.CleanupJobAuthorization, error) {
	return c.meta.AuthorizeStorageCleanupJob(job.JobID, c.worker, storage.AuthorizeCleanupJobOptions{})
}

func (c *cleanupRun) recheck(ctx context.Context, entries []cleanupEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, entry := range entries {
		auth, err := c.authorize(entry.job)
		if err != nil {
			return err
		}
		if !auth.OperationMatches || auth.ResourceType != entry.job.ResourceType || auth.Action != entry.job.Action || !slices.Equal(auth.ResourceIDs, entry.ids) {
			return fmt.Errorf("任务 %d 的操作或资源状态发生变化", entry.job.JobID)
		}
	}
	return nil
}

func (c *cleanupRun) process(ctx context.Context, jobs []storage.StorageCleanupJob) error {
	entries := make([]cleanupEntry, 0, len(jobs))
	for _, job := range jobs {
		auth, err := c.authorize(job)
		if err != nil {
			if err := c.finish(job, false, err); err != nil {
				return err
			}
			continue
		}
		if !auth.OperationMatches || len(auth.ResourceIDs) == 0 && (job.Action == "vector_delete" || job.Action == "vector_upsert") {
			if err := c.finish(job, !auth.OperationMatches || job.Action == "vector_upsert", nil); err != nil {
				return err
			}
			continue
		}
		entries = append(entries, cleanupEntry{job: job, ids: auth.ResourceIDs})
	}
	if len(entries) == 0 {
		return nil
	}
	var err error
	switch jobs[0].Action {
	case "graph_rebuild", "graph_restore":
		err = c.rebuild(ctx, entries)
	case "vector_delete", "vector_upsert":
		err = c.vectors(ctx, entries)
	default:
		err = fmt.Errorf("未知清理动作 %s", jobs[0].Action)
	}
	var outcome error
	for _, entry := range entries {
		outcome = errors.Join(outcome, c.finish(entry.job, false, err))
	}
	if errors.Is(err, errCleanupRollback) {
		return errors.Join(outcome, err)
	}
	return outcome
}

func (c *cleanupRun) rebuild(ctx context.Context, entries []cleanupEntry) error {
	c.graphProjectionMu.Lock()
	defer c.graphProjectionMu.Unlock()
	if c.graphStore == nil {
		return errors.New("图存储未初始化")
	}
	if _, err := c.kernel.RebuildGraphFromMetadata(ctx, nil); err != nil {
		return err
	}
	if err := c.recheck(ctx, entries); err != nil {
		return err
	}
	return c.graphStore.Save("")
}

var errCleanupRollback = errors.New("无法恢复向量清理前的提交")

func (c *cleanupRun) vectors(ctx context.Context, entries []cleanupEntry) (err error) {
	first := entries[0]
	kind := first.job.ResourceType
	upsert := first.job.Action == "vector_upsert"
	if upsert && kind == "relation" && !c.kernel.RelationVectorsEnabled() {
		ok, err := c.meta.SetRelationVectorState(first.ids[0], "none", nil, false)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("待恢复关系不存在")
		}
		return nil
	}
	pool := c.pool(kind)
	if pool == nil {
		return fmt.Errorf("%s 向量存储未初始化", kind)
	}
	fingerprint := c.kernel.CurrentEmbeddingFingerprint(nil)
	checkpoint := ""
	begin := func() error {
		if err := c.recheck(ctx, entries); err != nil {
			return err
		}
		if err := pool.Save("", fingerprint); err != nil {
			return err
		}
		token, err := pool.BeginCleanupCheckpoint()
		if err == nil {
			checkpoint = token
		}
		return err
	}
	defer func() {
		if checkpoint != "" {
			if rollback := pool.RollbackCleanupCheckpoint(checkpoint); rollback != nil {
				err = errors.Join(errCleanupRollback, err, rollback)
			}
		}
		if err != nil && upsert && kind == "relation" {
			_, stateErr := c.meta.SetRelationVectorState(first.ids[0], "pending", nil, false)
			err = errors.Join(err, stateErr)
		}
	}()
	deleted := 0
	if upsert {
		if err := c.restore(ctx, first, begin); err != nil {
			return err
		}
	} else {
		if err := begin(); err != nil {
			return err
		}
		for _, entry := range entries {
			ids := entry.ids
			if c.kernel.DualVectorPoolsEnabled() && entry.job.ResourceType != "paragraph" {
				ids = make([]string, len(entry.ids))
				for i, id := range entry.ids {
					ids[i] = c.kernel.GraphVectorID(entry.job.ResourceType, id)
					if ids[i] == "" {
						return errors.New("图向量 ID 为空")
					}
				}
			}
			n, err := pool.Delete(ids)
			if err != nil {
				return err
			}
			deleted += n
		}
	}
	if err := c.recheck(ctx, entries); err != nil {
		return err
	}
	if err := pool.Save("", fingerprint); err != nil {
		return err
	}
	if checkpoint != "" {
		if err := pool.CommitCleanupCheckpoint(checkpoint); err != nil {
			return err
		}
		checkpoint = ""
	}
	c.deleted += deleted
	return nil
}

func (c *cleanupRun) restore(ctx context.Context, entry cleanupEntry, before func() error) error {
	id := entry.ids[0]
	var item map[string]any
	var ensure func(context.Context, map[string]any) (bool, error)
	var err error
	switch entry.job.ResourceType {
	case "paragraph":
		item, err = c.meta.GetParagraph(id)
		ensure = c.kernel.EnsureParagraphVector
	case "entity":
		item, err = c.meta.GetEntity(id)
		ensure = c.kernel.EnsureEntityVector
	case "relation":
		item, err = c.meta.GetRelation(id, false)
		ensure = c.kernel.EnsureRelationVector
	default:
		return errors.New("未知向量类型")
	}
	if err != nil {
		return err
	}
	if item == nil {
		return fmt.Errorf("待恢复的 %s 已不存在", entry.job.ResourceType)
	}
	item["before_vector_write"] = before
	ok, err := ensure(ctx, item)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s 向量恢复失败", entry.job.ResourceType)
	}
	return nil
}
