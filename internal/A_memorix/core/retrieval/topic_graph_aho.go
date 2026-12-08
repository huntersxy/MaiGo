package retrieval

import "sort"

// topicAhoBuildNode 用下标连接子节点和兄弟节点，仅在构建时使用。
type topicAhoBuildNode struct {
	first, next int32
	label       byte
	output      int32
}

// topicAhoCorasick 连续存储各状态的转移边和输出项。
type topicAhoCorasick struct {
	off, fail, outputEnd, outputs, to []int32
	labels                            []byte
	words                             []string
}

func newTopicAhoCorasick(words []string) *topicAhoCorasick {
	nodes := []topicAhoBuildNode{{output: -1}}
	for i, w := range words {
		var state, next int32
		for j := 0; j < len(w); j++ {
			next = nodes[state].first
			for next != 0 && nodes[next].label != w[j] {
				next = nodes[next].next
			}
			if next == 0 {
				next = int32(len(nodes))
				nodes = append(nodes, topicAhoBuildNode{next: nodes[state].first, label: w[j], output: -1})
				nodes[state].first = next
			}
			state = next
		}
		nodes[state].output = int32(i)
	}
	c := &topicAhoCorasick{off: make([]int32, len(nodes)+1), fail: make([]int32, len(nodes)), outputEnd: make([]int32, len(nodes)+1), labels: make([]byte, 0, len(nodes)-1), to: make([]int32, 0, len(nodes)-1), words: words}
	var edges [256]int32
	for i, n := range nodes {
		k := 0
		for e := n.first; e != 0; e = nodes[e].next {
			edges[k] = e
			k++
		}
		if k > 1 {
			sort.Slice(edges[:k], func(a, b int) bool { return nodes[edges[a]].label < nodes[edges[b]].label })
		}
		for _, e := range edges[:k] {
			c.labels = append(c.labels, nodes[e].label)
			c.to = append(c.to, e)
		}
		c.off[i+1] = int32(len(c.to))
	}
	out := make([][]int32, len(nodes))
	for i, n := range nodes {
		if n.output >= 0 {
			out[i] = []int32{n.output}
		}
	}
	queue := append(make([]int32, 0, len(nodes)), c.to[:c.off[1]]...)
	for head := 0; head < len(queue); head++ {
		state := queue[head]
		for idx := c.off[state]; idx < c.off[state+1]; idx++ {
			child, ch := c.to[idx], c.labels[idx]
			fail := c.fail[state]
			for fail != 0 {
				next := c.edge(fail, ch)
				if next != 0 {
					fail = next
					break
				}
				fail = c.fail[fail]
			}
			if fail == 0 {
				if next := c.edge(0, ch); next != child {
					fail = next
				}
			}
			c.fail[child] = fail
			out[child] = append(out[child], out[fail]...)
			queue = append(queue, child)
		}
	}
	for i, o := range out {
		c.outputs = append(c.outputs, o...)
		c.outputEnd[i+1] = int32(len(c.outputs))
	}
	return c
}

func (c *topicAhoCorasick) edge(state int32, ch byte) int32 {
	lo, hi := c.off[state], c.off[state+1]
	if hi-lo <= 5 {
		for j := lo; j < hi; j++ {
			if c.labels[j] == ch {
				return c.to[j]
			}
		}
		return 0
	}
	orig := hi
	for lo < hi {
		m := lo + (hi-lo)/2
		if c.labels[m] < ch {
			lo = m + 1
		} else {
			hi = m
		}
	}
	if lo < orig && c.labels[lo] == ch {
		return c.to[lo]
	}
	return 0
}

func (c *topicAhoCorasick) find(s string) map[string]int {
	counts := make(map[string]int)
	if c == nil || len(c.words) == 0 {
		return counts
	}
	var state int32
	for j := 0; j < len(s); j++ {
		ch := s[j]
		n := c.edge(state, ch)
		for n == 0 && state != 0 {
			state = c.fail[state]
			n = c.edge(state, ch)
		}
		state = n
		for _, i := range c.outputs[c.outputEnd[state]:c.outputEnd[state+1]] {
			counts[c.words[i]]++
		}
	}
	return counts
}
