package host

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"MaiGo/internal/common/fileio"
)

// Worker 直接持有 stdout/stderr 文件描述符，只在启动前切换文件。
func openWorkerLog(path string) (*os.File, error) {
	const archiveThreshold = 32 << 20
	info, err := os.Lstat(path)
	if err == nil && info.Mode().IsRegular() && info.Size() >= archiveThreshold {
		archive := path + "." + time.Now().UTC().Format("20060102T150405.000000000Z")
		if err := os.Rename(path, archive); err == nil {
			file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
					_ = os.Rename(archive, path)
				}
				return nil, err
			}
			go func() {
				if err := compressWorkerLog(archive); err != nil {
					fmt.Fprintf(os.Stderr, "Worker 日志归档失败 %s: %v\n", archive, err)
				}
			}()
			return file, nil
		}
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
}

// 多实例共用一个压缩任务槽，限制启动时的 CPU 和内存峰值。
var workerArchiveMu sync.Mutex

func compressWorkerLog(path string) error {
	workerArchiveMu.Lock()
	defer workerArchiveMu.Unlock()
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	before, err := src.Stat()
	if err != nil {
		return err
	}
	dst, err := os.OpenFile(path+".gz.part", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(dst.Name())
	defer dst.Close()
	writer, err := gzip.NewWriterLevel(dst, gzip.BestSpeed)
	if err != nil {
		return err
	}
	// 分段丢弃已读的冷页，避免大日志挤占服务的文件缓存。
	for remaining := before.Size(); remaining > 0; {
		n, err := io.CopyN(writer, src, min(remaining, 8<<20))
		if err != nil {
			return err
		}
		remaining -= n
		fileio.DropCache(src)
	}
	if err := writer.Close(); err != nil {
		return err
	}
	if err := dst.Sync(); err != nil {
		return err
	}
	fileio.DropCache(dst)
	if err := dst.Close(); err != nil {
		return err
	}
	if err := src.Close(); err != nil {
		return err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(before, current) || current.Size() != before.Size() || !current.ModTime().Equal(before.ModTime()) {
		return fmt.Errorf("归档期间日志已变化")
	}
	if err := os.Rename(dst.Name(), path+".gz"); err != nil {
		return err
	}
	return os.Remove(path)
}
