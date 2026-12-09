package storage

import "maps"

// edgeHashSet 将常见的单条关系直接保存在边记录中。
type edgeHashSet struct {
	one    string
	many   map[string]struct{}
	hasOne bool
}

func (s edgeHashSet) len() int {
	if s.hasOne {
		return 1
	}
	return len(s.many)
}

func (s edgeHashSet) add(hash string) edgeHashSet {
	if s.many != nil {
		s.many[hash] = struct{}{}
		return s
	}
	if !s.hasOne {
		return edgeHashSet{one: hash, hasOne: true}
	}
	if s.one == hash {
		return s
	}
	return edgeHashSet{many: map[string]struct{}{s.one: {}, hash: {}}}
}

func (s edgeHashSet) remove(hash string) edgeHashSet {
	if s.many != nil {
		delete(s.many, hash)
		if len(s.many) == 1 {
			for last := range s.many {
				return edgeHashSet{one: last, hasOne: true}
			}
		}
		return s
	}
	if s.hasOne && s.one == hash {
		return edgeHashSet{}
	}
	return s
}

func (s edgeHashSet) each(yield func(string) bool) {
	if s.hasOne {
		yield(s.one)
		return
	}
	for hash := range s.many {
		if !yield(hash) {
			return
		}
	}
}

func (s edgeHashSet) copyAsMap() map[string]struct{} {
	if s.many != nil {
		return maps.Clone(s.many)
	}
	if s.hasOne {
		return map[string]struct{}{s.one: {}}
	}
	return map[string]struct{}{}
}

func (s edgeHashSet) clone() edgeHashSet {
	s.many = maps.Clone(s.many)
	return s
}

// edgeHashIndex 分开存放单哈希边与多哈希边；单哈希边不单独分配集合。
type edgeHashIndex struct {
	single map[edgeKey]string
	other  map[edgeKey]map[string]struct{}
}

func newEdgeHashIndex(expectedSingles int) edgeHashIndex {
	return edgeHashIndex{single: make(map[edgeKey]string, expectedSingles)}
}

func (m *edgeHashIndex) len() int {
	return len(m.single) + len(m.other)
}

func (m *edgeHashIndex) get(key edgeKey) (edgeHashSet, bool) {
	if hash, ok := m.single[key]; ok {
		return edgeHashSet{one: hash, hasOne: true}, true
	}
	hashes, ok := m.other[key]
	return edgeHashSet{many: hashes}, ok
}

// add 返回该边是否第一次出现。
func (m *edgeHashIndex) add(key edgeKey, hash string) bool {
	if previous, ok := m.single[key]; ok {
		if previous != hash {
			if m.other == nil {
				m.other = make(map[edgeKey]map[string]struct{})
			}
			m.other[key] = map[string]struct{}{previous: {}, hash: {}}
			delete(m.single, key)
		}
		return false
	}
	many, recorded := m.other[key]
	if many != nil {
		many[hash] = struct{}{}
		return false
	}
	if recorded {
		delete(m.other, key)
	}
	if m.single == nil {
		m.single = make(map[edgeKey]string)
	}
	m.single[key] = hash
	return !recorded
}

func (m *edgeHashIndex) set(key edgeKey, set edgeHashSet) {
	if set.hasOne {
		if m.single == nil {
			m.single = make(map[edgeKey]string)
		}
		m.single[key] = set.one
		delete(m.other, key)
		return
	}
	if m.other == nil {
		m.other = make(map[edgeKey]map[string]struct{})
	}
	m.other[key] = set.many
	delete(m.single, key)
}

func (m *edgeHashIndex) remove(key edgeKey) {
	delete(m.single, key)
	delete(m.other, key)
}

func (m *edgeHashIndex) releaseEmpty() {
	if len(m.single) == 0 {
		m.single = nil
	}
	if len(m.other) == 0 {
		m.other = nil
	}
}
