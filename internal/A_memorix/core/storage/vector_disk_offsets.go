package storage

import (
	"fmt"
	"math/bits"
)

// vectorDiskOffsets 在大向量库中以分桶商编码精确保存磁盘行号。
type vectorDiskOffsets struct {
	fallback map[int64]int64
	starts   []uint32
	entries  []uint64
	rowHigh  []uint8
	binMask  uint64
	keyMask  uint64
	binBits  uint
	keyBits  uint
}

func (s *vectorDiskOffsets) empty() bool {
	return len(s.fallback) == 0 && len(s.entries) == 0
}

func (s *vectorDiskOffsets) row(id int64) (int64, bool) {
	if s.starts == nil {
		n, ok := s.fallback[id]
		return n, ok
	}
	bin := uint64(id) & s.binMask
	key := uint64(id) >> s.binBits
	start := s.starts[bin]
	for i, packed := range s.entries[start:s.starts[bin+1]] {
		if packed&s.keyMask == key {
			high := s.rowHigh[int(start)+i]
			return int64(packed>>s.keyBits | uint64(high)<<s.binBits), true
		}
	}
	return 0, false
}

func plainVectorDiskOffsets(ids []int64) (vectorDiskOffsets, error) {
	rows := make(map[int64]int64, len(ids))
	for i, id := range ids {
		if _, duplicate := rows[id]; duplicate {
			return vectorDiskOffsets{}, fmt.Errorf("向量磁盘文件存在重复 int64 ID: %d", id)
		}
		rows[id] = int64(i)
	}
	return vectorDiskOffsets{fallback: rows}, nil
}

func newVectorDiskOffsets(ids []int64) (vectorDiskOffsets, error) {
	if len(ids) < 65536 || uint64(len(ids)) > uint64(^uint32(0)) {
		return plainVectorDiskOffsets(ids)
	}
	// 桶号保存 ID 的低位，剩余高位与行号低位共用一个 uint64。
	binBits := uint(bits.Len(uint(len(ids)/2)) - 1)
	bins := uint64(1) << binBits
	binMask := bins - 1
	keyBits := 64 - binBits
	keyMask := uint64(1)<<keyBits - 1
	starts := make([]uint32, bins+1)
	for _, id := range ids {
		bin := uint64(id) & binMask
		starts[bin+1]++
	}
	for i := 1; i < len(starts); i++ {
		if starts[i] > 64 {
			return plainVectorDiskOffsets(ids)
		}
		starts[i] += starts[i-1]
	}
	write := append([]uint32(nil), starts[1:]...)
	result := vectorDiskOffsets{starts: starts, entries: make([]uint64, len(ids)), rowHigh: make([]uint8, len(ids)), binMask: binMask, keyMask: keyMask, binBits: binBits, keyBits: keyBits}
	for row, id := range ids {
		bin := uint64(id) & binMask
		key := uint64(id) >> binBits
		for _, packed := range result.entries[write[bin]:starts[bin+1]] {
			if packed&keyMask == key {
				return vectorDiskOffsets{}, fmt.Errorf("向量磁盘文件存在重复 int64 ID: %d", id)
			}
		}
		write[bin]--
		pos := write[bin]
		result.entries[pos] = key | uint64(row)<<keyBits
		result.rowHigh[pos] = uint8(uint64(row) >> binBits)
	}
	return result, nil
}
